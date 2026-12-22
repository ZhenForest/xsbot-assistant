package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"unicode/utf8"
)

const responseEnvelopeLimit = 12 << 20

type responseEnvelope struct {
	Status     string          `json:"status"`
	Error      json.RawMessage `json:"error"`
	Incomplete struct {
		Reason string `json:"reason"`
	} `json:"incomplete_details"`
	Output []json.RawMessage `json:"output"`
	Usage  struct {
		Input  int64 `json:"input_tokens"`
		Output int64 `json:"output_tokens"`
	} `json:"usage"`
}

func (r responseEnvelope) validate() error {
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
		return errors.New("generation_failed")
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
			return res, errors.New("response_interrupted")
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
		if err != nil || !utf8.Valid(raw) || json.Unmarshal(raw, &res) != nil {
			return res, errors.New("response_invalid")
		}
		return res, res.validate()
	}

	onItem := streamProgress(opts.progress)
	var payload []byte
	var name string
	for {
		line, err := reader.ReadBytes('\n')
		if limited.N == 0 && reader.Buffered() == 0 {
			return res, errors.New("response_too_large")
		}
		if err != nil && err != io.EOF {
			return res, errors.New("response_interrupted")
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
				OutputIndex *int             `json:"output_index"`
				Item        json.RawMessage  `json:"item"`
				Response    responseEnvelope `json:"response"`
			}
			if json.Unmarshal(payload, &event) != nil {
				return res, errors.New("response_invalid")
			}
			switch firstNonempty(event.Type, name) {
			case "response.output_item.done":
				if onItem != nil && event.OutputIndex != nil && *event.OutputIndex >= 0 {
					onItem(*event.OutputIndex, event.Item)
				}
			case "response.completed":
				return event.Response, event.Response.validate()
			case "response.incomplete":
				event.Response.Status = "incomplete"
				return res, event.Response.validate()
			case "response.failed", "error":
				return res, errors.New("generation_failed")
			}
		}
		if err == io.EOF {
			break
		}
		name, payload = "", nil
	}
	return res, errors.New("response_interrupted")
}
