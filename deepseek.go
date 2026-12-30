package main

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

type deepSeekPart struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	File     string `json:"file_id,omitempty"`
	Document bool   `json:"-"`
}

type deepSeekMessage struct {
	Role      string     `json:"role"`
	Content   any        `json:"content"`
	Reasoning *string    `json:"reasoning_content,omitempty"`
	Calls     []toolCall `json:"tool_calls,omitempty"`
	CallID    string     `json:"tool_call_id,omitempty"`
}

type deepSeekTool struct {
	Type     string        `json:"type"`
	Function *toolFunction `json:"function,omitempty"`
}

type deepSeekReply struct {
	Content   answerContent
	CallText  *string
	Reasoning *string
	Calls     []toolCall
	Finish    string
}

func (c modelProfile) reasoningProvider() string {
	if c.Protocol != "deepseek" || !c.Thinking {
		return ""
	}
	return c.historyProvider()
}

func (r deepSeekReply) finalText(limit int) string {
	if r.Finish != "stop" || len(r.Calls) != 0 {
		return ""
	}
	return r.Content.singleText(limit)
}

func (s reasoningStep) assistantMessage() deepSeekMessage {
	return deepSeekMessage{Role: "assistant", Content: s.Text, Reasoning: s.Reasoning, Calls: s.Calls}
}

func (p *assistant) deepSeekTools(names []string) []deepSeekTool {
	var tools []deepSeekTool
	for _, name := range names {
		if tool, ok := p.tools[name]; ok {
			tools = append(tools, deepSeekTool{Type: "function", Function: &tool.spec})
		}
	}
	return tools
}

func (p *assistant) deepSeekMessages(t *task, c conversation) []deepSeekMessage {
	var messages []deepSeekMessage
	if c.system != "" {
		messages = append(messages, deepSeekMessage{Role: "system", Content: c.system})
	}
	if c.history.Summary != "" {
		messages = append(messages, deepSeekMessage{Role: "assistant", Content: c.history.summaryText()})
	}
	allowed := c.tools
	provider := ""
	if slices.ContainsFunc(allowed, func(name string) bool { _, ok := p.tools[name]; return ok }) {
		provider = t.config.reasoningProvider()
	}
	for _, e := range c.history.Entries {
		if e.Kind == "notice" {
			messages = append(messages, deepSeekMessage{Role: "assistant", Content: e.noticeText()})
			continue
		}
		if len(e.User) != 0 {
			messages = append(messages, deepSeekMessage{Role: "user", Content: p.deepSeekContent(t, e.User, false)})
		}
		if e.Kind == "incoming" {
			continue
		}
		answer := deepSeekMessage{Role: "assistant", Content: e.Assistant}
		trace := e.Reasoning
		if trace != nil && len(allowed) > 0 && len(c.current) > 0 {
			private := trace.Provider == provider && provider != ""
			for _, step := range trace.Steps {
				for _, call := range step.Calls {
					if !p.replayable(t.config, allowed, call.Function.Name) {
						private = false
					}
				}
			}
			for _, step := range trace.Steps {
				// Replay authorized pairs without moving private model state between profiles.
				var calls []toolCall
				var results []deepSeekMessage
				for i, call := range step.Calls {
					name := call.Function.Name
					if !p.replayable(t.config, allowed, name) {
						continue
					}
					calls = append(calls, call)
					results = append(results, deepSeekMessage{Role: "tool", CallID: call.ID, Content: step.Results[i]})
				}
				if len(calls) == 0 {
					continue
				}
				msg := deepSeekMessage{Role: "assistant", Calls: calls}
				if private {
					msg = step.assistantMessage()
				}
				messages = append(messages, msg)
				messages = append(messages, results...)
			}
			if private {
				answer.Reasoning = trace.Final
			}
		}
		messages = append(messages, answer)
	}
	if len(c.current) > 0 {
		messages = append(messages, deepSeekMessage{Role: "user", Content: p.deepSeekContent(t, c.current, true)})
		if c.outline != "" {
			messages = append(messages, deepSeekMessage{Role: "user", Content: c.outline})
		}
	}
	if c.tail != "" {
		messages = append(messages, deepSeekMessage{Role: "user", Content: c.tail})
	}
	return messages
}

func fitsDeepSeek(messages []deepSeekMessage, budget int) bool {
	units, images := 0, 0
	for _, msg := range messages {
		units += 8 + len(msg.CallID)
		if msg.Reasoning != nil {
			units += utf8.RuneCountInString(*msg.Reasoning)
		}
		for _, call := range msg.Calls {
			units += utf8.RuneCountInString(call.Function.Args) + len(call.Function.Name) + len(call.ID)
		}
		switch content := msg.Content.(type) {
		case string:
			units += utf8.RuneCountInString(content)
		case *string:
			if content != nil {
				units += utf8.RuneCountInString(*content)
			}
		case []deepSeekPart:
			for _, part := range content {
				if part.Type == "file" {
					if part.Document {
						// The provider expands the document after receiving the request.
						units += 8
					} else {
						units += 4096
						images++
					}
				} else {
					units += utf8.RuneCountInString(part.Text)
				}
			}
		}
	}
	return units <= budget && images <= deepSeekImageCount
}

func (p *assistant) completeDeepSeek(ctx context.Context, t *task, msgs []deepSeekMessage, tools []deepSeekTool, maxTokens, callLimit int) (deepSeekReply, error) {
	ctx, release, err := p.modelContext(ctx, t, callLimit, 90*time.Second)
	if err != nil {
		return deepSeekReply{}, err
	}
	defer release()
	var reply deepSeekReply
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
	p.beginDecision(t, callLimit)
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
	reply = deepSeekReply{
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
					return deepSeekReply{}, errors.New("invalid_output")
				}
				text = strings.TrimSpace(webReferencePattern.ReplaceAllString(text, ""))
			}
			reply.Content = answerContent{{Text: text}}
		}
	case "length":
		return deepSeekReply{}, errors.New("output_or_context_limit")
	case "content_filter":
		return deepSeekReply{}, errors.New("content_filter")
	}
	return reply, nil
}

func (p *assistant) deepSeekChat(ctx context.Context, t *task, c conversation) (chatAnswer, string, error) {
	messages, tools := p.deepSeekMessages(t, c), p.deepSeekTools(c.tools)
	trace := &rememberedReasoning{Provider: t.config.historyProvider()}
	for {
		if !fitsDeepSeek(messages, t.config.InputBudget) {
			return chatAnswer{}, "model", errors.New("input_budget_exhausted")
		}
		reply, err := p.completeDeepSeek(ctx, t, messages, tools, t.config.MaxTokens, modelCallLimit)
		if err != nil {
			return chatAnswer{}, "model", err
		}
		if reply.Finish == "stop" && len(reply.Calls) == 0 {
			if t.config.Thinking {
				trace.Final = reply.Reasoning
			}
			if trace.Final == nil && len(trace.Steps) == 0 {
				trace = nil
			}
			return chatAnswer{content: reply.Content, reasoning: trace}, "", nil
		}
		if reply.Finish != "tool_calls" || len(reply.Calls) == 0 || len(tools) == 0 {
			return chatAnswer{}, "model", errors.New("invalid_output")
		}
		step := reasoningStep{Calls: reply.Calls}
		if t.config.Thinking {
			step.Text, step.Reasoning = reply.CallText, reply.Reasoning
		}
		var calls []functionCall
		for i, call := range reply.Calls {
			if call.Type != "function" {
				return chatAnswer{}, "tool", errors.New("invalid_tool_call")
			}
			calls = append(calls, step.function(i))
		}
		step.Results, err = p.runFunctions(ctx, t, c.tools, calls)
		if err != nil {
			return chatAnswer{}, "tool", err
		}
		messages = append(messages, step.assistantMessage())
		for i, call := range calls {
			messages = append(messages, deepSeekMessage{Role: "tool", CallID: call.CallID, Content: step.Results[i]})
		}
		trace.Steps = append(trace.Steps, step)
	}
}
