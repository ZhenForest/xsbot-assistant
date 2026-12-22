package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
)

// Only the current tool turn replays opaque output items. Later turns rebuild
// authorized function pairs from ordinary memory, without provider item IDs.
func responsesInput(msgs []modelMessage) ([]any, bool, error) {
	var input []any
	video := false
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
		switch parts := m.Content.(type) {
		case []responsePart:
			video = video || slices.ContainsFunc(parts, func(part responsePart) bool { return part.Type == "input_video_reference" })
		case string, *string:
		default:
			return nil, false, errors.New("invalid_input_part")
		}
		input = append(input, map[string]any{"role": m.Role, "content": m.Content})
	}
	return input, video, nil
}

func (p *assistant) completeResponses(ctx context.Context, t *task, msgs []modelMessage, tools []modelTool, maxTokens int, progress func(string)) (modelReply, error) {
	c := t.config
	input, video, err := responsesInput(msgs)
	if err != nil {
		return modelReply{}, err
	}
	req := map[string]any{"model": c.Model, "input": input, "store": false, "stream": true, "max_output_tokens": maxTokens}
	if c.Thinking {
		req["reasoning"] = map[string]string{"effort": c.Effort}
	}
	var declarations []any
	opts := responseOptions{video: video, progress: progress}
	if video {
		declarations = append(declarations, map[string]string{"type": "video_read", "execution": "server"})
	}
	for _, tool := range tools {
		switch tool.Type {
		case codeInterpreterToolName:
			if !p.toolGranted(t, codeInterpreterToolName) {
				return modelReply{}, context.Canceled
			}
			opts.code = &t.code
			declarations = append(declarations, map[string]any{"type": tool.Type, "container": map[string]string{"type": "auto"}})
			continue
		case imageGenerationToolName:
			opts.images = true
			declarations = append(declarations, map[string]string{"type": tool.Type})
			continue
		case webSearchToolName:
			opts.web = true
			declarations = append(declarations, map[string]any{"type": tool.Type, "external_web_access": true})
			continue
		}
		f := tool.Function
		declarations = append(declarations, map[string]any{"type": "function", "name": f.Name, "description": f.Description, "parameters": f.Schema, "strict": false})
	}
	if len(declarations) > 0 {
		req["tools"] = declarations
		req["include"] = []string{"reasoning.encrypted_content"}
	}
	data, err := json.Marshal(req)
	if err != nil {
		return modelReply{}, errors.New("request_invalid")
	}
	if len(data) > responsesRequestBytes {
		return modelReply{}, errors.New("media_too_large")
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
	reply, err := parseResponses(body, opts, &t.run.Usage)
	if ctx.Err() != nil {
		return modelReply{}, ctx.Err()
	}
	if err == nil && opts.code != nil && reply.Finish == "stop" && len(opts.code.files) > 0 {
		files, err := p.downloadResponseFiles(ctx, t)
		if err != nil {
			return modelReply{}, err
		}
		reply.Content = append(reply.Content, files...)
	}
	return reply, err
}
