package main

import (
	"slices"
	"time"
)

type groupView struct {
	cadence
	retry time.Time
}

func (t *task) proactive() bool { return t.run.Trigger == "proactive" }

// Called under mu when a configuration is published.
func (p *assistant) syncViews(c *config) {
	now := p.now()
	for id := range p.views {
		if _, ok := c.group(id); !ok {
			delete(p.views, id)
		}
	}
	for _, g := range c.Groups {
		v := p.views[g.ID]
		if v == nil {
			v = &groupView{}
			p.views[g.ID] = v
		}
		v.due(now, g)
	}
}

// Admit only when a worker is free. No timer jobs sit behind direct requests.
func (p *assistant) tickViews() {
	p.stateMu.Lock()
	defer p.stateMu.Unlock()
	p.mu.Lock()
	if !p.open {
		p.mu.Unlock()
		return
	}
	groups := p.config.Groups
	p.mu.Unlock()
	now := p.now().UTC()
	for _, g := range groups {
		p.mu.Lock()
		v := p.views[g.ID]
		if v == nil || !v.due(now, g) || now.Before(v.retry) || !p.canView(g.ID) {
			p.mu.Unlock()
			continue
		}
		p.mu.Unlock()
		target, _ := groupTarget(g.ID)
		m, _, err := p.readMemory(target)
		p.mu.Lock()
		if err != nil {
			v.retry = now.Add(time.Minute)
		} else if m.Latest == m.Seen {
			v.reset(now, g)
		} else if p.canView(g.ID) {
			t := &task{run: runRecord{ID: newID(), Trigger: "proactive", Group: g.ID, Origin: "chat", Created: now, Status: "claimed"},
				parts: []chatPart{{text: "[本轮查看群消息]"}}, target: target, enqueued: now, epoch: p.epochs[g.ID]}
			v.retry = now.Add(time.Minute)
			p.enqueueLocked(t)
		}
		p.mu.Unlock()
		if err != nil {
			p.host.Log("WARN", "view_memory_failed "+g.ID)
		}
	}
}

func (p *assistant) canView(group string) bool {
	return p.open && len(p.activeByGroup) < maxActiveGroups && p.activeByGroup[group] == nil && len(p.chatQueue) < maxQueuedChats &&
		!slices.ContainsFunc(p.inbox, func(i incoming) bool { return i.task.run.Group == group }) &&
		!slices.ContainsFunc(p.chatQueue, func(t *task) bool { return t.run.Group == group })
}

// One logical decision may involve retries, tool continuations and summaries.
func (p *assistant) beginDecision(t *task, limit int) {
	if t.run.Trigger == "" || limit != modelCallLimit || t.requested {
		return
	}
	t.requested = true
	p.mu.Lock()
	defer p.mu.Unlock()
	if v := p.views[t.run.Group]; v != nil && p.epochs[t.run.Group] == t.epoch {
		g, _ := p.config.group(t.run.Group)
		v.reset(p.now(), g)
		v.retry = time.Time{}
	}
}
