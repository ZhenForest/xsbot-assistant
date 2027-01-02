package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
	"github.com/ZhenForest/xsbot-core/sdk"
)

const (
	configLimit = 1 << 20
	memoryLimit = 8 << 20
	ledgerLimit = 8 << 20
)

var errUncertainWrite = errors.New("state durability uncertain")
var errStateTooLarge = errors.New("state exceeds size limit")

func newID() string {
	var id [16]byte
	_, err := rand.Read(id[:])
	if err != nil {
		panic("random ID unavailable")
	}
	return hex.EncodeToString(id[:])
}

func opaqueID(s string) bool {
	if len(s) != 32 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil && strings.ToLower(s) == s
}

func groupTarget(s string) (sdk.Target, error) {
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n <= 0 || strconv.FormatInt(n, 10) != s {
		return sdk.Target{}, errors.New("群号须为正十进制整数")
	}
	return sdk.Target{Scene: sdk.Group, ID: n}, nil
}

func conversationKey(t sdk.Target) string {
	return string(t.Scene) + "-" + strconv.FormatInt(t.ID, 10)
}

func readFile(path string, limit int) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, int64(limit)+1))
	if len(b) > limit {
		return nil, errStateTooLarge
	}
	return b, err
}

func encode(value any, limit int) ([]byte, error) {
	b, err := json.Marshal(value)
	if err == nil && len(b) > limit {
		return nil, errStateTooLarge
	}
	return b, err
}

func writeFile(path string, b []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".assistant-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	if _, err = f.Write(b); err != nil {
		return err
	}
	if err = f.Sync(); err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	if err = os.Rename(f.Name(), path); err != nil {
		return err
	}
	if err = syncDirectory(dir); err != nil {
		return fmt.Errorf("%w: %v", errUncertainWrite, err)
	}
	return nil
}

func syncDirectory(dir string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

type serverUsage struct {
	Search int64 `json:"tool_search"`
	Fetch  int64 `json:"tool_fetch"`
	Image  int64 `json:"tool_image_search"`
}

type promptCacheUsage struct {
	Input  int64 `json:"input_tokens"`
	Cached int64 `json:"cached_tokens"`
}

type usage struct {
	imageBytes            int
	ScheduleWritten       bool             `json:"schedule_written,omitempty"`
	LongTermMemoryWritten bool             `json:"long_term_memory_written,omitempty"`
	Input                 int64            `json:"input_tokens,omitempty"`
	Output                int64            `json:"output_tokens,omitempty"`
	Cache                 promptCacheUsage `json:"prompt_cache,omitzero"`
	Model                 int              `json:"model_calls,omitempty"`
	Tools                 int              `json:"tool_calls,omitempty"`
	Search                int              `json:"search_calls,omitempty"`
	Fetch                 int              `json:"fetch_calls,omitempty"`
	Weather               int              `json:"weather_api_calls,omitempty"`
	Images                int              `json:"image_generation_calls,omitempty"`
	CodeCalls             int              `json:"code_interpreter_calls,omitempty"`
	Files                 int              `json:"generated_files,omitempty"`
	Server                serverUsage      `json:"server_tool_use,omitzero"`
	ServerErrors          []string         `json:"server_tool_errors,omitempty"`
}

// Each confirmed message is a durable prefix of the plan. The first entry
// can be the rich message (no filename). Later entries are standalone files.
type deliveryRecord struct {
	FileName  string    `json:"file_name,omitempty"`
	MessageID string    `json:"message_id,omitempty"`
	Confirmed time.Time `json:"confirmed_at,omitzero"`
}

type runRecord struct {
	Trigger        string            `json:"trigger,omitempty"`
	Decision       string            `json:"decision,omitempty"`
	QuoteID        string            `json:"quote_id,omitempty"`
	Profile        string            `json:"profile,omitempty"`
	PlanProfile    string            `json:"plan_profile,omitempty"`
	PreviousUsage  []usage           `json:"prior_attempt_usage,omitempty"`
	ScheduleRev    string            `json:"schedule_revision,omitempty"`
	Try            int               `json:"schedule_attempt,omitempty"`
	RetryAt        time.Time         `json:"retry_at,omitzero"`
	Notice         bool              `json:"failure_notice,omitempty"`
	NoticeResult   string            `json:"notice_result,omitempty"`
	Pending        *pendingReply     `json:"pending_reply,omitempty"`
	LegacyAnswer   string            `json:"pending_answer,omitempty"`
	LegacyWrites   map[string]string `json:"schedule_writes,omitempty"`
	PlanTools      string            `json:"plan_tools,omitempty"`
	PlanGeneration *uint64           `json:"plan_memory_generation,omitempty"`
	ID             string            `json:"id"`
	Origin         string            `json:"origin"`
	ScheduleID     string            `json:"schedule_id,omitempty"`
	ConfigRev      string            `json:"config_revision,omitempty"`
	Group          string            `json:"group"`
	Slot           time.Time         `json:"scheduled_at,omitzero"`
	Created        time.Time         `json:"created_at"`
	Started        time.Time         `json:"started_at,omitzero"`
	Ended          time.Time         `json:"ended_at,omitzero"`
	Status         string            `json:"status"`
	Reason         string            `json:"reason,omitempty"`
	ChatFailure    string            `json:"chat_failure,omitempty"`
	Attempt        int               `json:"attempts"`
	Deliveries     []deliveryRecord  `json:"deliveries,omitempty"`
	MessageID      string            `json:"message_id,omitempty"`
	Confirmed      time.Time         `json:"confirmed_at,omitzero"`
	Memory         string            `json:"memory,omitempty"`
	Usage          usage             `json:"usage"`
}

func (r runRecord) confirmedCount() int {
	for i, item := range r.Deliveries {
		if item.MessageID == "" {
			return i
		}
	}
	return len(r.Deliveries)
}

func (r runRecord) inFlight() bool {
	switch r.Status {
	case "claimed", "running", "sending", "retry_wait":
		return true
	default:
		return r.Memory == "memory_pending"
	}
}

type ledger struct {
	Plans   map[string]planProgress `json:"schedule_progress,omitempty"`
	Version int                     `json:"schema_version"`
	Runs    []runRecord             `json:"runs"`
}

func (p *assistant) ledgerPath(group string) string {
	return filepath.Join(p.dir, "state", "chats", group+".json")
}

// Disk operations on ledgers and memory run with stateMu held.
func (p *assistant) readLedger(group string) (ledger, error) {
	l := ledger{Version: 1, Runs: []runRecord{}}
	b, err := readFile(p.ledgerPath(group), ledgerLimit)
	if errors.Is(err, os.ErrNotExist) {
		return l, nil
	}
	if err != nil {
		return l, err
	}
	l = ledger{}
	if sdk.DecodeConfiguration(b, &l) != nil || l.Version != 1 || l.Runs == nil || len(l.Runs) > 256 {
		return l, errors.New("run_ledger_invalid")
	}
	seen := make(map[string]bool, len(l.Runs))
	for i := range l.Runs {
		r := &l.Runs[i]
		// 0.5.0 cached the results of successful writes. Only their presence matters.
		if len(r.LegacyWrites) != 0 {
			r.Usage.ScheduleWritten = true
			r.LegacyWrites = nil
		}
		_, targetErr := groupTarget(r.Group)
		chat := r.Origin == "chat" && r.ScheduleID == "" && r.Slot.IsZero()
		scheduled := r.Origin == "scheduled" && opaqueID(r.ScheduleID) && !r.Slot.IsZero()
		if seen[r.ID] || !opaqueID(r.ID) || targetErr != nil || r.Group != group ||
			r.Created.IsZero() || !validRunStatus(r.Status) || (!chat && !scheduled) {
			return l, errors.New("run_ledger_invalid")
		}
		seen[r.ID] = true
	}
	return l, nil
}

func validRunStatus(status string) bool {
	switch status {
	case "silent", "claimed", "running", "sending", "retry_wait", "send_unavailable", "sent", "send_unknown",
		"skipped", "failed", "canceled", "interrupted":
		return true
	default:
		return false
	}
}

func (p *assistant) writeLedger(group string, l ledger) error {
	b, err := encode(l, ledgerLimit)
	if err != nil {
		return err
	}
	return writeFile(p.ledgerPath(group), b)
}

func (p *assistant) addRun(l *ledger, r runRecord) bool {
	cutoff := p.now().Add(-30 * 24 * time.Hour)
	l.Runs = slices.DeleteFunc(l.Runs, func(old runRecord) bool {
		return !old.inFlight() && old.Created.Before(cutoff)
	})
	if len(l.Runs) >= 256 {
		i := slices.IndexFunc(l.Runs, func(old runRecord) bool { return !old.inFlight() })
		if i < 0 {
			return false
		}
		l.Runs = slices.Delete(l.Runs, i, i+1)
	}
	l.Runs = append(l.Runs, r)
	return true
}

func (p *assistant) putRun(r runRecord) error {
	l, err := p.readLedger(r.Group)
	if err != nil {
		return err
	}
	return p.updateRun(l, r)
}

// The caller holds stateMu from the ledger read through this write.
func (p *assistant) updateRun(l ledger, r runRecord) (err error) {
	done := r.Notice || r.Status == "sent" || !r.inFlight()
	if r.ScheduleID != "" && done {
		defer func() {
			if err == nil {
				p.removeRetryMedia(r.ID)
			}
		}()
	}
	if done || (r.Status != "retry_wait" && len(r.Deliveries) <= 1) {
		r.Pending, r.LegacyAnswer = nil, ""
	} else if r.Pending != nil {
		// The scheduler holds only the reference, never the resolved bytes.
		pending := *r.Pending
		pending.media = nil
		r.Pending = &pending
	}
	index := slices.IndexFunc(l.Runs, func(old runRecord) bool { return old.ID == r.ID })
	if index < 0 {
		if !p.addRun(&l, r) {
			return errors.New("run_ledger_full")
		}
	} else {
		l.Runs[index] = r
	}
	if r.ScheduleRev == "" {
		return p.writeLedger(r.Group, l)
	}
	if l.Plans == nil {
		l.Plans = map[string]planProgress{}
	}
	for id := range l.Plans {
		if row, ok := p.config.schedule(id); !ok || row.Group != r.Group {
			delete(l.Plans, id)
			if p.progress[id].Pending == nil {
				delete(p.progress, id)
			}
		}
	}
	s, ok := p.config.schedule(r.ScheduleID)
	if !ok || s.Group != r.Group {
		if err := p.writeLedger(r.Group, l); err != nil {
			return err
		}
		delete(p.progress, r.ScheduleID)
		return nil
	}
	stat := l.Plans[r.ScheduleID]
	if r.Slot.After(stat.Slot) {
		stat.Count++
		stat.Slot = r.Slot
	}
	if stat.Slot.Equal(r.Slot) {
		stat.update(r)
		l.Plans[r.ScheduleID] = stat
	}
	err = p.writeLedger(r.Group, l)
	if errors.Is(err, errStateTooLarge) && r.Pending != nil {
		// A single native web trace can fill the ledger. Keep the visible turn
		// and summary so the send can still be retried after restart.
		r.Pending.Entry.Web, r.Pending.Entry.Reasoning = nil, nil
		p.host.Log("WARN", "retry_trace_too_large "+r.ID)
		err = p.writeLedger(r.Group, l)
	}
	if err != nil {
		return err
	}
	p.progress[r.ScheduleID] = stat
	return nil
}

// A confirmed send stays sent. A silent decision is complete only if its
// memory entry survived the interruption.
func (p *assistant) interruptRun(r *runRecord, status, reason string) {
	if r.Memory == "memory_pending" {
		r.Memory = "memory_failed"
		target, _ := groupTarget(r.Group)
		if m, _, err := p.readMemory(target); err == nil && m.contains(r.ID) {
			r.Memory = "memory_committed"
		}
		if r.Status == "sent" {
			return
		}
		if r.Decision == "pass" && r.Memory == "memory_committed" {
			r.Status = "silent"
			return
		}
	}
	r.Status, r.Reason = status, reason
}

func (p *assistant) recoverLedger(group string, c *config) error {
	l, err := p.readLedger(group)
	if err != nil {
		return err
	}
	changed := false
	for id, stat := range l.Plans {
		if row, ok := c.schedule(id); ok && row.Group == group {
			p.progress[id] = stat
		}
	}
	for i := range l.Runs {
		r := &l.Runs[i]
		// Between two durable confirmations no SDK call is in flight. Resume
		// the same attempt, including a retry that was queued before shutdown.
		resume := (r.Status == "running" || r.Status == "claimed") && len(r.Deliveries) > 1 &&
			r.Pending != nil && r.Pending.MediaDigest != "" && !r.Notice
		if s, ok := c.schedule(r.ScheduleID); (r.Status == "retry_wait" || resume) && ok &&
			s.Group == group && s.Enabled && s.Revision == r.ScheduleRev {
			stat := p.progress[r.ScheduleID]
			stat.update(*r)
			if resume {
				stat.Pending = r
			}
			p.progress[r.ScheduleID] = stat
			continue
		}
		if !r.inFlight() {
			continue
		}
		changed = true
		r.Ended = p.now().UTC()
		switch {
		case r.Status == "sending":
			r.Status, r.Reason = "send_unknown", "interrupted_during_send"
		case resume || r.Status == "retry_wait":
			// The schedule was removed, disabled or revised before shutdown.
			r.Status, r.Reason, r.RetryAt = "canceled", "schedule_changed", time.Time{}
		default:
			p.interruptRun(r, "interrupted", "process_restarted")
		}
		if stat, ok := l.Plans[r.ScheduleID]; ok && stat.Slot.Equal(r.Slot) {
			stat.update(*r)
			l.Plans[r.ScheduleID] = stat
			if row, exists := c.schedule(r.ScheduleID); exists && row.Group == group {
				p.progress[r.ScheduleID] = stat
			}
		}
		r.Pending, r.LegacyAnswer = nil, ""
	}
	if changed {
		return p.writeLedger(group, l)
	}
	return nil
}
