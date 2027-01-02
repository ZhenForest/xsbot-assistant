package main

import (
	"slices"
	"strconv"
	"strings"
	"github.com/ZhenForest/xsbot-core/sdk"
)

type incoming struct {
	task   *task
	entry  memoryEntry
	lookup bool
}

func decimal(id int64) string { return strconv.FormatInt(id, 10) }

func (p *assistant) acceptIncoming(m sdk.Message) sdk.DeliveryResult {
	group := decimal(m.Ref.Target.ID)
	p.mu.Lock()
	if !p.open {
		p.mu.Unlock()
		return sdk.DeliveryResult{Reason: "plugin_unavailable"}
	}
	g, ok := p.config.group(group)
	if !ok {
		p.mu.Unlock()
		return sdk.DeliveryResult{Reason: "group_unconfigured"}
	}
	epoch := p.epochs[group]
	var protocol string
	if m.WasAtBot {
		profile, _ := p.config.profile(g.Profile)
		protocol = profile.Protocol
	}
	p.mu.Unlock()
	now := p.now().UTC()
	parts, err := chatInput(m, now, protocol)
	if err != nil {
		return sdk.DeliveryResult{Reason: err.Error()}
	}
	id := decimal(m.Ref.ID)
	entry := memoryEntry{ID: stableID("incoming:" + group + ":" + id), Kind: "incoming", MessageID: id, Author: decimal(m.Sender.ID)}
	t := &task{incomingID: entry.ID, target: m.Ref.Target, ref: m.Ref, senderID: m.Sender.ID, parts: parts, epoch: epoch, enqueued: now,
		run: runRecord{ID: stableID("chat:" + conversationKey(m.Ref.Target) + ":" + id), Group: group, Origin: "chat", Created: now, Status: "claimed"}}
	t.messageAt = messageTime(m)
	entry.At = t.messageAt
	if m.BotID.State == sdk.Present && m.BotID.Value > 0 {
		t.botID = decimal(m.BotID.Value)
	}
	item := incoming{task: t}
	for _, seg := range m.Segments {
		if seg.Kind != sdk.Reply || seg.Unknown != nil || seg.Ref == nil || seg.Ref.Target != t.target || seg.Ref.ID == 0 {
			continue
		}
		entry.ReplyTo = decimal(seg.Ref.ID)
		if q := seg.Quoted; q != nil {
			if q.Ref == *seg.Ref && t.botID != "" && q.Sender.ID == m.BotID.Value {
				t.run.Trigger = "reply"
			}
		} else {
			item.lookup = t.botID != ""
		}
		break
	}
	if m.WasAtBot {
		t.run.Trigger = "mention"
	}
	var body strings.Builder
	for _, part := range parts {
		switch {
		case part.image:
			body.WriteString("[图片]")
		case part.attachment != nil:
			body.WriteString(attachmentLabel(part.attachment.name))
		default:
			body.WriteString(part.text)
		}
	}
	if body.Len() > 64<<10 {
		return sdk.DeliveryResult{Reason: "input_too_large"}
	}
	entry.User = []memoryPart{{Type: "text", Text: body.String()}}
	item.entry = entry
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.open || p.epochs[group] != epoch {
		return sdk.DeliveryResult{Reason: "plugin_unavailable"}
	}
	if len(p.inbox) >= 512 {
		return sdk.DeliveryResult{Reason: "inbox_full"}
	}
	p.inbox = append(p.inbox, item)
	select {
	case p.inboxWake <- struct{}{}:
	default:
	}
	return sdk.DeliveryResult{Accepted: true}
}

// One writer preserves delivery order. It never waits for an LLM or QQ send.
func (p *assistant) storeIncoming() {
	defer p.wait.Done()
	defer func() {
		if recover() != nil {
			p.host.Log("ERROR", "inbox_panic")
			p.stop()
		}
	}()
	for {
		select {
		case <-p.ctx.Done():
		case <-p.inboxWake:
		}
		if p.drainIncoming() {
			return
		}
	}
}

// Keep incoming messages visible to the scheduler until the writer has
// ownership. Otherwise a due poll could get ahead of a direct mention.
func (p *assistant) drainIncoming() bool {
	p.stateMu.Lock()
	defer p.stateMu.Unlock()
	p.mu.Lock()
	batch, closing := p.inbox, !p.open
	p.inbox = nil
	p.mu.Unlock()
	groups := make(map[string][]incoming)
	for _, item := range batch {
		group := item.task.run.Group
		groups[group] = append(groups[group], item)
	}
	for group, items := range groups {
		if err := p.flushIncoming(group, items); err != nil {
			p.host.Log("ERROR", "inbox_write_failed "+group+" "+err.Error())
		}
	}
	return closing
}

func (p *assistant) flushIncoming(group string, batch []incoming) error {
	p.mu.Lock()
	epoch := p.epochs[group]
	p.mu.Unlock()
	target := batch[0].task.target
	m, old, err := p.readMemory(target)
	if err != nil {
		return err
	}
	known := map[string]bool{}
	for _, e := range m.Entries {
		known[e.ID] = true
	}
	start := len(m.Entries)
	var direct []*task
	for _, item := range batch {
		t, e := item.task, item.entry
		if t.epoch != epoch || known[e.ID] {
			continue
		}
		if item.lookup && t.run.Trigger == "" && m.sentBy(e.ReplyTo, t.botID) {
			t.run.Trigger = "reply"
		}
		if t.botID != "" {
			m.BotID = t.botID
		}
		known[e.ID] = true
		m.Latest++
		e.Seq = m.Latest
		m.Entries = append(m.Entries, e)
		if t.run.Trigger != "" {
			direct = append(direct, t)
		}
	}
	if len(m.Entries) == start {
		return nil
	}
	m.Version, m.Revision = 2, newID()
	if err := p.saveBounded(target, m, old, incomingLimit); err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.open {
		for _, t := range direct {
			if r := p.enqueueLocked(t); !r.Accepted {
				p.host.Log("WARN", r.Reason+" "+t.run.ID)
			}
		}
	}
	return nil
}

func (m memoryFile) sentBy(id, bot string) bool {
	for _, e := range m.Entries {
		if (e.Kind == "sent" || e.Kind == "chat") && e.Author == bot && (e.MessageID == id || slices.Contains(e.FileIDs, id)) {
			return true
		}
	}
	return false
}
