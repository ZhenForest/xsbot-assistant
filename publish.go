package main

import (
	"context"
	"errors"
	"strconv"
	"time"
	"github.com/ZhenForest/xsbot-core/sdk"
)

// Progress is best-effort. Only the final delivery advances the run, enters
// the scheduled retry ledger, or commits a conversation turn.
func (p *assistant) sendProgress(ctx context.Context, t *task, text string) {
	if p.checkTask(ctx, t) != nil {
		return
	}
	sendCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	result, err := p.host.Send(sendCtx, t.target, replyParts(t.ref, sdk.OutSegment{Kind: sdk.Text, Text: text}))
	if status, _ := sendStatus(t.target, result, err); status != "sent" {
		p.host.Log("WARN", "progress_"+status+" "+t.run.ID)
	}
}

// The ledger records one confirmation per message, in order. Never infer a
// delivery from the overall attempt count or from a filename alone.
func (r *runRecord) prepareDeliveries(plan deliveryPlan) bool {
	if len(plan) == 0 {
		return false
	}
	if len(plan) == 1 && plan[0][0].Kind != sdk.File {
		return len(r.Deliveries) == 0
	}
	restoring := r.Pending != nil && r.Pending.MediaDigest != ""
	if !restoring {
		if len(r.Deliveries) != 0 {
			return false
		}
		r.Deliveries = make([]deliveryRecord, len(plan))
	}
	if len(r.Deliveries) != len(plan) {
		return false
	}
	next := r.confirmedCount()
	for i, parts := range plan {
		record := &r.Deliveries[i]
		name := ""
		if parts[0].Kind == sdk.File {
			name = parts[0].File.Name
		}
		if !restoring {
			record.FileName = name
			continue
		}
		if record.FileName != name {
			return false
		}
		if i < next {
			id, err := strconv.ParseInt(record.MessageID, 10, 64)
			if err != nil || id == 0 || record.Confirmed.IsZero() {
				return false
			}
		} else if record.MessageID != "" || !record.Confirmed.IsZero() {
			return false
		}
	}
	return next < len(plan)
}

func (p *assistant) publish(ctx context.Context, t *task, plan deliveryPlan, memory func(time.Time) error) {
	if !t.run.prepareDeliveries(plan) {
		p.finish(t, "canceled", "retry_delivery_invalid")
		return
	}
	if t.run.ScheduleID != "" && len(plan) > 1 {
		if err := p.saveRetryMedia(&t.run); err != nil {
			p.finish(t, "failed", "retry_media_write_failed")
			return
		}
	}
	for i := t.run.confirmedCount(); i < len(plan); i++ {
		p.stateMu.Lock()
		err := p.checkTask(ctx, t)
		if err != nil {
			p.stateMu.Unlock()
			p.finishError(t, ctx, "publish", err)
			return
		}
		t.run.Status = "sending"
		t.run.Attempt++
		err = p.putRun(t.run)
		p.stateMu.Unlock()
		if err != nil {
			p.host.Log("WARN", "attempt_write_failed "+t.run.ID)
			return
		}
		if err := ctx.Err(); err != nil {
			p.finishError(t, ctx, "publish", err)
			return
		}
		sendCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		result, err := p.host.Send(sendCtx, t.target, plan[i])
		cancel()
		if status, reason := sendStatus(t.target, result, err); status != "sent" {
			p.finish(t, status, reason)
			return
		}
		if err := p.commitSend(t, i, result, memory); err != nil {
			p.host.Log("WARN", "send_result_write_failed "+t.run.ID)
			return
		}
	}
}

func sendStatus(target sdk.Target, result sdk.SendResult, err error) (string, string) {
	if err == nil {
		if result.Ref.Target == target && result.Ref.ID != 0 && !result.ConfirmedAt.IsZero() {
			return "sent", ""
		}
		return "send_unknown", "invalid_send_result"
	}
	var failure *sdk.Error
	if errors.As(err, &failure) && failure.NotSubmitted {
		switch failure.Kind {
		case sdk.Canceled:
			return "canceled", "send_canceled"
		case sdk.Timeout:
			return "failed", "send_timeout_before_submit"
		}
	}
	if sdk.HasKind(err, sdk.Unavailable) {
		return "send_unavailable", "connection_unavailable"
	}
	for _, kind := range []sdk.ErrorKind{sdk.Invalid, sdk.Unsupported, sdk.MediaDisabled, sdk.NoSpace,
		sdk.TooLarge, sdk.Busy, sdk.ShuttingDown, sdk.Expired, sdk.Released, sdk.Revoked} {
		if sdk.HasKind(err, kind) {
			return "failed", string(kind)
		}
	}
	for _, kind := range []sdk.ErrorKind{sdk.NetworkFailure, sdk.Timeout, sdk.Canceled, sdk.ProtocolFailure} {
		if sdk.HasKind(err, kind) {
			return "send_unknown", string(kind)
		}
	}
	return "send_unknown", "unclassified_send_error"
}

func (p *assistant) commitSend(t *task, index int, result sdk.SendResult, memory func(time.Time) error) error {
	p.stateMu.Lock()
	defer p.stateMu.Unlock()
	id := strconv.FormatInt(result.Ref.ID, 10)
	if len(t.run.Deliveries) != 0 {
		item := &t.run.Deliveries[index]
		item.MessageID, item.Confirmed = id, result.ConfirmedAt.UTC()
		if index+1 < len(t.run.Deliveries) {
			t.run.Status = "running"
			if err := p.putRun(t.run); err != nil {
				return err
			}
			// Only chat records a visible prefix. A later confirmation can
			// rebuild the whole prefix even if this memory write failed.
			if t.run.Trigger != "" && memory != nil && p.checkTask(context.Background(), t) == nil {
				if err := memory(item.Confirmed); err != nil {
					t.run.Memory = "memory_failed"
					p.host.Log("WARN", "memory_write_failed "+t.run.ID)
				} else {
					t.run.Memory = "memory_committed"
				}
			}
			return nil
		}
	}
	t.run.Status, t.run.Reason, t.run.Ended = "sent", "", p.now().UTC()
	if len(t.run.Deliveries) <= 1 {
		t.run.MessageID = id
	}
	t.run.Confirmed = result.ConfirmedAt.UTC()
	t.run.Memory = "memory_not_requested"
	if memory != nil {
		t.run.Memory = "memory_pending"
	}
	if err := p.putRun(t.run); err != nil {
		return err
	}
	if memory == nil {
		return nil
	}
	p.mu.Lock()
	sameEpoch := t.epoch == p.epochs[t.run.Group]
	p.mu.Unlock()
	t.run.Memory = "memory_failed"
	if !sameEpoch {
		t.run.Reason = "memory_generation_changed"
	} else if err := memory(t.run.Confirmed); err != nil {
		p.host.Log("WARN", "memory_write_failed "+t.run.ID)
		if errors.Is(err, errUncertainWrite) {
			return nil
		}
		t.run.Reason = "memory_write_failed"
	} else {
		t.run.Memory = "memory_committed"
	}
	if err := p.putRun(t.run); err != nil {
		p.host.Log("WARN", "memory_result_write_failed "+t.run.ID)
	}
	return nil
}
