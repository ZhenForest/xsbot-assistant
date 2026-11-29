package main

import (
	"time"

	"github.com/ZhenForest/xsbot-core/sdk"
)

// Construct the civil minute using every offset in effect around that date.
// A gap produces no candidate. A repeated minute uses its first UTC instant.
func sessionSlot(date time.Time, clock time.Time, loc *time.Location) time.Time {
	year, month, day := date.Date()
	wall := time.Date(year, month, day, clock.Hour(), clock.Minute(), 0, 0, time.UTC)
	var first time.Time
	for at, limit := wall.Add(-48*time.Hour), wall.Add(48*time.Hour); at.Before(limit); {
		_, offset := at.In(loc).Zone()
		candidate := wall.Add(-time.Duration(offset) * time.Second)
		local := candidate.In(loc)
		y, m, d := local.Date()
		if y == year && m == month && d == day && local.Hour() == clock.Hour() && local.Minute() == clock.Minute() &&
			(first.IsZero() || candidate.Before(first)) {
			first = candidate
		}
		_, next := at.In(loc).ZoneBounds()
		if next.IsZero() || !next.After(at) {
			break
		}
		at = next
	}
	return first
}

func latestSlot(now time.Time, s schedule) time.Time {
	loc, err := time.LoadLocation(s.Zone)
	if err != nil {
		return time.Time{}
	}
	clock, ok := clockTime(s.Time)
	if !ok {
		return time.Time{}
	}
	local := now.In(loc)
	date := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, time.UTC)
	for i := 0; i < 2; i++ {
		slot := sessionSlot(date.AddDate(0, 0, -i), clock, loc)
		if !slot.IsZero() && !slot.After(now) {
			return slot
		}
	}
	return time.Time{}
}

func (p *assistant) scheduler() {
	defer p.wait.Done()
	defer func() {
		if recover() != nil {
			p.host.Log("ERROR", "scheduler_panic")
			p.stop()
		}
	}()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	seen := make(map[string]time.Time)
	for {
		c, err := p.managementConfig(p.ctx, "")
		if err != nil {
			return
		}
		now := p.now()
		for id := range seen {
			if _, ok := c.schedule(id); !ok {
				delete(seen, id)
			}
		}
		for _, s := range c.Schedules {
			if !s.Enabled {
				continue
			}
			slot := latestSlot(now, s)
			if !slot.After(p.started) || !slot.After(s.Since) ||
				now.Sub(slot) >= time.Minute || !slot.After(seen[s.ID]) {
				continue
			}
			seen[s.ID] = slot
			target, _ := groupTarget(s.Group)
			m := sdk.Message{
				Ref:         sdk.MessageRef{Target: target},
				MessageTime: sdk.Optional[time.Time]{State: sdk.Present, Value: slot},
				WasAtBot:    true,
				Segments:    []sdk.Segment{{Kind: sdk.Text, Text: s.Prompt}},
			}
			if result := p.deliver(m, &s); !result.Accepted {
				p.host.Log("WARN", "scheduled_delivery_rejected "+s.ID+" "+result.Reason)
			}
		}
		select {
		case <-p.ctx.Done():
			return
		case <-p.wake:
		case <-ticker.C:
		}
	}
}
