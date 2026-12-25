package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"github.com/ZhenForest/xsbot-core/sdk"
)

var Descriptor = sdk.Descriptor{
	ID: "xsbot-assistant", API: sdk.APIVersion, Name: "xsbot-assistant", Version: "0.9.5",
	Description: "群聊、图文回复、文件生成、工具调用与定时群消息",
}

var (
	_ sdk.Plugin                = (*assistant)(nil)
	_ sdk.QuotedMessageConsumer = (*assistant)(nil)
	_ sdk.Configurable          = (*assistant)(nil)
	_ sdk.ConfigurationActions  = (*assistant)(nil)
	_ sdk.DocumentEditable      = (*assistant)(nil)
)

type task struct {
	run              runRecord
	target           sdk.Target
	ref              sdk.MessageRef
	senderID         int64
	parts            []chatPart
	messageAt        time.Time
	epoch            uint64
	config           *config
	scheduleRevision string
	selfChanged      bool
	selfRevision     string
	observedPlans    map[string]string
	enqueued         time.Time
	cancel           context.CancelFunc
	toolResults      map[string]savedToolResult
	longTerm         longTermContext
	responseUploads  []string
	code             responseCode
	webSources       []webSource
}

type gate struct {
	token chan struct{}
	refs  int
}

type assistant struct {
	// mu covers admission and immutable configuration snapshots. It never
	// spans network or disk I/O. When both are needed, stateMu comes first.
	mu                sync.Mutex
	stateMu           sync.Mutex
	progress          map[string]planProgress    // protected by stateMu
	outlines          map[string]outlinePosition // protected by stateMu
	host              sdk.Host
	dir               string
	client            *http.Client
	now               func() time.Time
	started           time.Time
	ctx               context.Context
	cancel            context.CancelFunc
	open              bool
	config            *config
	wait              sync.WaitGroup
	stopOnce          sync.Once
	done              chan struct{}
	wake              chan struct{}
	modelSlots        chan struct{}
	gates             map[string]*gate
	epochs            map[string]uint64
	active            map[string]*task
	busyChats         map[string]bool
	chatQueue         []*task
	chatCount         int
	testingConnection bool
	tools             map[string]registeredTool
	imagesMu          sync.Mutex
	images            map[imageKey]uploadedImage
	forecastsMu       sync.Mutex
	forecasts         map[forecastCacheKey]cachedForecast
}

func New() sdk.Plugin { return newAssistant() }

func newAssistant() *assistant {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.MaxConnsPerHost = 4
	p := &assistant{
		progress: make(map[string]planProgress),
		outlines: make(map[string]outlinePosition),
		now:      time.Now, modelSlots: make(chan struct{}, 2), wake: make(chan struct{}, 1),
		done: make(chan struct{}), epochs: make(map[string]uint64), gates: make(map[string]*gate),
		active: make(map[string]*task), busyChats: make(map[string]bool),
		images:    make(map[imageKey]uploadedImage),
		forecasts: make(map[forecastCacheKey]cachedForecast),
		client: &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error {
			return errors.New("redirect_rejected")
		}},
	}
	p.registerTools()
	return p
}

func (*assistant) NeedsQuotedMessage() bool { return true }

func (p *assistant) Init(ctx context.Context, h sdk.Host) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	p.host, p.dir = h, h.DataDir()
	if !filepath.IsAbs(p.dir) {
		return errors.New("invalid plugin data directory")
	}
	for _, dir := range []string{"", "memory", "state", "state/chats", "state/images"} {
		if err := os.MkdirAll(filepath.Join(p.dir, dir), 0700); err != nil {
			return errors.New("plugin data directory unavailable")
		}
	}
	for _, dir := range []string{"state", ""} {
		if err := syncDirectory(filepath.Join(p.dir, dir)); err != nil {
			return errors.New("plugin data directory cannot be synchronized")
		}
	}
	if err := p.recoverImport(); err != nil {
		return err
	}
	cfg := defaultConfig()
	path := filepath.Join(p.dir, "config.json")
	b, err := readFile(path, configLimit)
	switch {
	case errors.Is(err, os.ErrNotExist):
		b, err = encode(cfg, configLimit)
		if err == nil {
			err = writeFile(path, b)
		}
	case err == nil:
		cfg, err = decodeStoredConfig(b)
	}
	if err != nil || p.validateConfig(&cfg) != nil {
		return errors.New("plugin configuration missing, unreadable or invalid")
	}
	files, err := os.ReadDir(filepath.Join(p.dir, "state", "chats"))
	if err != nil {
		return errors.New("run ledger directory unavailable")
	}
	for _, f := range files {
		if err := ctx.Err(); err != nil {
			return err
		}
		if f.IsDir() || filepath.Ext(f.Name()) != ".json" {
			continue
		}
		group := strings.TrimSuffix(f.Name(), ".json")
		if _, err := groupTarget(group); err != nil {
			continue
		}
		if err := p.recoverLedger(group, &cfg); err != nil {
			if slices.ContainsFunc(cfg.Schedules, func(s schedule) bool { return s.Group == group }) {
				return errors.New("scheduled group ledger invalid")
			}
			h.Log("WARN", "run_ledger_invalid chat "+group)
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := p.pruneRetryMedia(); err != nil {
		return errors.New("scheduled media directory unavailable")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.ctx != nil {
		return errors.New("plugin already initialized")
	}
	p.ctx, p.cancel = context.WithCancel(context.Background())
	p.started, p.config, p.open = p.now(), &cfg, true
	p.wait.Add(1)
	go p.scheduler()
	return nil
}

func (p *assistant) stop() {
	p.stopOnce.Do(func() {
		p.mu.Lock()
		p.open = false
		if p.cancel != nil {
			p.cancel()
		}
		p.chatQueue = nil
		p.mu.Unlock()
		go func() {
			defer close(p.done)
			p.wait.Wait()
			p.stateMu.Lock()
			p.stateMu.Unlock()
			p.client.CloseIdleConnections()
		}()
	})
}

func (p *assistant) Close(ctx context.Context) error {
	p.stop()
	select {
	case <-p.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func stableID(key string) string {
	h := sha256.Sum256([]byte(key))
	return hex.EncodeToString(h[:16])
}

func (p *assistant) Deliver(m sdk.Message) sdk.DeliveryResult {
	if m.Ref.Target.Scene != sdk.Group || m.Ref.Target.ID <= 0 || m.Ref.ID == 0 ||
		m.BotID.State == sdk.Present && m.BotID.Value == m.Sender.ID {
		return sdk.DeliveryResult{Reason: "unsupported_message"}
	}
	return p.deliver(m, nil, nil)
}

func (p *assistant) deliver(m sdk.Message, source *schedule, planned *runRecord) sdk.DeliveryResult {
	now := p.now().UTC()
	group := strconv.FormatInt(m.Ref.Target.ID, 10)
	run := runRecord{Group: group, Origin: "chat", Created: now, Status: "claimed"}
	sender := nameOf(m.Sender)
	var scheduleRevision string
	if source == nil {
		run.ID = stableID("chat:" + conversationKey(m.Ref.Target) + ":" + strconv.FormatInt(m.Ref.ID, 10))
	} else {
		run = *planned
		sender = "定时任务 scheduled_task/" + source.ID
		scheduleRevision = source.Revision
	}
	messageAt, _ := messageTime(m)
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.open {
		return sdk.DeliveryResult{Reason: "plugin_unavailable"}
	}
	if _, ok := p.config.group(group); !ok {
		return sdk.DeliveryResult{Reason: "group_unconfigured"}
	}
	parts, err := chatInput(m, now, sender, p.config.forGroup(group).Protocol)
	if err != nil {
		return sdk.DeliveryResult{Reason: err.Error()}
	}
	if source != nil && !p.config.scheduleActive(source.ID, source.Revision) {
		return sdk.DeliveryResult{Reason: "schedule_inactive"}
	}
	if _, ok := p.active[run.ID]; ok {
		return sdk.DeliveryResult{Reason: "duplicate_message"}
	}
	groupPending := 0
	for _, queued := range p.chatQueue {
		if queued.run.ID == run.ID {
			return sdk.DeliveryResult{Reason: "duplicate_message"}
		}
		if queued.run.Group == group {
			groupPending++
		}
	}
	if !run.Notice && (len(p.chatQueue) >= 32 || groupPending >= 4) {
		return sdk.DeliveryResult{Reason: "chat_queue_full"}
	}
	p.chatQueue = append(p.chatQueue, &task{
		run: run, epoch: p.epochs[group], target: m.Ref.Target, ref: m.Ref,
		senderID: m.Sender.ID, parts: parts, messageAt: messageAt,
		scheduleRevision: scheduleRevision, enqueued: now,
	})
	p.dispatchLocked()
	return sdk.DeliveryResult{Accepted: true}
}

func (p *assistant) dispatchLocked() {
	if !p.open {
		return
	}
	for p.chatCount < 2 {
		i := slices.IndexFunc(p.chatQueue, func(t *task) bool { return !p.busyChats[t.run.Group] })
		if i < 0 {
			break
		}
		t := p.chatQueue[i]
		p.chatQueue = slices.Delete(p.chatQueue, i, i+1)
		p.busyChats[t.run.Group] = true
		p.chatCount++
		p.launchLocked(t)
	}
}

func (p *assistant) launchLocked(t *task) {
	t.config = p.config.forGroup(t.run.Group)
	ctx, cancel := context.WithTimeout(p.ctx, time.Duration(t.config.ChatSeconds)*time.Second)
	t.cancel = cancel
	p.active[t.run.ID] = t
	p.wait.Add(1)
	go p.runTask(ctx, t)
}

func (p *assistant) runTask(ctx context.Context, t *task) {
	defer p.wait.Done()
	defer t.cancel()
	defer func() {
		if recover() != nil {
			p.host.Log("ERROR", "worker_panic "+t.run.ID)
			p.stop()
			p.recoverTaskPanic(t)
		}
		p.mu.Lock()
		delete(p.active, t.run.ID)
		delete(p.busyChats, t.run.Group)
		p.chatCount--
		p.dispatchLocked()
		p.mu.Unlock()
		if t.run.ScheduleID != "" {
			select {
			case p.wake <- struct{}{}:
			default:
			}
		}
	}()
	// Check persisted message IDs and record the start before any external call.
	if !p.startRun(t) {
		return
	}
	if t.run.Notice {
		p.sendFailureNotice(ctx, t)
		return
	}
	if p.now().Sub(t.enqueued) > 5*time.Minute {
		p.finish(t, "skipped", "queue_expired")
		return
	}
	if err := p.checkTask(ctx, t); err != nil {
		p.finishError(t, ctx, "admission", err)
		return
	}
	p.runChat(ctx, t)
}

func (p *assistant) startRun(t *task) bool {
	p.stateMu.Lock()
	defer p.stateMu.Unlock()
	l, err := p.readLedger(t.run.Group)
	if err != nil {
		p.host.Log("WARN", "run_ledger_invalid chat "+t.run.Group)
		return false
	}
	cutoff := p.now().Add(-30 * 24 * time.Hour)
	if slices.ContainsFunc(l.Runs, func(r runRecord) bool {
		return r.ID == t.run.ID && (r.inFlight() || !r.Created.Before(cutoff)) && !(t.run.ScheduleID != "" && r.Status == "claimed" && t.run.Try == r.Try)
	}) {
		return false
	}
	t.run.Profile = t.config.Name
	t.run.Started, t.run.Status, t.run.ConfigRev = p.now().UTC(), "running", t.config.Revision
	if err := p.putRun(t.run); err != nil {
		p.host.Log("WARN", "state_write_failed "+t.run.ID)
		return false
	}
	return true
}

func (p *assistant) recoverTaskPanic(t *task) {
	p.stateMu.Lock()
	defer p.stateMu.Unlock()
	l, err := p.readLedger(t.run.Group)
	if err != nil {
		return
	}
	i := slices.IndexFunc(l.Runs, func(r runRecord) bool { return r.ID == t.run.ID })
	if i < 0 || !l.Runs[i].inFlight() {
		return
	}
	r := l.Runs[i]
	r.Ended = p.now().UTC()
	switch {
	case r.Status == "sending":
		r.Status, r.Reason = "send_unknown", "worker_panic"
	case r.Memory == "memory_pending":
		r.Memory = "memory_failed"
		if m, _, err := p.readMemory(t.target); err == nil && m.contains(r.ID) {
			r.Memory = "memory_committed"
		}
	default:
		r.Status, r.Reason = "failed", "worker_panic"
	}
	if err := p.putRun(r); err != nil {
		p.host.Log("WARN", "state_write_failed "+t.run.ID)
	}
}

func (p *assistant) finish(t *task, status, reason string) {
	p.stateMu.Lock()
	defer p.stateMu.Unlock()
	t.run.Status, t.run.Reason, t.run.Ended = status, reason, p.now().UTC()
	retryable := status == "send_unavailable" || status == "skipped" || status == "failed" && reason != "retry_media_write_failed"
	if retryable && t.run.ScheduleID != "" && !t.selfChanged && p.checkTask(context.Background(), t) == nil {
		t.run.deferRetry(p.now())
		if !t.run.Notice && t.run.Pending != nil && len(t.run.Pending.media) > 0 {
			if err := p.saveRetryMedia(&t.run); err != nil {
				// Never regenerate media or deliver its history marker.
				t.run.Status, t.run.Reason, t.run.RetryAt = "failed", "retry_media_write_failed", time.Time{}
			}
		}
	}
	if err := p.putRun(t.run); err != nil {
		p.host.Log("WARN", "state_write_failed "+t.run.ID)
	}
}

func (p *assistant) finishError(t *task, ctx context.Context, phase string, err error) {
	status, reason := "failed", phase
	switch {
	case errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled):
		status, reason = "canceled", phase+":canceled"
	case errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded):
		reason = phase + ":timeout"
	case asciiToken(err.Error(), 64):
		reason = phase + ":" + err.Error()
	}
	p.finish(t, status, reason)
}

func (p *assistant) checkTask(ctx context.Context, t *task) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.checkTaskLocked(t)
}

func (p *assistant) checkTaskLocked(t *task) error {
	if !p.open || p.epochs[t.run.Group] != t.epoch {
		return context.Canceled
	}
	if t.run.Origin == "connection" {
		return nil
	}
	if _, ok := p.config.group(t.run.Group); !ok {
		return context.Canceled
	}
	if t.selfChanged {
		row, _ := p.config.schedule(t.run.ScheduleID)
		if row.Revision != t.selfRevision {
			return context.Canceled
		}
	} else if t.run.ScheduleID != "" && !p.config.scheduleActive(t.run.ScheduleID, t.scheduleRevision) {
		return context.Canceled
	}
	return nil
}

func (p *assistant) toolAllowed(t *task, name string) bool {
	if _, ok := p.localTool(t.config, name); !ok {
		return false
	}
	return p.toolGranted(t, name)
}

// Check both the original grant and the current group before a tool side effect.
func (p *assistant) toolGranted(t *task, name string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.checkTaskLocked(t) != nil {
		return false
	}
	groupAtStart, _ := t.config.group(t.run.Group)
	current, _ := p.config.group(t.run.Group)
	return slices.Contains(tokens(groupAtStart.Tools), name) && slices.Contains(tokens(current.Tools), name)
}

func (p *assistant) lockConversation(ctx context.Context, group string) (func(), error) {
	p.mu.Lock()
	g := p.gates[group]
	if g == nil {
		g = &gate{token: make(chan struct{}, 1)}
		p.gates[group] = g
	}
	g.refs++
	p.mu.Unlock()
	unref := func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		g.refs--
		if g.refs == 0 {
			delete(p.gates, group)
		}
	}
	select {
	case g.token <- struct{}{}:
		return func() { <-g.token; unref() }, nil
	case <-ctx.Done():
		unref()
		return nil, ctx.Err()
	}
}

func (p *assistant) managementConfig(ctx context.Context, revision string) (*config, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.open {
		return nil, errors.New("插件当前不可用")
	}
	if revision != "" && p.config.Revision != revision {
		return nil, errors.New("配置修订已变化，请刷新后操作")
	}
	return p.config, nil
}

// The caller holds stateMu through both the disk write and publication.
// This also serializes revocation with document commits and outline updates.
func (p *assistant) commitConfig(ctx context.Context, c *config) error {
	if _, err := p.managementConfig(ctx, ""); err != nil {
		return err
	}
	b, err := encode(c, configLimit)
	if err == nil {
		err = writeFile(filepath.Join(p.dir, "config.json"), b)
	}
	if err != nil {
		if errors.Is(err, errUncertainWrite) {
			p.stop()
		}
		return fmt.Errorf("配置写入失败: %w", err)
	}
	p.publishConfig(c)
	return nil
}

func (p *assistant) publishConfig(c *config) {
	p.mu.Lock()
	for _, g := range p.config.Groups {
		newGroup, ok := c.group(g.ID)
		if !ok || !slices.Contains(tokens(newGroup.Tools), longTermMemoryToolName) {
			delete(p.outlines, g.ID)
		}
		if !ok {
			p.epochs[g.ID]++
		}
		for _, t := range p.active {
			attachmentsRevoked := g.AllowAttachments && !newGroup.AllowAttachments && slices.ContainsFunc(t.parts, isAttachmentPart)
			renderRevoked := g.AllowRender && !newGroup.AllowRender
			if t.run.Group == g.ID && (!ok || t.config.modelProfile != c.forGroup(g.ID).modelProfile || permissionRemoved(g.Tools, newGroup.Tools) || attachmentsRevoked || renderRevoked) {
				t.cancel()
			}
		}
	}
	p.config = c
	for _, t := range p.active {
		if p.checkTaskLocked(t) != nil {
			t.cancel()
		}
	}
	p.mu.Unlock()
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

func permissionRemoved(old, current string) bool {
	for _, name := range tokens(old) {
		if !slices.Contains(tokens(current), name) {
			return true
		}
	}
	return false
}
