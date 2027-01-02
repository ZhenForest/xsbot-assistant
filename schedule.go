package main

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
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

// Counts live beside the run record, independently of the 256-run retention
// window. Pending is reconstructed from the ledger on restart.
type planProgress struct {
	Count   int        `json:"triggered"`
	Slot    time.Time  `json:"slot"`
	Through time.Time  `json:"through"`
	Status  string     `json:"status"`
	Pending *runRecord `json:"-"`
}

func (stat *planProgress) update(r runRecord) {
	stat.Status = r.Status
	stat.Through = later(stat.Through, later(r.Slot, r.Ended))
	stat.Pending = nil
	if r.Status == "retry_wait" {
		stat.Pending = &r
	}
}

func (r *runRecord) deferRetry(now time.Time) {
	if r.Notice {
		return
	}
	r.Status = "retry_wait"
	r.RetryAt = now.Add(30 * time.Second).UTC()
	if r.Try >= 4 {
		r.Notice = true
		r.RetryAt = now.UTC()
	}
}

func (p *assistant) sendFailureNotice(ctx context.Context, t *task) {
	s, ok := t.config.schedule(t.run.ScheduleID)
	if !ok {
		p.finish(t, "canceled", "notice_canceled")
		return
	}
	loc, _ := time.LoadLocation(s.Zone)
	// Keep provider details, raw errors and credentials out of the group.
	cause := "暂时无法完成任务"
	switch {
	case t.run.Reason == "chat_queue_full" || t.run.Reason == "queue_expired":
		cause = "群聊队列繁忙"
	case t.run.ChatFailure != "":
		phase, _, _ := strings.Cut(t.run.ChatFailure, ":")
		cause = firstNonempty(map[string]string{"model": "模型未能生成答复", "tool": "工具调用失败", "memory": "群记忆读取失败", "summary": "历史摘要失败"}[phase], cause)
	case t.run.Attempt > 0:
		cause = "群消息未能发送"
	}
	msg := fmt.Sprintf("定时任务「%s」执行失败，已重试 3 次。%s。计划时间 %s，详情请查看运行记录。", firstNonempty(s.Name, s.ID[:8]), cause, t.run.Slot.In(loc).Format("2006-01-02 15:04 MST"))
	if n := t.run.confirmedCount(); n > 0 {
		msg = fmt.Sprintf("定时任务「%s」已确认发送 %d/%d 条消息，重试 3 次后仍未全部发出。计划时间 %s，详情请查看运行记录。", firstNonempty(s.Name, s.ID[:8]), n, len(t.run.Deliveries), t.run.Slot.In(loc).Format("2006-01-02 15:04 MST"))
	}
	p.stateMu.Lock()
	if p.checkTask(ctx, t) != nil {
		p.stateMu.Unlock()
		p.finish(t, "canceled", "notice_canceled")
		return
	}
	t.run.Status = "sending"
	err := p.putRun(t.run)
	p.stateMu.Unlock()
	if err != nil {
		p.host.Log("WARN", "notice_write_failed "+t.run.ID)
		return
	}
	sendCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	result, err := p.host.Send(sendCtx, t.target, []sdk.OutSegment{{Kind: sdk.Text, Text: msg}})
	cancel()
	t.run.NoticeResult, _ = sendStatus(t.target, result, err)
	p.finish(t, "failed", t.run.Reason)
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
	timers := map[string]time.Time{}
	for {
		p.tick(timers)
		p.tickViews()
		select {
		case <-p.ctx.Done():
			return
		case <-p.wake:
		case <-ticker.C:
		}
	}
}

func (p *assistant) busySchedule(id string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, t := range p.activeByGroup {
		if t.run.ScheduleID == id {
			return true
		}
	}
	return slices.ContainsFunc(p.chatQueue, func(t *task) bool { return t.run.ScheduleID == id })
}

func (c *config) copySchedules() *config {
	result := *c
	result.Revision = newID()
	result.Schedules = slices.Clone(c.Schedules)
	return &result
}

func (p *assistant) tick(timers map[string]time.Time) {
	p.stateMu.Lock()
	defer p.stateMu.Unlock()
	c, err := p.managementConfig(p.ctx, "")
	if err != nil {
		return
	}
	now := p.now().UTC()
	key := func(s schedule) string { return s.Revision + ":" + strconv.Itoa(c.PlanMin) }
	for rev := range timers {
		if !slices.ContainsFunc(c.Schedules, func(s schedule) bool { return key(s) == rev }) {
			delete(timers, rev)
		}
	}
	for id, stat := range p.progress {
		if _, ok := c.schedule(id); !ok && stat.Pending == nil {
			delete(p.progress, id)
			continue
		}
		if r := stat.Pending; r != nil && !c.scheduleActive(id, r.ScheduleRev) {
			canceled := *r
			canceled.Status, canceled.Reason, canceled.Ended = "canceled", "schedule_changed", now
			canceled.RetryAt = time.Time{}
			if err := p.putRun(canceled); err != nil {
				p.host.Log("WARN", "retry_cancel_failed "+id)
			}
		}
	}
	for i, s := range c.Schedules {
		if !s.Enabled || p.busySchedule(s.ID) {
			continue
		}
		stat := p.progress[s.ID]
		if r := stat.Pending; r != nil {
			if r.ScheduleRev == s.Revision && !r.RetryAt.After(now) {
				next := *r
				if !next.Notice && next.Status == "retry_wait" {
					next.Try++
					next.PreviousUsage = append(slices.Clone(next.PreviousUsage), next.Usage)
					next.Usage = usage{}
					next.ChatFailure, next.Reason = "", ""
				}
				p.admitSchedule(s, next)
			}
			continue
		}
		slot, known := timers[key(s)]
		if !known || now.Sub(slot) >= time.Minute || !slot.After(stat.Through) {
			slot = p.dueSlot(s, stat, c.PlanMin, now, !known)
			timers[key(s)] = slot
		}
		if slot.IsZero() {
			changed := c.copySchedules()
			if s.AutoDelete {
				changed.Schedules = slices.Delete(changed.Schedules, i, i+1)
			} else {
				row := &changed.Schedules[i]
				row.Enabled, row.Revision, row.Since = false, newID(), now
			}
			if err := p.commitConfig(p.ctx, changed); err != nil {
				p.host.Log("WARN", "schedule_expiry_write_failed "+s.ID)
			}
			return // publication wakes the scheduler with a new snapshot
		}
		if slot.After(now) {
			continue
		}
		delete(timers, key(s))
		r := runRecord{ID: stableID("scheduled:" + s.ID + ":" + slot.Format(time.RFC3339)), Origin: "scheduled", Group: s.Group, ScheduleID: s.ID, ScheduleRev: s.Revision, Slot: slot, Created: now, Try: 1}
		p.admitSchedule(s, r)
	}
}

func (p *assistant) dueSlot(s schedule, stat planProgress, minimum int, now time.Time, first bool) time.Time {
	if s.remaining(stat.Count) == 0 {
		return time.Time{}
	}
	cal, err := s.calendar()
	if err != nil {
		return time.Time{}
	}
	cutoff := later(s.Since, stat.Through)
	if minimum > 1 {
		cutoff = later(cutoff, stat.Slot.Add(time.Duration(minimum)*time.Minute-time.Nanosecond))
	}
	// Only the latest missed occurrence can be replayed. Dead time while
	// running another attempt is covered by Through, including retry waits.
	if first && s.CatchUp > 0 && s.Since.Before(p.started) && stat.Through.Before(p.started) {
		floor := later(cutoff, now.Add(-time.Duration(s.CatchUp)*time.Minute-time.Nanosecond))
		slot := cal.Next(floor)
		if !slot.IsZero() && !slot.After(now) {
			lo, hi := slot.Unix(), now.Unix()
			for lo < hi {
				mid := (lo + hi + 1) / 2
				candidate := cal.Next(time.Unix(mid-1, 0))
				if candidate.IsZero() || candidate.After(now) {
					hi = mid - 1
				} else {
					slot = candidate
					lo = slot.Unix()
				}
			}
			return slot
		}
	}
	return cal.Next(later(cutoff, later(p.started, now.Add(-time.Minute))))
}

func (p *assistant) admitSchedule(s schedule, r runRecord) {
	r.Status = "claimed"
	r.RetryAt, r.Ended = time.Time{}, time.Time{}
	if err := p.putRun(r); err != nil {
		p.host.Log("WARN", "schedule_claim_failed "+s.ID)
		return
	}
	if result := p.queueSchedule(s.Prompt, r); !result.Accepted {
		r.Reason, r.Ended = result.Reason, p.now().UTC()
		r.deferRetry(p.now())
		if err := p.putRun(r); err != nil {
			p.host.Log("WARN", "retry_write_failed "+s.ID)
		}
	}
}

func (p *assistant) queueSchedule(prompt string, r runRecord) sdk.DeliveryResult {
	target, _ := groupTarget(r.Group)
	// Schedules already have a validated, text-only prompt and a fixed slot.
	now, at := p.now().UTC(), r.Slot.In(messageZone)
	parts := []chatPart{speakerPart("定时任务 scheduled_task/" + r.ScheduleID), {text: prompt}, timePart(at, now)}
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.open {
		return sdk.DeliveryResult{Reason: "plugin_unavailable"}
	}
	if _, ok := p.config.group(r.Group); !ok {
		return sdk.DeliveryResult{Reason: "group_unconfigured"}
	}
	if !p.config.scheduleActive(r.ScheduleID, r.ScheduleRev) {
		return sdk.DeliveryResult{Reason: "schedule_inactive"}
	}
	return p.enqueueLocked(&task{run: r, epoch: p.epochs[r.Group], target: target,
		parts: parts, messageAt: at, enqueued: now})
}

func (p *assistant) scheduleView(s schedule, now time.Time) scheduleForm {
	row := s.scheduleForm
	stat := p.progress[s.ID]
	row.Remaining = s.remaining(stat.Count)
	row.Displayed = strconv.Itoa(row.Remaining)
	left := "不限"
	if row.Remaining >= 0 {
		left = strconv.Itoa(row.Remaining)
	}
	row.Summary = fmt.Sprintf("已触发 %d 次 · 剩余 %s", stat.Count, left)
	if stat.Status != "" {
		labels := map[string]string{"claimed": "排队中", "running": "执行中", "sending": "发送中", "retry_wait": "等待重试", "sent": "已发送", "silent": "已沉默", "send_unknown": "发送结果不确定", "failed": "已失败", "canceled": "已取消", "interrupted": "执行中断", "skipped": "已跳过"}
		row.Summary += " · " + firstNonempty(labels[stat.Status], stat.Status)
	}
	if !s.Enabled {
		row.Preview = "已停用"
		return row
	}
	if r := stat.Pending; r != nil {
		row.Summary += " · 下次尝试 " + r.RetryAt.In(messageZone).Format(time.RFC3339)
	}
	cal, err := s.calendar()
	if err != nil {
		return row
	}
	var slots []string
	after := later(now, stat.Through)
	for i := 0; i < 5 && (row.Remaining < 0 || i < row.Remaining); i++ {
		if p.config.PlanMin > 1 {
			after = later(after, stat.Slot.Add(time.Duration(p.config.PlanMin)*time.Minute-time.Nanosecond))
		}
		slot := cal.Next(after)
		if slot.IsZero() {
			break
		}
		slots = append(slots, slot.In(cal.loc).Format(time.RFC3339))
		after = slot.Add(time.Duration(max(1, p.config.PlanMin))*time.Minute - time.Nanosecond)
	}
	row.Preview = strings.Join(slots, "\n")
	return row
}
