package main

import (
	"context"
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
func chatInput(m sdk.Message, now time.Time, sender, protocol string) ([]chatPart, error) {
	maxImages, maxSegments, maxTokens := deepSeekImageCount, 256, 64<<10
	if protocol == "responses" {
		maxImages, maxSegments, maxTokens = responsesImageCount, 256+responsesImageCount, 1<<20
	}
	if len(m.Segments) > maxSegments {
		return nil, errors.New("input_too_large")
	}
	parts := []chatPart{{text: "[发言者：" + sender + "]\n"}}
	var segs, text, tokensSize, images int
	var triggers, hasQuestion, hasAttachment, hasQuotedContent bool
	var add func(sdk.Segment, bool) error
	add = func(s sdk.Segment, quoted bool) error {
		segs++
		text += len(s.Text) + len(s.Payload)
		if segs > maxSegments || text > 64<<10 {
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
			if images > maxImages || tokensSize > maxTokens {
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
			if tokensSize > maxTokens {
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
		if part.attachment != nil {
			total += len(attachmentLabel(part.attachment.name))
		}
	}
	if total > 64<<10 || len(parts) > maxUserParts {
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
	reply := t.run.Pending
	if len(t.run.Deliveries) > 0 && (reply == nil || reply.MediaDigest == "" || reply.Entry.ID != t.run.ID ||
		t.run.PlanProfile == "" || t.run.PlanGeneration == nil) {
		p.finish(t, "canceled", "retry_media_invalid")
		return
	}
	if t.run.ScheduleID != "" {
		if t.run.PlanProfile != "" && t.run.PlanProfile != t.config.historyProvider() {
			p.finish(t, "canceled", "retry_profile_changed")
			return
		}
		if t.run.PlanGeneration != nil && (*t.run.PlanGeneration != m.Generation || permissionRemoved(t.run.PlanTools, g.Tools)) {
			p.finish(t, "canceled", "retry_context_changed")
			return
		}
		generation := m.Generation
		t.run.PlanGeneration = &generation
		t.run.PlanTools = g.Tools
		t.run.PlanProfile = t.config.historyProvider()
	}
	if reply != nil && reply.MediaDigest != "" {
		if t.config.Protocol != "responses" {
			p.finish(t, "canceled", "retry_context_changed")
			return
		}
		if err := p.restoreRetryMedia(&t.run); err != nil {
			p.finish(t, "canceled", "retry_media_invalid")
			return
		}
		allowed := tokens(g.Tools)
		for _, b := range reply.media {
			if b.Image != nil && !slices.Contains(allowed, imageGenerationToolName) ||
				b.File != nil && !slices.Contains(allowed, codeInterpreterToolName) {
				p.finish(t, "canceled", "retry_context_changed")
				return
			}
		}
	}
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
	p.deliverAnswer(ctx, t, g, m, reply)
}

func (p *assistant) deliverAnswer(ctx context.Context, t *task, g groupSettings, m memoryFile, reply *pendingReply) {
	plan := p.answerParts(ctx, t, g, reply)
	p.publish(ctx, t, plan, func(confirmed time.Time) error {
		entry := reply.Entry
		entry.Confirmed = confirmed
		return p.appendMemory(t.target, reply.history(m), entry, t.config.ToolMemory)
	})
}

func (p *assistant) prepareReply(ctx context.Context, t *task, g groupSettings, m memoryFile) (*pendingReply, string, error) {
	if t.config.NeedsReview {
		return nil, "model", errors.New("profile_review_required")
	}
	if t.config.ModelKey == "" && t.run.LegacyAnswer == "" {
		return nil, "model", errors.New("credential_missing")
	}
	defer p.releaseResponseMedia(t)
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
	tools := p.modelTools(t.config, g.Tools)
	reply, phase, err := p.chatResponse(ctx, t, messages, tools)
	if err != nil {
		return nil, phase, err
	}
	// Preserve the question, attachment label and visible reply. The file
	// reference and document-derived tool/analysis context are task-local.
	for i, part := range current {
		current[i].Payload = ""
		if part.Type == "attachment" || part.Type == "attachment_image" {
			current[i] = memoryPart{Type: "text", Text: part.Text}
			reply.reasoning = nil
		}
	}
	for _, v := range t.toolResults {
		if v.name == scheduleToolName {
			reply.reasoning = nil
			break
		}
	}
	entry.Reasoning = reply.reasoning
	pending := newPendingReply(entry, m, history)
	if err := pending.setAnswer(reply.content); err != nil {
		return nil, "model", err
	}
	return pending, "", nil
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
	if err.Error() == "animated_gif" {
		text = attachmentFailureText(err)
	} else if phase == "media" {
		text = "这次无法读取或理解图片。请重新发送图片，或请管理员查看媒体设置。"
	} else if phase == "attachment" {
		text = attachmentFailureText(err)
	}
	p.publish(ctx, t, deliveryPlan{replyParts(t.ref, sdk.OutSegment{Kind: sdk.Text, Text: text})}, nil)
}

type chatAnswer struct {
	content   answerContent
	reasoning *rememberedReasoning
}

func (p *assistant) chatResponse(ctx context.Context, t *task, messages []modelMessage, tools []modelTool) (chatAnswer, string, error) {
	reasoning := &rememberedReasoning{Provider: t.config.historyProvider()}
	var content answerContent
	progress := func(text string) { p.sendProgress(ctx, t, text) }
	for t.run.Usage.Model < modelCallLimit {
		if !t.config.fitsInput(messages) {
			return chatAnswer{}, "model", errors.New("input_budget_exhausted")
		}
		reply, err := p.complete(ctx, t, messages, tools, t.config.MaxTokens, modelCallLimit, progress)
		if err != nil {
			if slices.ContainsFunc(t.parts, isAttachmentPart) && (errors.Is(err, httpStatus(400)) || errors.Is(err, httpStatus(413))) {
				return chatAnswer{}, "attachment", errors.New("attachment_model_rejected")
			}
			return chatAnswer{}, "model", err
		}
		content = append(content, reply.Content...)
		if (reply.Finish == "stop" || reply.Finish == "refusal") && len(reply.Calls) == 0 {
			if t.config.reasoningProvider() != "" {
				reasoning.Final = reply.Reasoning
			}
			if reasoning.Final == nil && len(reasoning.Steps) == 0 {
				reasoning = nil
			}
			return chatAnswer{content: content, reasoning: reasoning}, "", nil
		}
		if reply.Finish != "tool_calls" || len(reply.Calls) == 0 || len(tools) == 0 {
			return chatAnswer{}, "model", errors.New("invalid_output")
		}
		if t.run.Usage.Model >= modelCallLimit || len(reply.Calls) > 3 {
			return chatAnswer{}, "tool", errors.New("tool_budget_exhausted")
		}
		ids := map[string]bool{}
		for _, call := range reply.Calls {
			declared := slices.ContainsFunc(tools, func(t modelTool) bool {
				return t.Function != nil && t.Function.Name == call.Function.Name
			})
			if !declared || call.Type != "function" || ids[call.ID] || !validToolCallID(call.ID) {
				return chatAnswer{}, "tool", errors.New("invalid_tool_call")
			}
			ids[call.ID] = true
		}
		step := reasoningStep{Calls: reply.Calls}
		if t.config.reasoningProvider() != "" {
			step.Text, step.Reasoning = reply.CallText, reply.Reasoning
		}
		msg := step.assistantMessage()
		msg.responseReplay = reply.responseReplay
		messages = append(messages, msg)
		for _, call := range reply.Calls {
			result, err := p.invokeTool(ctx, t, call.ID, call.Function.Name, call.Function.Args)
			if err != nil {
				return chatAnswer{}, "tool", err
			}
			messages = append(messages, modelMessage{Role: "tool", CallID: call.ID, Content: result})
			step.Results = append(step.Results, result)
		}
		reasoning.Steps = append(reasoning.Steps, step)
	}
	return chatAnswer{}, "model", errors.New("generation_budget_exhausted")
}
