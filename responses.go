package main

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"
	"unicode/utf8"
)

// Only the current tool turn replays opaque output items. Later turns rebuild
// authorized function pairs from ordinary memory, without provider item IDs.
func responsesInput(msgs []modelMessage) ([]any, error) {
	var input []any
	inlineBytes := 0
	for _, m := range msgs {
		if len(m.Items) > 0 {
			for _, raw := range m.Items {
				input = append(input, raw)
			}
			continue
		}
		if m.Role == "tool" {
			input = append(input, map[string]any{"type": "function_call_output", "call_id": m.CallID, "output": m.Content})
			continue
		}
		if len(m.Calls) > 0 {
			for _, call := range m.Calls {
				input = append(input, map[string]any{"type": "function_call", "call_id": call.ID, "name": call.Function.Name, "arguments": call.Function.Args})
			}
			continue
		}
		content := m.Content
		if parts, ok := content.([]modelPart); ok {
			blocks := make([]any, 0, len(parts))
			for _, part := range parts {
				switch part.Type {
				case "text":
					blocks = append(blocks, map[string]string{"type": "input_text", "text": part.Text})
				case "file":
					inlineBytes += len(part.File)
					if inlineBytes > maxInlineBytes {
						return nil, errors.New("media_too_large")
					}
					if part.Document {
						blocks = append(blocks, map[string]string{"type": "input_file", "filename": part.Filename, "file_data": part.File})
					} else {
						blocks = append(blocks, map[string]string{"type": "input_image", "image_url": part.File, "detail": "auto"})
					}
				default:
					return nil, errors.New("invalid_input_part")
				}
			}
			content = blocks
		}
		input = append(input, map[string]any{"role": m.Role, "content": content})
	}
	return input, nil
}

func (p *assistant) completeResponses(ctx context.Context, t *task, msgs []modelMessage, tools []modelTool, maxTokens int) (modelReply, error) {
	c := t.config
	input, err := responsesInput(msgs)
	if err != nil {
		return modelReply{}, err
	}
	req := map[string]any{"model": c.Model, "input": input, "store": false, "stream": true, "max_output_tokens": maxTokens}
	if c.Thinking {
		req["reasoning"] = map[string]string{"effort": c.Effort}
	}
	var declarations []any
	hosted := false
	for _, tool := range tools {
		if tool.Type == "web_search" {
			hosted = true
			declarations = append(declarations, map[string]any{"type": "web_search", "external_web_access": true})
			continue
		}
		f := tool.Function
		declarations = append(declarations, map[string]any{"type": "function", "name": f.Name, "description": f.Description, "parameters": f.Schema, "strict": false})
	}
	if len(declarations) > 0 {
		req["tools"] = declarations
		req["include"] = []string{"reasoning.encrypted_content"}
	}
	if hosted {
		req["max_tool_calls"] = 6
	}
	data, err := json.Marshal(req)
	if err != nil {
		return modelReply{}, errors.New("request_invalid")
	}
	if err = p.checkTask(ctx, t); err != nil {
		return modelReply{}, err
	}
	t.run.Usage.Model++
	body, err := postBody(ctx, p.client, c.ModelURL+"/responses", c.ModelKey, "application/json", bytes.NewReader(data))
	if err != nil {
		return modelReply{}, err
	}
	defer body.Close()
	reply, err := parseResponses(body, hosted, &t.run.Usage)
	if ctx.Err() != nil {
		return modelReply{}, ctx.Err()
	}
	return reply, err
}

type responseEnvelope struct {
	Status string            `json:"status"`
	Error  json.RawMessage   `json:"error"`
	Output []json.RawMessage `json:"output"`
	Usage  struct {
		Input  int64 `json:"input_tokens"`
		Output int64 `json:"output_tokens"`
	} `json:"usage"`
}
type responseCitation struct {
	Type string `json:"type"`
	URL  string `json:"url"`
	End  int    `json:"end_index"`
}
type responseItem struct {
	Type      string `json:"type"`
	Status    string `json:"status"`
	Role      string `json:"role"`
	Name      string `json:"name"`
	CallID    string `json:"call_id"`
	Arguments string `json:"arguments"`
	Action    struct {
		Type string `json:"type"`
	} `json:"action"`
	Content []struct {
		Type        string             `json:"type"`
		Text        string             `json:"text"`
		Refusal     string             `json:"refusal"`
		Annotations []responseCitation `json:"annotations"`
	} `json:"content"`
}

// Never execute streamed partial calls. Only a completed envelope is actionable.
func completedEnvelope(body io.Reader) (responseEnvelope, error) {
	var res responseEnvelope
	const limit = 12 << 20
	reader := bufio.NewReader(io.LimitReader(body, limit+1))
	// Some relays return a single JSON envelope even when streaming was requested.
	for {
		b, err := reader.Peek(1)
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
		if err != nil || len(raw) > limit || !utf8.Valid(raw) || json.Unmarshal(raw, &res) != nil {
			return res, errors.New("response_invalid")
		}
		return res, nil
	}
	lines := bufio.NewScanner(reader)
	lines.Buffer(make([]byte, 64<<10), limit)
	for lines.Scan() {
		line := lines.Bytes()
		if !utf8.Valid(line) {
			return res, errors.New("response_invalid")
		}
		payload, ok := bytes.CutPrefix(line, []byte("data:"))
		if !ok {
			continue
		}
		payload = bytes.TrimSpace(payload)
		if bytes.Equal(payload, []byte("[DONE]")) {
			break
		}
		var event struct {
			Type     string           `json:"type"`
			Response responseEnvelope `json:"response"`
		}
		if json.Unmarshal(payload, &event) != nil {
			return res, errors.New("response_invalid")
		}
		switch event.Type {
		case "response.completed":
			return event.Response, nil
		case "response.incomplete":
			return res, errors.New("output_or_context_limit")
		case "response.failed", "error":
			return res, errors.New("generation_failed")
		}
	}
	return res, errors.New("response_interrupted")
}

func parseResponses(raw io.Reader, hosted bool, u *usage) (modelReply, error) {
	var r modelReply
	res, err := completedEnvelope(raw)
	if err != nil {
		return r, err
	}
	if res.Status == "incomplete" {
		return r, errors.New("output_or_context_limit")
	}
	if res.Status != "completed" || len(res.Error) > 0 && string(res.Error) != "null" {
		return r, errors.New("generation_failed")
	}
	if res.Usage.Input < 0 || res.Usage.Output < 0 || res.Usage.Input > 1<<32 || res.Usage.Output > 1<<32 {
		return r, errors.New("response_invalid")
	}
	u.Input += res.Usage.Input
	u.Output += res.Usage.Output
	var answer []string
	for _, item := range res.Output {
		var v responseItem
		if json.Unmarshal(item, &v) != nil {
			return r, errors.New("response_invalid")
		}
		switch v.Type {
		case "reasoning": // returned unchanged to the same provider during this turn
		case "web_search_call":
			if !hosted {
				return r, errors.New("unexpected_web_search")
			}
			switch v.Action.Type {
			case "search":
				u.Search++
			case "open_page", "find_in_page":
				u.Fetch++
			}
		case "function_call":
			if v.Status != "" && v.Status != "completed" {
				return r, errors.New("invalid_tool_call")
			}
			call := toolCall{Type: "function", ID: v.CallID}
			call.Function.Name, call.Function.Args = v.Name, v.Arguments
			r.Calls = append(r.Calls, call)
		case "message":
			if v.Role != "assistant" {
				return r, errors.New("response_invalid")
			}
			for _, part := range v.Content {
				if part.Type == "refusal" {
					answer = append(answer, part.Refusal)
					continue
				}
				if part.Type != "output_text" {
					continue
				}
				text := part.Text
				// A PNG cannot expose clickable citation links. Preserve URLs in the text answer.
				if len(part.Annotations) > 128 || len(text) > 256<<10 {
					return r, errors.New("response_invalid")
				}
				slices.SortStableFunc(part.Annotations, func(a, b responseCitation) int { return cmp.Compare(b.End, a.End) })
				for _, a := range part.Annotations {
					if a.Type != "url_citation" {
						continue
					}
					link, ok := webLink(a.URL)
					if !ok {
						continue
					}
					r.Links = appendReplySource(r.Links, link)
					if !strings.Contains(text, link) {
						runes := []rune(text)
						i := a.End
						if i <= 0 || i > len(runes) {
							i = len(runes)
						}
						text = string(runes[:i]) + " " + link + " " + string(runes[i:])
					}
				}
				answer = append(answer, text)
			}
		default:
			return r, errors.New("unexpected_output_item")
		}
	}
	if len(r.Calls) > 0 {
		r.Finish = "tool_calls"
		r.Items = res.Output
	} else {
		text := strings.TrimSpace(strings.Join(answer, "\n"))
		if len(r.Links) > 0 && (strings.HasPrefix(text, renderMarker+"\n") || strings.HasPrefix(text, renderMarker+"\r\n")) {
			text = strings.TrimSpace(strings.TrimPrefix(text, renderMarker))
		}
		r.Text = &text
		r.Finish = "stop"
	}
	return r, nil
}
