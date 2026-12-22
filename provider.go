package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"
)

type modelPart struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	File     string `json:"file_id,omitempty"`
	Document bool   `json:"-"`
}

type modelMessage struct {
	Role           string     `json:"role"`
	Content        any        `json:"content"`
	Reasoning      *string    `json:"reasoning_content,omitempty"`
	Calls          []toolCall `json:"tool_calls,omitempty"`
	responseReplay `json:"-"`
	CallID         string `json:"tool_call_id,omitempty"`
}

type toolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name string `json:"name"`
		Args string `json:"arguments"`
	} `json:"function"`
}

type modelTool struct {
	Type     string        `json:"type"`
	Function *toolFunction `json:"function,omitempty"`
}

type toolFunction struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Schema      json.RawMessage `json:"parameters"`
}

type modelReply struct {
	Content   answerContent
	CallText  *string
	Reasoning *string
	Calls     []toolCall
	Finish    string
	responseReplay
}

func (c modelProfile) reasoningProvider() string {
	if c.Protocol != "deepseek" || !c.Thinking {
		return ""
	}
	return c.historyProvider()
}

func (c modelProfile) historyProvider() string {
	return stableID(strings.Join([]string{"state", c.Name, c.Protocol, c.ModelURL, c.Model, c.ModelKey}, "\x00"))
}

type httpStatus int

func (h httpStatus) Error() string { return fmt.Sprintf("http_%d", h) }

const modelCallLimit = 4

// Keep public diagnostic codes stable while distinguishing temporary failures.
type transientFailure string

func (e transientFailure) Error() string { return string(e) }

func postRequest(ctx context.Context, client *http.Client, address, key, contentType string, data io.Reader) (*http.Response, error) {
	if key == "" {
		return nil, errors.New("credential_missing")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, address, data)
	if err != nil {
		return nil, errors.New("request_invalid")
	}
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Authorization", "Bearer "+key)
	res, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		var cert *tls.CertificateVerificationError
		if res != nil || errors.As(err, &cert) { // Rejected redirect or certificate.
			return nil, errors.New("network_failure")
		}
		return nil, transientFailure("network_failure")
	}
	return res, nil
}

func limitResponse(ctx context.Context, client *http.Client, address, key, contentType string, data io.Reader, limit int) ([]byte, error) {
	res, err := postRequest(ctx, client, address, key, contentType, data)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK && res.StatusCode != http.StatusCreated {
		return nil, httpStatus(res.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, int64(limit)+1))
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil || len(b) > limit || !utf8.Valid(b) {
		return nil, errors.New("response_invalid")
	}
	return b, nil
}

func (p *assistant) postJSON(ctx context.Context, endpoint, key string, body, response any, limit int) error {
	data, err := json.Marshal(body)
	if err != nil {
		return errors.New("request_invalid")
	}
	b, err := limitResponse(ctx, p.client, endpoint, key, "application/json", bytes.NewReader(data), limit)
	if err != nil {
		return err
	}
	if json.Unmarshal(b, response) != nil {
		return errors.New("response_invalid")
	}
	return nil
}

func (p *assistant) complete(ctx context.Context, t *task, msgs []modelMessage, tools []modelTool, maxTokens, callLimit int, progress func(string)) (modelReply, error) {
	var reply modelReply
	if t.run.Usage.Model >= callLimit {
		return reply, errors.New("generation_budget_exhausted")
	}
	select {
	case p.modelSlots <- struct{}{}:
		defer func() { <-p.modelSlots }()
	case <-ctx.Done():
		return reply, ctx.Err()
	}
	if err := p.checkTask(ctx, t); err != nil {
		return reply, err
	}
	c := t.config
	timeout := 90 * time.Second
	if c.Protocol == "responses" {
		timeout = time.Duration(c.ChatSeconds) * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if c.Protocol == "responses" {
		return p.completeResponses(ctx, t, msgs, tools, maxTokens, callLimit, progress)
	}
	if c.Protocol != "deepseek" {
		return reply, errors.New("unsupported_protocol")
	}
	return p.completeDeepSeek(ctx, t, msgs, tools, maxTokens)
}

func (p *assistant) completeDeepSeek(ctx context.Context, t *task, msgs []modelMessage, tools []modelTool, maxTokens int) (modelReply, error) {
	var reply modelReply
	c := t.config
	req := map[string]any{"model": c.Model, "messages": msgs, "max_tokens": maxTokens, "stream": false}
	mode := "disabled"
	if c.Thinking {
		mode = "enabled"
		req["reasoning_effort"] = c.Effort
		if len(tools) != 0 {
			// Older history and synthetic assistant messages have no reasoning.
			empty := ""
			for i := range msgs {
				if msgs[i].Role == "assistant" && msgs[i].Reasoning == nil {
					msgs[i].Reasoning = &empty
				}
			}
		}
	}
	req["thinking"] = map[string]string{"type": mode}
	if len(tools) != 0 {
		req["tools"] = tools
	}
	var res struct {
		Error   json.RawMessage `json:"error"`
		Choices []struct {
			Finish  string `json:"finish_reason"`
			Message struct {
				Role      string     `json:"role"`
				Content   *string    `json:"content"`
				Reasoning *string    `json:"reasoning_content"`
				Calls     []toolCall `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
		Usage struct {
			Input  int64 `json:"prompt_tokens"`
			Output int64 `json:"completion_tokens"`
		} `json:"usage"`
	}
	t.run.Usage.Model++
	if err := p.postJSON(ctx, c.ModelURL+"/chat/completions", c.ModelKey, req, &res, 2<<20); err != nil {
		return reply, err
	}
	if res.Usage.Input < 0 || res.Usage.Output < 0 || res.Usage.Input > 1<<32 || res.Usage.Output > 1<<32 {
		return reply, errors.New("response_invalid")
	}
	t.run.Usage.Input += res.Usage.Input
	t.run.Usage.Output += res.Usage.Output
	if len(res.Error) != 0 && string(res.Error) != "null" {
		return reply, errors.New("generation_failed")
	}
	if len(res.Choices) != 1 || res.Choices[0].Message.Role != "assistant" {
		return reply, errors.New("response_invalid")
	}
	choice := res.Choices[0]
	reply = modelReply{
		Reasoning: choice.Message.Reasoning, Calls: choice.Message.Calls, Finish: choice.Finish,
	}
	switch reply.Finish {
	case "tool_calls":
		reply.CallText = choice.Message.Content
	case "stop":
		if choice.Message.Content != nil {
			text := strings.TrimSpace(*choice.Message.Content)
			if len(t.webSources) > 0 {
				// Older conversations can prompt DeepSeek to emit obsolete <ref> markers.
				if len(text) > answerTextLimit {
					return modelReply{}, errors.New("invalid_output")
				}
				text = strings.TrimSpace(webReferencePattern.ReplaceAllString(text, ""))
			}
			reply.Content = answerContent{{Text: text}}
		}
	case "length":
		return modelReply{}, errors.New("output_or_context_limit")
	case "content_filter":
		return modelReply{}, errors.New("content_filter")
	}
	return reply, nil
}

func finalText(reply modelReply, limit int) (string, bool) {
	if reply.Finish != "stop" || len(reply.Calls) != 0 || len(reply.Content) != 1 || reply.Content[0].Image != nil || reply.Content[0].File != nil {
		return "", false
	}
	text := reply.Content[0].Text
	return text, text != "" && len(text) <= limit
}

func retryableHTTP(err error) bool {
	var status httpStatus
	return errors.As(err, &status) && (status == 408 || status == 429 || status >= 500 && status <= 599)
}

func waitContext(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
