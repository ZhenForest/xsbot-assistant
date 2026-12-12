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
		return nil, errors.New("state exceeds size limit")
	}
	return b, err
}

func encode(value any, limit int) ([]byte, error) {
	b, err := json.Marshal(value)
	if err == nil && len(b) > limit {
		return nil, errors.New("state exceeds size limit")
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

type usage struct {
	Input        int64       `json:"input_tokens,omitempty"`
	Output       int64       `json:"output_tokens,omitempty"`
	Model        int         `json:"model_calls,omitempty"`
	Tools        int         `json:"tool_calls,omitempty"`
	Search       int         `json:"search_calls,omitempty"`
	Fetch        int         `json:"fetch_calls,omitempty"`
	Weather      int         `json:"weather_api_calls,omitempty"`
	Server       serverUsage `json:"server_tool_use,omitzero"`
	ServerErrors []string    `json:"server_tool_errors,omitempty"`
}

type runRecord struct {
	ID          string    `json:"id"`
	Origin      string    `json:"origin"`
	ScheduleID  string    `json:"schedule_id,omitempty"`
	ConfigRev   string    `json:"config_revision,omitempty"`
	Group       string    `json:"group"`
	Slot        time.Time `json:"scheduled_at,omitzero"`
	Created     time.Time `json:"created_at"`
	Started     time.Time `json:"started_at,omitzero"`
	Ended       time.Time `json:"ended_at,omitzero"`
	Status      string    `json:"status"`
	Reason      string    `json:"reason,omitempty"`
	ChatFailure string    `json:"chat_failure,omitempty"`
	Attempt     int       `json:"attempts"`
	MessageID   string    `json:"message_id,omitempty"`
	Confirmed   time.Time `json:"confirmed_at,omitzero"`
	Memory      string    `json:"memory,omitempty"`
	Usage       usage     `json:"usage"`
}

func (r runRecord) inFlight() bool {
	switch r.Status {
	case "claimed", "running", "sending":
		return true
	default:
		return r.Memory == "memory_pending"
	}
}

type ledger struct {
	Version int         `json:"schema_version"`
	Runs    []runRecord `json:"runs"`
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
	for _, r := range l.Runs {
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
	case "claimed", "running", "sending", "send_unavailable", "sent", "send_unknown",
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
	index := slices.IndexFunc(l.Runs, func(old runRecord) bool { return old.ID == r.ID })
	if index < 0 {
		if !p.addRun(&l, r) {
			return errors.New("run_ledger_full")
		}
	} else {
		l.Runs[index] = r
	}
	return p.writeLedger(r.Group, l)
}

func (p *assistant) recoverLedger(group string) error {
	l, err := p.readLedger(group)
	if err != nil {
		return err
	}
	changed := false
	for i := range l.Runs {
		r := &l.Runs[i]
		if !r.inFlight() {
			continue
		}
		changed = true
		r.Ended = p.now().UTC()
		switch {
		case r.Status == "sending":
			r.Status, r.Reason = "send_unknown", "interrupted_during_send"
		case r.Memory == "memory_pending":
			r.Memory = "memory_failed"
			target, _ := groupTarget(r.Group)
			if m, _, err := p.readMemory(target); err == nil && m.contains(r.ID) {
				r.Memory = "memory_committed"
			}
		default:
			r.Status, r.Reason = "interrupted", "process_restarted"
		}
	}
	if changed {
		return p.writeLedger(group, l)
	}
	return nil
}
