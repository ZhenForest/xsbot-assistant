package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"unicode/utf8"
)

const responseEnvelopeLimit = 12 << 20

type responseEnvelope struct {
	Status     string          `json:"status"`
	Code       string          `json:"code"`
	Type       string          `json:"type"`
	Error      json.RawMessage `json:"error"`
	Incomplete struct {
		Reason string `json:"reason"`
	} `json:"incomplete_details"`
	Output []json.RawMessage `json:"output"`
	Usage  struct {
		Input        int64           `json:"input_tokens"`
		Output       int64           `json:"output_tokens"`
		InputDetails json.RawMessage `json:"input_tokens_details"`
	} `json:"usage"`
}

// Relays may omit the error code or use a private one. Match structured
// permanent failures only, without interpreting or logging free-form messages.
func permanentGenerationError(value string) bool {
	value = strings.ToLower(strings.TrimSpace(value))
	if strings.HasPrefix(value, "invalid_") || strings.HasPrefix(value, "unsupported_") {
		return true
	}
	switch value {
	case "bad_request", "unauthorized", "forbidden", "not_found", "permission_denied_error",
		"model_not_found", "not_found_error", "authentication_error", "invalid_api_key", "permission_denied",
		"permission_error", "access_denied", "insufficient_permissions", "account_deactivated",
		"insufficient_quota", "quota_exceeded", "billing_hard_limit_reached", "billing_not_active",
		"credit_balance_exhausted", "organization_spend_limit_exceeded", "usage_limit_exceeded",
		"context_length_exceeded", "max_output_tokens", "content_filter", "content_policy_violation",
		"safety_violation", "moderation_blocked", "cancelled", "canceled", "image_too_large", "file_too_large":
		return true
	}
	return false
}

func (r responseEnvelope) failure(hosted bool) error {
	var detail struct {
		Code string `json:"code"`
		Type string `json:"type"`
	}
	if len(r.Error) > 0 {
		_ = json.Unmarshal(r.Error, &detail)
	}
	if hosted || len(r.Output) != 0 || r.Status == "in_progress" || r.Status == "queued" {
		return errors.New("generation_failed")
	}
	for _, value := range []string{r.Status, r.Code, r.Type, detail.Code, detail.Type} {
		if permanentGenerationError(value) {
			return errors.New("generation_failed")
		}
	}
	return transientFailure("generation_failed")
}

func (r responseEnvelope) validate(hosted bool) error {
	if r.Status == "incomplete" {
		switch r.Incomplete.Reason {
		case "max_output_tokens":
			return errors.New("output_or_context_limit")
		case "content_filter":
			return errors.New("content_filter")
		default:
			return errors.New("response_incomplete")
		}
	}
	if r.Status != "completed" || len(r.Error) > 0 && string(r.Error) != "null" {
		return r.failure(hosted)
	}
	return nil
}

// Relays may return one JSON object despite stream:true. Only the stream
// has item events. Neither path can authorize a tool before completion.
func completedEnvelope(body io.Reader, opts responseOptions) (responseEnvelope, error) {
	var res responseEnvelope
	limit := int64(responseEnvelopeLimit)
	if opts.images {
		// SSE can carry the same base64 result in item.done and completed.
		limit = 64 << 20
	}
	limited := &io.LimitedReader{R: body, N: limit + 1}
	reader := bufio.NewReader(limited)
	for {
		b, err := reader.Peek(1)
		if limited.N == 0 && reader.Buffered() == 0 {
			return res, errors.New("response_too_large")
		}
		if err != nil {
			return res, transientFailure("response_interrupted")
		}
		if !bytes.ContainsAny(b, " \r\n\t") {
			break
		}
		_, _ = reader.Discard(1)
	}
	if first, _ := reader.Peek(1); first[0] == '{' {
		raw, err := io.ReadAll(reader)
		if limited.N == 0 {
			return res, errors.New("response_too_large")
		}
		if err != nil {
			return res, transientFailure("response_interrupted")
		}
		if !utf8.Valid(raw) || json.Unmarshal(raw, &res) != nil {
			return res, errors.New("response_invalid")
		}
		return res, res.validate(false)
	}

	onItem := streamProgress(opts.progress)
	// A hosted tool may already have run even if the terminal event is lost.
	hosted := false
	interrupted := func() error {
		if hosted {
			return errors.New("response_interrupted")
		}
		return transientFailure("response_interrupted")
	}
	var payload []byte
	var name string
	for {
		line, err := reader.ReadBytes('\n')
		if limited.N == 0 && reader.Buffered() == 0 {
			return res, errors.New("response_too_large")
		}
		if err != nil && err != io.EOF {
			return res, interrupted()
		}
		if !utf8.Valid(line) {
			return res, errors.New("response_invalid")
		}
		line = bytes.TrimRight(line, "\r\n")
		if data, ok := bytes.CutPrefix(line, []byte("data:")); ok {
			if len(payload) == 0 {
				payload = data
			} else {
				payload = append(append(payload, '\n'), data...)
			}
		} else if event, ok := bytes.CutPrefix(line, []byte("event:")); ok {
			name = string(bytes.TrimSpace(event))
		}
		if len(line) != 0 && err == nil {
			continue
		}
		if len(payload) > 0 {
			if bytes.Equal(bytes.TrimSpace(payload), []byte("[DONE]")) {
				break
			}
			var event struct {
				Type        string           `json:"type"`
				Code        string           `json:"code"`
				Error       json.RawMessage  `json:"error"`
				OutputIndex *int             `json:"output_index"`
				Item        json.RawMessage  `json:"item"`
				Response    responseEnvelope `json:"response"`
			}
			if json.Unmarshal(payload, &event) != nil {
				if err == io.EOF {
					return res, interrupted()
				}
				return res, errors.New("response_invalid")
			}
			kind := firstNonempty(event.Type, name)
			switch kind {
			case "response.output_item.added", "response.output_item.done":
				var item struct {
					Type string `json:"type"`
				}
				if json.Unmarshal(event.Item, &item) == nil && strings.HasSuffix(item.Type, "_call") && item.Type != "function_call" {
					hosted = true
				}
				if kind == "response.output_item.done" && onItem != nil && event.OutputIndex != nil && *event.OutputIndex >= 0 {
					onItem(*event.OutputIndex, event.Item)
				}
			case "response.completed":
				return event.Response, event.Response.validate(hosted)
			case "response.incomplete":
				event.Response.Status = "incomplete"
				return res, event.Response.validate(hosted)
			case "response.failed", "error":
				if len(event.Response.Error) == 0 {
					event.Response.Error = event.Error
				}
				event.Response.Code = firstNonempty(event.Response.Code, event.Code)
				return res, event.Response.failure(hosted)
			default:
				hosted = hosted || strings.Contains(kind, "_call.")
			}
		}
		if err == io.EOF {
			break
		}
		name, payload = "", nil
	}
	return res, interrupted()
}
