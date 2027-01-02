package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

func (c modelProfile) historyProvider() string {
	return stableID(strings.Join([]string{"state", c.Name, c.Protocol, c.ModelURL, c.Model, c.ModelKey}, "\x00"))
}

type httpStatus int

func (h httpStatus) Error() string { return fmt.Sprintf("http_%d", h) }

const (
	toolCallLimit    = 10
	modelCallLimit   = toolCallLimit + 1 // Allow a final answer after sequential tool calls.
	summaryCallLimit = 3
)

// Keep public diagnostic codes stable while distinguishing temporary failures.
type transientFailure string

func (e transientFailure) Error() string { return string(e) }

func postRequest(ctx context.Context, client *http.Client, address, key, contentType string, data io.Reader, headers http.Header) (*http.Response, error) {
	if key == "" {
		return nil, errors.New("credential_missing")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, address, data)
	if err != nil {
		return nil, errors.New("request_invalid")
	}
	maps.Copy(req.Header, headers)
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
	res, err := postRequest(ctx, client, address, key, contentType, data, nil)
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

// The model slot covers one request, including any transport retries.
func (p *assistant) modelContext(ctx context.Context, t *task, limit int, timeout time.Duration) (context.Context, func(), error) {
	if t.run.Usage.Model >= limit {
		return nil, nil, errors.New("generation_budget_exhausted")
	}
	select {
	case p.modelSlots <- struct{}{}:
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	}
	if err := p.checkTask(ctx, t); err != nil {
		<-p.modelSlots
		return nil, nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	return ctx, func() { cancel(); <-p.modelSlots }, nil
}

func (p *assistant) fitsConversation(t *task, c conversation) bool {
	if t.config.Protocol == "responses" {
		return p.responsesInput(t, c).fits(t.config.InputBudget)
	}
	return fitsDeepSeek(p.deepSeekMessages(t, c), t.config.InputBudget)
}

// Connection checks and summaries only accept a single, final text answer.
func (p *assistant) completeText(ctx context.Context, t *task, c conversation, maxTokens, callLimit, limit int) (string, error) {
	switch t.config.Protocol {
	case "responses":
		reply, err := p.completeResponses(ctx, t, p.responsesInput(t, c), nil, maxTokens, callLimit, responseOptions{})
		return reply.finalText(limit), err
	case "deepseek":
		reply, err := p.completeDeepSeek(ctx, t, p.deepSeekMessages(t, c), nil, maxTokens, callLimit)
		return reply.finalText(limit), err
	default:
		return "", errors.New("unsupported_protocol")
	}
}

func (content answerContent) singleText(limit int) string {
	if len(content) != 1 || content[0].Image != nil || content[0].File != nil || len(content[0].Text) > limit {
		return ""
	}
	return content[0].Text
}

func retryableHTTP(err error) bool {
	var status httpStatus
	return errors.As(err, &status) && (status == 408 || status == 429 || status >= 500 && status <= 599)
}

func retryAfter(value string) time.Duration {
	if seconds, err := strconv.ParseUint(value, 10, 32); err == nil {
		return time.Duration(seconds) * time.Second
	}
	if when, err := http.ParseTime(value); err == nil {
		return max(0, time.Until(when))
	}
	return 0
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
