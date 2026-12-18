package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"github.com/ZhenForest/xsbot-core/sdk"
)

type chatPart struct {
	text       string
	image      bool
	token      string
	attachment *incomingAttachment
}

var messageZone = time.FixedZone("CST", 8*60*60)

func messageTime(m sdk.Message) (time.Time, bool) {
	if m.MessageTime.State != sdk.Present || m.MessageTime.Value.IsZero() {
		return time.Time{}, false
	}
	t := m.MessageTime.Value.In(messageZone)
	if t.Year() < 1 || t.Year() > 9999 {
		return time.Time{}, false
	}
	return t, true
}

func nameOf(s sdk.Sender) string {
	name := ""
	if s.Card.State == sdk.Present {
		name = strings.TrimSpace(s.Card.Value)
	}
	if name == "" && s.Nickname.State == sdk.Present {
		name = strings.TrimSpace(s.Nickname.Value)
	}
	if len(name) <= 200 && name != "" {
		return fmt.Sprintf("QQ %d（%q）", s.ID, name)
	}
	return fmt.Sprintf("QQ %d", s.ID)
}

// Capture only the bounded, directly usable portion of a delivery. Strings
// and resource tokens are copied as values; SDK metadata trees are discarded.
func chatInput(m sdk.Message, now time.Time, sender string) ([]chatPart, error) {
	if len(m.Segments) > 256 {
		return nil, errors.New("input_too_large")
	}
	parts := []chatPart{{text: "[发言者：" + sender + "]\n"}}
	var segs, text, images, tokensSize int
	var triggers, hasQuestion, hasAttachment, hasQuotedContent bool
	var add func(sdk.Segment, bool) error
	add = func(s sdk.Segment, quoted bool) error {
		segs++
		text += len(s.Text) + len(s.Payload)
		if segs > 256 || text > 64<<10 {
			return errors.New("input_too_large")
		}
		switch s.Kind {
		case sdk.Text:
			if strings.TrimSpace(s.Text) != "" {
				parts = append(parts, chatPart{text: strings.Clone(s.Text)})
				triggers = triggers || !quoted
				hasQuestion = hasQuestion || !quoted
			}
		case sdk.Face:
			parts = append(parts, chatPart{text: sdk.QQFaceText(s)})
			triggers = triggers || !quoted
		case sdk.Image:
			images++
			var token string
			if s.Resource != nil {
				token = s.Resource.Token
				tokensSize += len(token)
			}
			if images > 8 || tokensSize > 64<<10 {
				return errors.New("image_budget_exhausted")
			}
			parts = append(parts, chatPart{image: true, token: strings.Clone(token)})
			triggers = triggers || !quoted
		case sdk.Mention:
			parts = append(parts, chatPart{text: fmt.Sprintf("[提及 QQ %d]", s.UserID)})
		case sdk.MentionAll:
			parts = append(parts, chatPart{text: "[提及全体]"})
		case sdk.Reply:
			if quoted {
				return nil
			}
			if s.Quoted == nil || s.Unknown != nil {
				status := string(s.QuoteStatus)
				if !asciiToken(status, 32) {
					status = "unavailable"
				}
				parts = append(parts, chatPart{text: "[引用内容不可用：" + status + "]"})
				return nil
			}
			header := "\n[引用发言者：" + nameOf(s.Quoted.Sender)
			if ts, ok := messageTime(*s.Quoted); ok {
				header += "，消息时间：" + ts.Format(time.RFC3339)
			}
			parts = append(parts, chatPart{text: header + "]\n"})
			before := len(parts)
			for _, q := range s.Quoted.Segments {
				if err := add(q, true); err != nil {
					return err
				}
			}
			hasQuotedContent = hasQuotedContent || len(parts) > before
			parts = append(parts, chatPart{text: "\n[引用结束]\n"})
		case sdk.File:
			if !m.WasAtBot {
				parts = append(parts, chatPart{text: "[含未读取的消息段]"})
				break
			}
			attachment := captureAttachment(s)
			tokensSize += len(attachment.token)
			if tokensSize > 64<<10 {
				return errors.New("input_too_large")
			}
			parts = append(parts, chatPart{attachment: &attachment})
			hasAttachment, triggers = true, true
		case sdk.Record, sdk.Video, sdk.MarketFace, sdk.Forward, sdk.Card, sdk.XML, sdk.Markdown:
			parts = append(parts, chatPart{text: "[含未读取的消息段]"})
		}
		return nil
	}
	for _, s := range m.Segments {
		if err := add(s, false); err != nil {
			return nil, err
		}
	}
	if !triggers && !(m.WasAtBot && hasQuotedContent) {
		return nil, errors.New("no_chat_content")
	}
	if hasAttachment && !hasQuestion {
		parts = append(parts, chatPart{text: "\n[发言者提供了文件附件，未附带文字问题]"})
	} else if m.WasAtBot && hasQuotedContent && !hasQuestion {
		parts = append(parts, chatPart{text: "\n[发言者引用了上述消息，未附带文字问题]"})
	}
	stamp, ok := messageTime(m)
	label := "消息时间"
	if !ok {
		stamp, label = now.In(messageZone), "系统时间"
	}
	parts = append(parts, chatPart{text: "\n\n[" + label + "：" + stamp.Format(time.RFC3339) + "]"})
	total := 0
	for _, part := range parts {
		total += len(part.text)
	}
	if total > 64<<10 {
		return nil, errors.New("input_too_large")
	}
	return parts, nil
}

func (p *assistant) runChat(ctx context.Context, t *task) {
	unlock, err := p.lockConversation(ctx, t.run.Group)
	if err != nil {
		p.finishError(t, ctx, "conversation", err)
		return
	}
	defer unlock()
	if err := p.checkTask(ctx, t); err != nil {
		p.finishError(t, ctx, "admission", err)
		return
	}
	p.stateMu.Lock()
	m, _, err := p.readMemory(t.target)
	p.stateMu.Unlock()
	if err != nil {
		p.chatFailure(ctx, t, "memory", err)
		return
	}
	g, ok := t.config.group(t.run.Group)
	if !ok {
		p.finish(t, "canceled", "group_unconfigured")
		return
	}
	if t.run.ScheduleID != "" {
		if t.run.PlanGeneration != nil && (*t.run.PlanGeneration != m.Generation || permissionRemoved(t.run.PlanTools, g.Tools)) {
			p.finish(t, "canceled", "retry_context_changed")
			return
		}
		generation := m.Generation
		t.run.PlanGeneration = &generation
		t.run.PlanTools = g.Tools
	}
	reply := t.run.Pending
	if reply == nil {
		var phase string
		reply, phase, err = p.prepareReply(ctx, t, g, m)
		if err != nil {
			p.chatFailure(ctx, t, phase, err)
			return
		}
		if t.run.ScheduleID != "" {
			t.run.Pending = reply
			t.run.LegacyAnswer = ""
		}
	}
	part := p.answerPart(ctx, t, g, reply.Entry.Assistant)
	p.publish(ctx, t, replyParts(t.ref, part), func(confirmed time.Time) error {
		entry := reply.Entry
		entry.Confirmed = confirmed
		return p.appendMemory(t.target, reply.history(m), entry, t.config.ToolMemory)
	})
}

func (p *assistant) prepareReply(ctx context.Context, t *task, g groupSettings, m memoryFile) (*pendingReply, string, error) {
	if t.config.ModelKey == "" && t.run.LegacyAnswer == "" {
		return nil, "model", errors.New("credential_missing")
	}
	current, phase, err := p.prepareChatParts(ctx, t, g)
	if err != nil {
		return nil, phase, err
	}
	entry := memoryEntry{ID: t.run.ID, Kind: "chat", User: current}
	if t.run.LegacyAnswer != "" {
		// 0.5.0 stored only the final text. The scheduled input is deterministic.
		entry.Assistant = t.run.LegacyAnswer
		return &pendingReply{Entry: entry}, "", nil
	}
	t.config.ToolMemory.expire(m.Entries, p.now())
	history, err := p.compress(ctx, t, g, m, current)
	if err != nil {
		return nil, "summary", err
	}
	messages := p.messagesFor(t, g, history, current)
	tools := p.modelTools(g.Tools)
	reply, phase, err := p.chatResponse(ctx, t, messages, tools)
	if err != nil {
		return nil, phase, err
	}
	// Preserve the question, attachment label and visible reply. The file
	// reference and document-derived tool/analysis context are task-local.
	for i, part := range current {
		if part.Type == "attachment" || part.Type == "attachment_image" {
			current[i] = memoryPart{Type: "text", Text: part.Text}
			reply.reasoning = nil
			reply.web = nil
		}
	}
	for _, v := range t.toolResults {
		if v.name == scheduleToolName {
			reply.reasoning = nil
			reply.web = nil
			break
		}
	}
	entry.Assistant, entry.Sources = reply.text, reply.sources
	entry.Reasoning, entry.Web = reply.reasoning, reply.web
	return newPendingReply(entry, m, history), "", nil
}

func (p *assistant) chatFailure(ctx context.Context, t *task, phase string, err error) {
	if ctx.Err() != nil || errors.Is(err, context.Canceled) {
		p.finishError(t, ctx, phase, err)
		return
	}
	t.run.ChatFailure = phase
	if asciiToken(err.Error(), 64) {
		t.run.ChatFailure += ":" + err.Error()
	}
	if t.run.ScheduleID != "" {
		p.finishError(t, ctx, phase, err)
		return
	}
	text := "暂时无法完成这次回复。管理员可在插件管理页查看原因。"
	if phase == "media" {
		text = "这次无法读取或理解图片。请重新发送图片，或请管理员查看媒体设置。"
	} else if phase == "attachment" {
		text = attachmentFailureText(err)
	}
	p.publish(ctx, t, replyParts(t.ref, sdk.OutSegment{Kind: sdk.Text, Text: text}), nil)
}

func replyParts(ref sdk.MessageRef, part sdk.OutSegment) []sdk.OutSegment {
	if ref.ID == 0 {
		return []sdk.OutSegment{part}
	}
	return []sdk.OutSegment{{Kind: sdk.Reply, Ref: &ref}, part}
}

type chatAnswer struct {
	text, sources string
	reasoning     *rememberedReasoning
	web           *webHistory
}

func (p *assistant) chatResponse(ctx context.Context, t *task, messages []modelMessage, tools []modelTool) (chatAnswer, string, error) {
	var reasoning *rememberedReasoning
	if t.config.Protocol == "deepseek" && (t.config.Thinking || hasNativeWeb(tools)) {
		reasoning = &rememberedReasoning{Provider: t.config.historyProvider()}
	}
	var weatherLinks, readLinks []string
	usedWeb := false
	for t.run.Usage.Model < 4 {
		if !fitsInput(messages, t.config.InputBudget) {
			return chatAnswer{}, "model", errors.New("input_budget_exhausted")
		}
		reply, err := p.complete(ctx, t, messages, tools, t.config.MaxTokens)
		if err != nil {
			if slices.ContainsFunc(t.parts, isAttachmentPart) && (errors.Is(err, httpStatus(400)) || errors.Is(err, httpStatus(413))) {
				return chatAnswer{}, "attachment", errors.New("attachment_model_rejected")
			}
			return chatAnswer{}, "model", err
		}
		if text, ok := finalText(reply, 64<<10); ok {
			var web *webHistory
			if reasoning != nil {
				reasoning.Final = reply.Reasoning
				if len(reply.ServerCalls) != 0 || slices.ContainsFunc(reasoning.Steps, func(s reasoningStep) bool { return s.ServerCalls != "" }) {
					web = &webHistory{rememberedReasoning: *reasoning, Content: *reply.Text, ServerCalls: string(reply.ServerCalls)}
					reasoning = nil
				} else if !t.config.Thinking || reasoning.Final == nil && len(reasoning.Steps) == 0 {
					reasoning = nil
				}
			}
			var links []string
			if usedWeb || len(reply.Citations) != 0 {
				text, links = webReply(*reply.Text, t.webSources, readLinks, reply.Citations)
				if text == "" || len(text) > 64<<10 {
					return chatAnswer{}, "model", errors.New("invalid_output")
				}
			}
			for _, link := range weatherLinks {
				links = appendReplySource(links, link)
			}
			return chatAnswer{text: text, sources: strings.Join(links, "\n"), reasoning: reasoning, web: web}, "", nil
		}
		if reply.Finish != "tool_calls" || len(reply.Calls) == 0 || len(tools) == 0 {
			return chatAnswer{}, "model", errors.New("invalid_output")
		}
		if t.run.Usage.Model >= 4 || len(reply.Calls) > 3 {
			return chatAnswer{}, "tool", errors.New("tool_budget_exhausted")
		}
		ids := map[string]bool{}
		for _, call := range reply.Calls {
			if call.Type != "function" || ids[call.ID] || nativeWebTool(call.Function.Name) {
				return chatAnswer{}, "tool", errors.New("invalid_tool_call")
			}
			ids[call.ID] = true
		}
		step := reasoningStep{Text: reply.Text, Calls: reply.Calls, ServerCalls: string(reply.ServerCalls)}
		if reasoning != nil {
			step.Reasoning = reply.Reasoning
			step.Results = make([]string, 0, len(reply.Calls))
		}
		messages = append(messages, step.assistantMessage())
		for _, call := range reply.Calls {
			result, err := p.invokeTool(ctx, t, call.ID, call.Function.Name, call.Function.Args)
			if err != nil {
				return chatAnswer{}, "tool", err
			}
			messages = append(messages, modelMessage{Role: "tool", CallID: call.ID, Content: result})
			if reasoning != nil {
				step.Results = append(step.Results, result)
			}
			switch call.Function.Name {
			case webSearchToolName, webFetchToolName:
				usedWeb = true
				if call.Function.Name == webFetchToolName {
					var page webPage
					if json.Unmarshal([]byte(result), &page) == nil && page.Status == "ok" {
						readLinks = appendReplySource(readLinks, page.URL)
					}
				}
			case weatherToolName:
				var weather forecastResult
				if json.Unmarshal([]byte(result), &weather) == nil && weather.Status == "ok" && weather.Data != nil {
					if link, _, ok := publicLink(weather.Data.Link, 512); ok {
						weatherLinks = appendReplySource(weatherLinks, link)
					}
				}
			}
		}
		if reasoning != nil {
			reasoning.Steps = append(reasoning.Steps, step)
		}
	}
	return chatAnswer{}, "model", errors.New("generation_budget_exhausted")
}

func appendReplySource(links []string, link string) []string {
	if len(links) < 4 && len(strings.Join(links, "\n"))+1+len(link) <= 2<<10 && !slices.Contains(links, link) {
		return append(links, link)
	}
	return links
}
