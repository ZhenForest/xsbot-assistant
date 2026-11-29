package main

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/ZhenForest/xsbot-core/sdk"
)

func (p *assistant) publish(ctx context.Context, t *task, parts []sdk.OutSegment, memory func(time.Time) error) {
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
	// A cancellation after durable admission can still prevent the SDK call.
	if err := ctx.Err(); err != nil {
		p.finishError(t, ctx, "publish", err)
		return
	}
	sendCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	result, err := p.host.Send(sendCtx, t.target, parts)
	cancel()
	status, reason := sendStatus(t.target, result, err)
	if status == "sent" {
		p.commitSend(t, result, memory)
		return
	}
	p.finish(t, status, reason)
}

func sendStatus(target sdk.Target, result sdk.SendResult, err error) (string, string) {
	if err == nil {
		if result.Ref.Target == target && result.Ref.ID != 0 && !result.ConfirmedAt.IsZero() {
			return "sent", ""
		}
		return "send_unknown", "invalid_send_result"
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

func (p *assistant) commitSend(t *task, result sdk.SendResult, memory func(time.Time) error) {
	p.stateMu.Lock()
	defer p.stateMu.Unlock()
	t.run.Status, t.run.Reason, t.run.Ended = "sent", "", p.now().UTC()
	t.run.MessageID = strconv.FormatInt(result.Ref.ID, 10)
	t.run.Confirmed = result.ConfirmedAt.UTC()
	t.run.Memory = "memory_not_requested"
	if memory != nil {
		t.run.Memory = "memory_pending"
	}
	if err := p.putRun(t.run); err != nil {
		p.host.Log("WARN", "send_result_write_failed "+t.run.ID)
		return
	}
	if memory == nil {
		return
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
			return
		}
		t.run.Reason = "memory_write_failed"
	} else {
		t.run.Memory = "memory_committed"
	}
	if err := p.putRun(t.run); err != nil {
		p.host.Log("WARN", "memory_result_write_failed "+t.run.ID)
	}
}
