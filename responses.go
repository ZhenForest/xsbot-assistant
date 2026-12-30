package main

import (
	"context"
	"encoding/json"
	"errors"
	"time"
)

func (p *assistant) responsesChat(ctx context.Context, t *task, c conversation) (chatAnswer, string, error) {
	input := p.responsesInput(t, c)
	var progress func(string)
	if t.run.ScheduleID != "" {
		progress = func(text string) { p.sendProgress(ctx, t, text) }
	}
	var answer chatAnswer
	for {
		if !input.fits(t.config.InputBudget) {
			return chatAnswer{}, "model", errors.New("input_budget_exhausted")
		}
		reply, err := p.completeResponses(ctx, t, input, c.tools, t.config.MaxTokens, modelCallLimit, progress)
		if err != nil {
			return chatAnswer{}, "model", err
		}
		answer.content = append(answer.content, reply.Content...)
		if len(reply.Calls) == 0 {
			return answer, "", nil
		}
		results, err := p.runFunctions(ctx, t, c.tools, reply.Calls)
		if err != nil {
			return chatAnswer{}, "tool", err
		}
		input.continueWith(reply, results)

		// Persist only the portable call/result pairs. The opaque output
		// stays in this request chain and never becomes group history.
		if answer.reasoning == nil {
			answer.reasoning = &rememberedReasoning{Provider: t.config.historyProvider()}
		}
		answer.reasoning.Steps = append(answer.reasoning.Steps, rememberFunctions(reply.Calls, results))
	}
}

func (p *assistant) completeResponses(ctx context.Context, t *task, input responseInput, names []string, maxTokens, callLimit int, progress func(string)) (responseReply, error) {
	c := t.config
	ctx, release, err := p.modelContext(ctx, t, callLimit, time.Duration(c.ChatSeconds)*time.Second)
	if err != nil {
		return responseReply{}, err
	}
	defer release()
	req := map[string]any{"model": c.Model, "input": input.items, "store": false, "stream": true, "max_output_tokens": maxTokens}
	if c.Thinking {
		req["reasoning"] = map[string]string{"effort": c.Effort}
	}
	var declarations []any
	opts := responseOptions{video: input.video, progress: progress}
	if input.video {
		declarations = append(declarations, map[string]string{"type": "video_read", "execution": "server"})
	}
	for _, name := range names {
		switch name {
		case codeInterpreterToolName:
			if !p.toolGranted(t, codeInterpreterToolName) {
				return responseReply{}, context.Canceled
			}
			opts.code = &t.code
			declarations = append(declarations, map[string]any{"type": name, "container": map[string]string{"type": "auto"}})
			continue
		case imageGenerationToolName:
			opts.images = true
			declarations = append(declarations, map[string]string{"type": name})
			continue
		case webSearchToolName:
			opts.web = true
			declarations = append(declarations, map[string]any{"type": name, "external_web_access": true})
			continue
		}
		tool, ok := p.localTool(c, name)
		if !ok {
			continue
		}
		f := tool.spec
		declarations = append(declarations, map[string]any{"type": "function", "name": f.Name, "description": f.Description, "parameters": f.Schema, "strict": false})
	}
	if len(declarations) > 0 {
		req["tools"] = declarations
		req["include"] = []string{"reasoning.encrypted_content"}
	}
	data, err := json.Marshal(req)
	if err != nil {
		return responseReply{}, errors.New("request_invalid")
	}
	if len(data) > responsesRequestBytes {
		return responseReply{}, errors.New("media_too_large")
	}
	reply, err := p.requestResponses(ctx, t, data, opts, callLimit)
	if err == nil && opts.code != nil && len(reply.Calls) == 0 && !reply.Refused && len(opts.code.files) > 0 {
		files, err := p.downloadResponseFiles(ctx, t)
		if err != nil {
			return responseReply{}, err
		}
		reply.Content = append(reply.Content, files...)
	}
	return reply, err
}
