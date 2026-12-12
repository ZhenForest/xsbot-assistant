package main

import (
	"bytes"
	"context"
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
	Role        string          `json:"role"`
	Content     any             `json:"content"`
	Reasoning   *string         `json:"reasoning_content,omitempty"`
	Calls       []toolCall      `json:"tool_calls,omitempty"`
	ServerCalls json.RawMessage `json:"server_tool_calls,omitempty"`
	CallID      string          `json:"tool_call_id,omitempty"`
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
	Text        *string
	Reasoning   *string
	Calls       []toolCall
	Finish      string
	ServerCalls json.RawMessage
	Citations   []webCitation
}

func (c serviceSettings) reasoningProvider() string {
	if c.Protocol != "deepseek" || !c.Thinking {
		return ""
	}
	return c.historyProvider()
}

func (c serviceSettings) historyProvider() string {
	return stableID("reasoning:" + c.ModelURL + "\x00" + c.Model)
}

type httpStatus int

func (h httpStatus) Error() string { return fmt.Sprintf("http_%d", h) }

func limitResponse(ctx context.Context, client *http.Client, address, key, contentType string, data io.Reader, limit int) ([]byte, error) {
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
		return nil, errors.New("network_failure")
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

func (p *assistant) complete(ctx context.Context, t *task, msgs []modelMessage, tools []modelTool, maxTokens int) (modelReply, error) {
	var reply modelReply
	if t.run.Usage.Model >= 4 {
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
	native := hasNativeWeb(tools)
	var allowed []string
	timeout, responseLimit := 90*time.Second, 2<<20
	if native {
		// One HTTP request can contain many server-side search steps.
		if deadline, ok := ctx.Deadline(); ok {
			left := time.Until(deadline)
			timeout = left - min(left/4, 10*time.Second)
		}
		responseLimit = 8 << 20
		for _, tool := range tools {
			if nativeWebTool(tool.Type) {
				if !p.toolAllowed(t, tool.Type) {
					return reply, context.Canceled
				}
				allowed = append(allowed, tool.Type)
			}
		}
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	c := t.config
	req := map[string]any{"model": c.Model, "messages": msgs, "max_tokens": maxTokens, "stream": false}
	if c.Protocol == "deepseek" {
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
	}
	if len(tools) != 0 {
		req["tools"] = tools
	}
	var res struct {
		Error   json.RawMessage `json:"error"`
		Choices []struct {
			Finish  string `json:"finish_reason"`
			Message struct {
				Role        string          `json:"role"`
				Content     *string         `json:"content"`
				Reasoning   *string         `json:"reasoning_content"`
				Calls       []toolCall      `json:"tool_calls"`
				ServerCalls json.RawMessage `json:"server_tool_calls"`
				Annotations json.RawMessage `json:"annotations"`
			} `json:"message"`
		} `json:"choices"`
		Usage struct {
			Input  int64       `json:"prompt_tokens"`
			Output int64       `json:"completion_tokens"`
			Server serverUsage `json:"server_tool_use"`
		} `json:"usage"`
	}
	t.run.Usage.Model++
	if err := p.postJSON(ctx, c.ModelURL+"/chat/completions", c.ModelKey, req, &res, responseLimit); err != nil {
		return reply, err
	}
	if res.Usage.Input < 0 || res.Usage.Output < 0 || res.Usage.Input > 1<<32 || res.Usage.Output > 1<<32 {
		return reply, errors.New("response_invalid")
	}
	t.run.Usage.Input += res.Usage.Input
	t.run.Usage.Output += res.Usage.Output
	if native {
		if err := t.run.Usage.addServerUsage(res.Usage.Server); err != nil {
			return reply, err
		}
	}
	if len(res.Error) != 0 && string(res.Error) != "null" {
		return reply, errors.New("generation_failed")
	}
	if len(res.Choices) != 1 || res.Choices[0].Message.Role != "assistant" {
		return reply, errors.New("response_invalid")
	}
	choice := res.Choices[0]
	reply = modelReply{
		Text: choice.Message.Content, Reasoning: choice.Message.Reasoning, Calls: choice.Message.Calls, Finish: choice.Finish,
	}
	if native {
		raw := choice.Message.ServerCalls
		emptyArray := len(raw) >= 2 && raw[0] == '[' && len(bytes.TrimSpace(raw[1:len(raw)-1])) == 0
		if len(raw) != 0 && string(raw) != "null" && !emptyArray {
			if !inspectServerCalls(raw, allowed, &t.run.Usage) {
				return modelReply{}, errors.New("invalid_server_tool_calls")
			}
			reply.ServerCalls = raw
		}
		reply.Citations = webCitations(choice.Message.Annotations)
	}
	switch reply.Finish {
	case "length":
		return modelReply{}, errors.New("output_or_context_limit")
	case "content_filter":
		return modelReply{}, errors.New("content_filter")
	}
	return reply, nil
}

func finalText(reply modelReply, limit int) (string, bool) {
	if reply.Finish != "stop" || len(reply.Calls) != 0 || reply.Text == nil {
		return "", false
	}
	text := strings.TrimSpace(*reply.Text)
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
