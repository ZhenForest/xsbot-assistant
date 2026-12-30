package main

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"time"
	"github.com/ZhenForest/xsbot-core/sdk"
)

type quoteTarget struct {
	ref    sdk.MessageRef
	author string
	at     time.Time
}

func messageNumber(s string) bool {
	id, err := strconv.ParseInt(s, 10, 64)
	return err == nil && id != 0 && decimal(id) == s
}

func (p *assistant) checkQuote(ctx context.Context, q quoteTarget) bool {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	msg, err := p.host.GetMessage(ctx, q.ref)
	if err != nil || msg.Ref != q.ref || q.author != "" && decimal(msg.Sender.ID) != q.author {
		return false
	}
	at, ok := messageTime(msg)
	return !ok || q.at.IsZero() || at.Equal(q.at)
}

// Retain complete recent turns, not just the last N lines in a busy group.
func (m memoryFile) compressible(t *task, keep int) (rounds, older int) {
	for i := len(m.Entries) - 1; i >= 0; i-- {
		e := m.Entries[i]
		if e.Kind == "incoming" {
			continue
		}
		rounds++
		if rounds == keep+1 {
			older = i + 1
		}
	}
	if older == 0 && m.Latest > m.Seen && t.run.Trigger != "" {
		// Under storage or model pressure, also allow an oversized tail to
		// shrink. Protect its newest message even when the rest is summarized.
		for i := len(m.Entries) - 1; i >= 0; i-- {
			if m.Entries[i].Kind == "incoming" && m.Entries[i].Seq > m.Seen {
				older = i
				break
			}
		}
	}
	for i, e := range m.Entries[:older] {
		if e.Kind == "incoming" && (e.MessageID == decimal(t.ref.ID) || t.protected[e.MessageID]) {
			older = i
			break
		}
	}
	return
}

// Project immutable history into the two providers' shared conversation.
// Numbers are meaningful only within this snapshot.
func (c *conversation) describeEvents(t *task) {
	m := c.history
	if m.Version != 2 {
		return
	}
	decide := t != nil && t.run.Trigger != ""
	labels := map[string]int{}
	var events []memoryEntry
	for _, e := range m.Entries {
		if e.Kind == "incoming" && decide && e.MessageID == decimal(t.ref.ID) {
			continue
		}
		prefix := ""
		if decide && e.MessageID != "" {
			id, _ := strconv.ParseInt(e.MessageID, 10, 64)
			c.refs = append(c.refs, quoteTarget{sdk.MessageRef{Target: t.target, ID: id}, e.Author, e.At})
			labels[e.MessageID] = len(c.refs)
			prefix = fmt.Sprintf("[消息 %d]", len(c.refs))
			for i, fileID := range e.FileIDs {
				file, _ := strconv.ParseInt(fileID, 10, 64)
				c.refs = append(c.refs, quoteTarget{sdk.MessageRef{Target: t.target, ID: file}, e.Author, e.At})
				labels[fileID] = len(c.refs)
				prefix += fmt.Sprintf("[后续文件 %d 消息 %d]", i+1, len(c.refs))
			}
			if n := labels[e.ReplyTo]; n > 0 {
				prefix += fmt.Sprintf("[回复消息 %d]", n)
			}
		}
		switch e.Kind {
		case "incoming":
			if decide && e.Seq > m.Seen {
				prefix += "[新消息]"
			}
			if prefix != "" {
				e.User = slices.Clone(e.User)
				e.User[0].Text = prefix + e.User[0].Text
			}
		case "chat":
			e.Assistant = prefix + e.Assistant
		case "sent":
			e.Assistant = prefix + "[我已发言 " + e.Confirmed.In(messageZone).Format(time.RFC3339) + "]\n" + e.Assistant
		case "silent":
			e.Assistant = "[我未发言 " + e.At.In(messageZone).Format(time.RFC3339) + "，仅供自己参考，群友不可见]" + e.Reason
		}
		events = append(events, e)
	}
	c.history.Entries = events
	if !decide {
		return
	}
	if t.proactive() {
		c.tail = "你正在主动查看群聊。当前时间 " + t.messageAt.In(messageZone).Format(time.RFC3339) + "。结合新消息和语境，自行决定是否参与，没有合适的话就保持沉默。"
	} else {
		c.current = slices.Clone(c.current)
		prefix := "[本次找你的消息]"
		if t.run.Trigger == "reply" {
			prefix = "[本次发言者回复了你]"
		}
		if len(c.current) > 0 && c.current[0].Type == "text" {
			c.current[0].Text = prefix + c.current[0].Text
		}
	}
}

// Under stateMu the only concurrent edits within one generation are new
// arrivals. Apply the summary to its original prefix and retain the new tail.
func (p *assistant) commitDecision(ctx context.Context, t *task, base memoryFile, reply *pendingReply) error {
	p.stateMu.Lock()
	defer p.stateMu.Unlock()
	if err := p.checkTask(ctx, t); err != nil {
		return err
	}
	current, old, err := p.readMemory(t.target)
	if err != nil {
		return err
	}
	if current.Generation != base.Generation || len(current.Entries) < len(base.Entries) ||
		!slices.EqualFunc(current.Entries[:len(base.Entries)], base.Entries, func(a, b memoryEntry) bool { return a.ID == b.ID }) {
		return sdk.ErrDocumentConflict
	}
	m := reply.history(base)
	m.Entries = append(slices.Clone(m.Entries), current.Entries[len(base.Entries):]...)
	m.Seen, m.Latest, m.Revision = base.Latest, current.Latest, newID()
	m.BotID = current.BotID
	// Only direct media may leave reusable marks, never tokens or payloads.
	if slices.ContainsFunc(reply.Entry.User, func(part memoryPart) bool { return part.Type == "image" }) {
		for i, e := range m.Entries {
			if e.ID == t.incomingID {
				m.Entries[i].User = reply.Entry.User
				break
			}
		}
	}
	now := p.now().UTC()
	if t.run.Decision == "pass" {
		m.Entries = append(m.Entries, memoryEntry{Kind: "silent", ID: t.run.ID, Reason: reply.Entry.Reason, At: now})
		t.run.Memory = "memory_pending"
	} else {
		p.mu.Lock()
		if v := p.views[t.run.Group]; v != nil {
			g, _ := p.config.group(t.run.Group)
			v.speak(now, g)
		}
		p.mu.Unlock()
	}
	if err := p.putRun(t.run); err != nil {
		t.run.Memory = "memory_failed"
		return err
	}
	t.config.ToolMemory.expire(m.Entries, now, p.taskDocument(t))
	if err := p.saveBounded(t.target, m, old, memoryLimit); err != nil {
		t.run.Memory = "memory_failed"
		return err
	}
	if t.run.Decision == "pass" {
		t.run.Memory = "memory_committed"
	}
	return nil
}

func (e *memoryEntry) captureDelivery(run runRecord) {
	e.MessageID = run.MessageID
	if n := run.confirmedCount(); n > 0 {
		e.MessageID = run.Deliveries[0].MessageID
		for _, item := range run.Deliveries[1:n] {
			e.FileIDs = append(e.FileIDs, item.MessageID)
		}
	}
}

// Each SDK confirmation extends the visible prefix of a single answer.
func (p *assistant) recordConfirmed(t *task, r *pendingReply, at time.Time) error {
	m, old, err := p.readMemory(t.target)
	if err != nil {
		return err
	}
	entry := r.Entry
	entry.User = nil
	entry.Kind = "sent"
	entry.Author = t.botID
	entry.ReplyTo = t.run.QuoteID
	entry.Confirmed = at
	entry.captureDelivery(t.run)
	if len(t.run.Deliveries) > 0 {
		n := t.run.confirmedCount()
		entry.Assistant = r.media[:len(r.media)-(len(t.run.Deliveries)-n)].historyText()
	}
	if i := slices.IndexFunc(m.Entries, func(e memoryEntry) bool { return e.ID == entry.ID }); i >= 0 {
		m.Entries[i] = entry
	} else {
		m.Entries = append(m.Entries, entry)
	}
	m.Revision = newID()
	t.config.ToolMemory.expire(m.Entries, p.now(), p.taskDocument(t))
	return p.saveBounded(t.target, m, old, memoryLimit)
}
