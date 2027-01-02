package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"github.com/ZhenForest/xsbot-core/sdk"
)

func fileBlock(name, data string) answerBlock {
	return answerBlock{File: &answerFile{Name: name, Bytes: []byte(data)}}
}

// Inject resolved files at the delivery boundary. No provider tool or download
// is enabled by these tests.
func fileTask(t *testing.T, p *assistant, c *config, content answerContent) (*task, *pendingReply) {
	t.Helper()
	ref := groupMessage(17, "question").Ref
	id := newID()
	r := runRecord{ID: id, Origin: "chat", Group: "103", Created: p.now(), Status: "running"}
	job := &task{run: r, config: c.forGroup("103"), target: ref.Target, ref: ref}
	reply := &pendingReply{Entry: memoryEntry{ID: id, Kind: "chat", User: []memoryPart{{Type: "text", Text: "question"}}}}
	if err := reply.setAnswer(content); err != nil {
		t.Fatal(err)
	}
	return job, reply
}

func TestFileAnswerDelivery(t *testing.T) {
	for _, mode := range []string{"mixed", "files", "single", "partial", "cancel", "memory_failure"} {
		t.Run(mode, func(t *testing.T) {
			h := &fakeHost{dir: t.TempDir()}
			p := pluginForTest(t, h, nil, nil)
			c := configureTest(t, p, func(f *configForm) { f.Groups = []groupSettings{{ID: "103"}} })
			content := answerContent{fileBlock("同名.xlsx", "first"), fileBlock("同名.xlsx", "second")}
			want := 2
			if mode == "single" {
				content, want = content[:1], 1
			} else if mode != "files" {
				content = append(content[:1], answerBlock{Text: "图表"}, answerBlock{Image: []byte("image")}, fileBlock("同名.xlsx", "second"))
				want = 3
			}
			job, reply := fileTask(t, p, c, content)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if mode == "partial" || mode == "cancel" {
				h.send = func(target sdk.Target) (sdk.SendResult, error) {
					if mode == "cancel" {
						cancel()
					}
					if len(h.messages()) == 2 {
						return sdk.SendResult{}, &sdk.Error{Kind: sdk.Unavailable}
					}
					return sdk.SendResult{Ref: sdk.MessageRef{Target: target, ID: 11}, ConfirmedAt: p.now()}, nil
				}
			}
			m := emptyMemory()
			if mode == "memory_failure" {
				m.Revision = newID()
			}
			p.deliverAnswer(ctx, job, c.Groups[0], m, reply)
			run := terminalRun(t, p, "103", job.run.ID)
			mem, _, err := p.readMemory(job.target)
			if err != nil {
				t.Fatal(err)
			}
			sent := h.messages()
			if mode == "partial" || mode == "cancel" {
				want, status := 2, "send_unavailable"
				if mode == "cancel" {
					want, status = 1, "canceled"
				}
				if len(sent) != want || run.Status != status || run.confirmedCount() != 1 || len(mem.Entries) != 0 {
					t.Fatal("unexpected partial delivery", run, sent, mem)
				}
				return
			}
			if len(sent) != want || run.Attempt != want || run.Status != "sent" || run.confirmedCount() != want || run.Confirmed.IsZero() {
				t.Fatal(run, sent)
			}
			if mode == "memory_failure" {
				if run.Memory != "memory_failed" || len(mem.Entries) != 0 {
					t.Fatal(run, mem)
				}
				return
			}
			history := ""
			if mode == "mixed" {
				body := sent[0]
				if len(body) != 3 || body[0].Kind != sdk.Reply || *body[0].Ref != job.ref || body[1].Text != "图表" || string(body[2].Image.Bytes) != "image" {
					t.Fatal(body)
				}
				history = "图表\n[已发送图片]\n"
				sent = sent[1:]
			}
			for i, parts := range sent {
				if len(parts) != 1 || parts[0].Kind != sdk.File || parts[0].File.Name != "同名.xlsx" || string(parts[0].File.Bytes) != []string{"first", "second"}[i] {
					t.Fatal(parts)
				}
				history += "[已发送文件：同名.xlsx]\n"
			}
			if len(mem.Entries) != 1 || mem.Entries[0].Assistant != strings.TrimSuffix(history, "\n") || !mem.Entries[0].Confirmed.Equal(run.Confirmed) {
				t.Fatal(mem.Entries)
			}
		})
	}
	for _, bad := range []answerBlock{fileBlock("../bad", "data"), fileBlock("empty.txt", ""), {Text: "hidden", File: &answerFile{Name: "x", Bytes: []byte("x")}}} {
		var r pendingReply
		if r.setAnswer(answerContent{{Text: "intro"}, bad}) == nil {
			t.Fatal("invalid file accepted")
		}
	}
}

func TestChatDeliveryAfterMemoryFailure(t *testing.T) {
	for _, mode := range []string{"persistent", "recovered", "send_failure"} {
		t.Run(mode, func(t *testing.T) {
			h := &fakeHost{dir: t.TempDir()}
			p := pluginForTest(t, h, nil, nil)
			c := configureTest(t, p, func(f *configForm) { f.Groups = []groupSettings{{ID: "103"}} })
			deliverTest(t, p, ordinary(17, "question"))
			m := waitHistory(t, p, 1)
			job, reply := fileTask(t, p, c, answerContent{{Text: "正文"}, fileBlock("附件.txt", "data")})
			job.run.Trigger, job.run.Decision = "mention", "say"
			// Block only the memory backup. The delivery ledger remains writable.
			backup := p.memoryPath(job.target) + ".bak"
			if err := os.Mkdir(backup, 0700); err != nil {
				t.Fatal(err)
			}
			h.send = func(target sdk.Target) (sdk.SendResult, error) {
				n := len(h.messages())
				if n == 2 {
					switch mode {
					case "recovered":
						if err := os.Remove(backup); err != nil {
							t.Fatal(err)
						}
					case "send_failure":
						return sdk.SendResult{}, &sdk.Error{Kind: sdk.Unavailable}
					}
				}
				return sdk.SendResult{Ref: sdk.MessageRef{Target: target, ID: int64(n)}, ConfirmedAt: p.now()}, nil
			}
			p.deliverAnswer(t.Context(), job, c.Groups[0], m, reply)
			if len(h.messages()) != 2 {
				t.Fatal("memory failure interrupted delivery", job.run)
			}
			run := terminalRun(t, p, "103", job.run.ID)
			got, _, err := p.readMemory(job.target)
			if err != nil {
				t.Fatal(err)
			}
			switch mode {
			case "persistent":
				if run.Status != "sent" || run.confirmedCount() != 2 || run.Memory != "memory_failed" || run.Reason != "memory_write_failed" || len(got.Entries) != 1 {
					t.Fatal(run, got)
				}
			case "recovered":
				if run.Status != "sent" || run.Memory != "memory_committed" || len(got.Entries) != 2 ||
					got.Entries[1].Assistant != reply.Entry.Assistant || got.Entries[1].MessageID != "1" || strings.Join(got.Entries[1].FileIDs, ",") != "2" {
					t.Fatal(run, got)
				}
			case "send_failure":
				if run.Status != "send_unavailable" || run.confirmedCount() != 1 || run.Memory != "memory_failed" || len(got.Entries) != 1 {
					t.Fatal(run, got)
				}
			}
		})
	}
}

func scheduledFileTask(t *testing.T, h *fakeHost) (*assistant, *scheduleClock, *task, *pendingReply) {
	t.Helper()
	p, clock, _ := newScheduleTest(t, h, func(*http.Request) (*http.Response, error) {
		t.Error("unexpected regeneration")
		return nil, fmt.Errorf("offline")
	}, scheduleForm{Kind: "interval", Every: 60, Remaining: -1})
	c := configureTest(t, p, func(f *configForm) {
		f.Models = append(f.Models, relayProfile())
		f.Groups[0].Profile = "relay"
		f.Groups[0].Tools = codeInterpreterToolName
	})
	job, reply := fileTask(t, p, c, answerContent{{Text: "附件"}, fileBlock("a.txt", "private-file-a"), fileBlock("b.txt", "private-file-b"), fileBlock("c.txt", "private-file-c")})
	s := c.Schedules[0]
	job.ref = sdk.MessageRef{}
	job.scheduleRevision = s.Revision
	r := &job.run
	r.Decision = "say"
	r.Origin, r.ScheduleID, r.ScheduleRev, r.Slot, r.Try = "scheduled", s.ID, s.Revision, clock.now(), 1
	r.PlanGeneration, r.PlanTools, r.PlanProfile = new(uint64), c.Groups[0].Tools, job.config.historyProvider()
	r.Pending = reply
	return p, clock, job, reply
}

func TestScheduledFileMemoryAfterLastConfirmation(t *testing.T) {
	h := &fakeHost{dir: t.TempDir()}
	p, _, job, reply := scheduledFileTask(t, h)
	deliverTest(t, p, ordinary(17, "question"))
	m := waitHistory(t, p, 1)
	h.send = func(target sdk.Target) (sdk.SendResult, error) {
		got, _, err := p.readMemory(target)
		if err != nil || got.Revision != m.Revision {
			t.Fatal("scheduled reply committed before final confirmation", err, got)
		}
		return sdk.SendResult{Ref: sdk.MessageRef{Target: target, ID: int64(len(h.messages()))}, ConfirmedAt: p.now()}, nil
	}
	p.deliverAnswer(t.Context(), job, job.config.Groups[0], m, reply)
	got, _, err := p.readMemory(job.target)
	if err != nil || len(got.Entries) != 2 {
		t.Fatal(err, got)
	}
	entry := got.Entries[1]
	if entry.Assistant != reply.Entry.Assistant || entry.MessageID != "1" || strings.Join(entry.FileIDs, ",") != "2,3,4" ||
		!entry.Confirmed.Equal(job.run.Deliveries[3].Confirmed) {
		t.Fatal(entry, job.run)
	}
}

func TestScheduledFileDelivery(t *testing.T) {
	for _, mode := range []string{"restart", "unknown", "corrupt", "revoked", "regrant", "timeout_before_write", "exhausted", "staging_failure"} {
		t.Run(mode, func(t *testing.T) {
			var sends atomic.Int32
			h := &fakeHost{dir: t.TempDir(), send: func(target sdk.Target) (sdk.SendResult, error) {
				n := sends.Add(1)
				if n == 3 && (mode == "unknown" || mode == "timeout_before_write") {
					return sdk.SendResult{}, &sdk.Error{Kind: sdk.Timeout, NotSubmitted: mode == "timeout_before_write"}
				}
				if n == 3 || mode == "exhausted" && n >= 4 && n <= 6 {
					return sdk.SendResult{}, &sdk.Error{Kind: sdk.Unavailable}
				}
				return sdk.SendResult{Ref: sdk.MessageRef{Target: target, ID: int64(n)}, ConfirmedAt: time.Now()}, nil
			}}
			p, clock, job, reply := scheduledFileTask(t, h)
			id, sid := job.run.ID, job.run.ScheduleID
			path := p.retryMediaPath(id)
			if mode == "staging_failure" {
				if err := os.Mkdir(path, 0700); err != nil {
					t.Fatal(err)
				}
			}
			p.deliverAnswer(t.Context(), job, job.config.Groups[0], emptyMemory(), reply)
			if mode == "staging_failure" {
				r := terminalRun(t, p, "103", id)
				if r.Reason != "retry_media_write_failed" || sends.Load() != 0 {
					t.Fatal(r)
				}
				return
			}
			want, status := 3, "canceled"
			if mode == "unknown" {
				status = "send_unknown"
			} else {
				if !pendingTry(p, sid, 1) {
					t.Fatal("not waiting for retry")
				}
				raw, err := os.ReadFile(p.ledgerPath("103"))
				if err != nil || bytes.Contains(raw, []byte(base64.StdEncoding.EncodeToString([]byte("private-file-a")))) {
					t.Fatal("file bytes in ledger", err)
				}
				switch mode {
				case "restart":
					closeTestPlugin(t, p)
					p = pluginForTest(t, h, clock.now, func(*http.Request) (*http.Response, error) {
						t.Error("retried model")
						return nil, fmt.Errorf("offline")
					})
					want, status = 5, "sent"
				case "corrupt":
					if err := os.WriteFile(path, []byte("bad"), 0600); err != nil {
						t.Fatal(err)
					}
				case "timeout_before_write":
					want, status = 5, "sent"
				case "revoked", "regrant":
					configureTest(t, p, func(f *configForm) { f.Groups[0].Tools = "" })
					if mode == "regrant" {
						c := configureTest(t, p, func(f *configForm) { f.Groups[0].Tools = codeInterpreterToolName })
						s := c.Schedules[0]
						if s.ID != sid || s.Revision == job.run.ScheduleRev || !s.Enabled || !s.Anchor.Equal(job.config.Schedules[0].Anchor) {
							t.Fatal("grant restored the old revision or reset the schedule")
						}
						closeTestPlugin(t, p)
						p = pluginForTest(t, h, clock.now, func(*http.Request) (*http.Response, error) {
							t.Error("restarted revoked task")
							return nil, fmt.Errorf("offline")
						})
					}
				case "exhausted":
					for n := 2; n <= 3; n++ {
						clock.advance(p, 30)
						until(t, func() bool { return pendingTry(p, sid, n) })
					}
					want, status = 7, "failed"
				}
				clock.advance(p, 30)
			}
			r := terminalRun(t, p, "103", id)
			sent := h.messages()
			if len(sent) != want || r.Status != status || r.Pending != nil || r.Deliveries[0].MessageID != "1" || r.Deliveries[1].MessageID != "2" ||
				len(sent[0]) != 1 || sent[0][0].Text != "附件" || sent[1][0].File.Name != "a.txt" || sent[2][0].File.Name != "b.txt" {
				t.Fatal(mode, r, sent)
			}
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatal("stale media", err)
			}
			m, _, err := p.readMemory(job.target)
			if err != nil {
				t.Fatal(err)
			}
			if mode == "restart" || mode == "timeout_before_write" {
				if string(sent[3][0].File.Bytes) != "private-file-b" || sent[4][0].File.Name != "c.txt" || r.Attempt != 5 || r.Try != 2 ||
					r.confirmedCount() != 4 || len(m.Entries) != 1 || r.Memory != "memory_committed" {
					t.Fatal(r, m, sent)
				}
			} else if len(m.Entries) != 0 || r.confirmedCount() != 2 {
				t.Fatal(r, m)
			}
			if mode == "exhausted" && (r.NoticeResult != "sent" || !strings.Contains(sent[6][0].Text, "2/4")) {
				t.Fatal(r, sent)
			}
		})
	}
}

func TestSingleFileRetryWithoutImagePermission(t *testing.T) {
	var sends atomic.Int32
	h := &fakeHost{dir: t.TempDir(), send: func(target sdk.Target) (sdk.SendResult, error) {
		if sends.Add(1) == 1 {
			return sdk.SendResult{}, &sdk.Error{Kind: sdk.Unavailable}
		}
		return sdk.SendResult{Ref: sdk.MessageRef{Target: target, ID: 2}, ConfirmedAt: time.Now()}, nil
	}}
	p, clock, job, reply := scheduledFileTask(t, h)
	if err := reply.setAnswer(answerContent{{Text: "  "}, fileBlock("file.txt", "bytes")}); err != nil {
		t.Fatal(err)
	}
	p.deliverAnswer(t.Context(), job, job.config.Groups[0], emptyMemory(), reply)
	clock.advance(p, 30)
	r := terminalRun(t, p, "103", job.run.ID)
	sent := h.messages()
	if r.Status != "sent" || r.MessageID != "2" || r.confirmedCount() != 1 || r.Memory != "memory_committed" ||
		len(sent) != 2 || len(sent[1]) != 1 || string(sent[1][0].File.Bytes) != "bytes" {
		t.Fatal(r, sent)
	}
}

func TestFileRestartBoundaries(t *testing.T) {
	for _, status := range []string{"claimed", "running", "sending", "bad_receipt", "missing_snapshot"} {
		t.Run(status, func(t *testing.T) {
			h := &fakeHost{dir: t.TempDir()}
			p, clock, job, reply := scheduledFileTask(t, h)
			closeTestPlugin(t, p)
			r := &job.run
			plan := p.answerParts(t.Context(), job, job.config.Groups[0], reply)
			if !r.prepareDeliveries(plan) || p.saveRetryMedia(r) != nil {
				t.Fatal("stage")
			}
			r.Attempt, r.Status = 1, status
			r.Deliveries[0].MessageID, r.Deliveries[0].Confirmed = "32", clock.now()
			if status == "bad_receipt" {
				r.Status = "running"
				r.Deliveries[2].MessageID = "31"
			}
			if status == "missing_snapshot" {
				r.Status = "retry_wait"
				r.Pending = nil
			}
			if err := p.putRun(*r); err != nil {
				t.Fatal(err)
			}
			p = pluginForTest(t, h, clock.now, func(*http.Request) (*http.Response, error) {
				t.Error("unexpected model request")
				return nil, fmt.Errorf("offline")
			})
			got := terminalRun(t, p, "103", r.ID)
			sent := h.messages()
			switch status {
			case "sending":
				if got.Status != "send_unknown" || len(sent) != 0 {
					t.Fatal(got, sent)
				}
			case "bad_receipt", "missing_snapshot":
				if got.Status != "canceled" || len(sent) != 0 {
					t.Fatal(got, sent)
				}
			default:
				if got.Status != "sent" || got.Try != 1 || got.Attempt != 4 || len(sent) != 3 || sent[0][0].File.Name != "a.txt" ||
					got.Deliveries[0].MessageID != "32" || got.Memory != "memory_committed" {
					t.Fatal(got, sent)
				}
			}
		})
	}
}
