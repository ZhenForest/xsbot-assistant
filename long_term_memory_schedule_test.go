package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"
	"time"
	"github.com/ZhenForest/xsbot-core/sdk"
)

func memoryToolCall(id, arguments string) toolCall {
	call := toolCall{ID: id, Type: "function"}
	call.Function.Name, call.Function.Args = "long_term_memory", arguments
	return call
}

func deepSeekMemoryCalls(calls ...toolCall) *http.Response {
	body, err := json.Marshal(map[string]any{"choices": []any{map[string]any{
		"finish_reason": "tool_calls",
		"message":       map[string]any{"role": "assistant", "content": nil, "tool_calls": calls},
	}}})
	if err != nil {
		panic(err)
	}
	return jsonResponse(string(body))
}

func longTermScheduleResults(t *testing.T, r *http.Request) map[string]map[string]any {
	t.Helper()
	var request struct {
		Messages []struct {
			Role    string `json:"role"`
			CallID  string `json:"tool_call_id"`
			Content string `json:"content"`
		} `json:"messages"`
	}
	if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
		t.Errorf("decode model request: %v", err)
		return nil
	}
	results := map[string]map[string]any{}
	for _, message := range request.Messages {
		if message.Role != "tool" {
			continue
		}
		var result map[string]any
		if err := json.Unmarshal([]byte(message.Content), &result); err != nil {
			t.Errorf("decode tool result %s: %v (%s)", message.CallID, err, message.Content)
			continue
		}
		results[message.CallID] = result
	}
	return results
}

func TestLongTermMemoryScheduleRetryAndRestart(t *testing.T) {
	const want = "# 活动\n每周六晚八点。\n"
	const rejected = `{"action":"edit","old_text":"每周六晚八点。","new_text":"每周日晚八点。"}`
	for _, tc := range []struct {
		name    string
		restart bool
	}{{"retry", false}, {"restart", true}} {
		t.Run(tc.name, func(t *testing.T) {
			var clock *scheduleClock
			h := &fakeHost{dir: t.TempDir(), send: func(target sdk.Target) (sdk.SendResult, error) {
				return sdk.SendResult{Ref: sdk.MessageRef{Target: target, ID: 1}, ConfirmedAt: clock.now()}, nil
			}}
			var models atomic.Int32
			var revision atomic.Value
			tr := func(r *http.Request) (*http.Response, error) {
				switch models.Add(1) {
				case 1:
					return deepSeekMemoryCalls(
						memoryToolCall("edit-1", `{"action":"edit","old_text":"","new_text":"# 活动\n每周五晚八点。\n"}`),
						memoryToolCall("edit-2", `{"action":"edit","old_text":"每周五晚八点。","new_text":"每周六晚八点。"}`),
					), nil
				case 2:
					results := longTermScheduleResults(t, r)
					for _, id := range []string{"edit-1", "edit-2"} {
						if res := results[id]; res["status"] != "ok" {
							t.Errorf("same-attempt edit %s = %v", id, res)
						}
					}
					return nil, fmt.Errorf("temporary model failure")
				case 3:
					return deepSeekMemoryCalls(memoryToolCall("read-1", `{"action":"read"}`)), nil
				case 4:
					res := longTermScheduleResults(t, r)["read-1"]
					content, _ := res["content"].(string)
					rev, _ := res["revision"].(string)
					if content != want || rev == "" {
						t.Errorf("read after retry = %v", res)
					}
					revision.Store(rev)
					return deepSeekMemoryCalls(memoryToolCall("edit-3", rejected)), nil
				case 5:
					res := longTermScheduleResults(t, r)["edit-3"]
					if msg, _ := res["error"].(string); msg == "" {
						t.Errorf("prior-attempt edit was not rejected: %v", res)
					}
					return modelText("[SAY]\n已保留首次修改"), nil
				default:
					t.Errorf("unexpected model request %d", models.Load())
					return nil, fmt.Errorf("unexpected model request")
				}
			}
			p, clock, s := newScheduleTest(t, h, tr, scheduleForm{Remaining: 1})
			configureTest(t, p, func(f *configForm) { f.Groups[0].Tools = "long_term_memory" })
			clock.advance(p, 60)
			until(t, func() bool { return pendingTry(p, s.ID, 1) })
			doc := readLongTermTest(t, p, "103")
			if doc.Content != want {
				t.Fatalf("edits not saved before model failure: %q", doc.Content)
			}
			if m := readChatMemoryTest(t, p, "103"); len(m.Entries) != 0 {
				t.Fatalf("unconfirmed turn entered memory: %+v", m)
			}
			if tc.restart {
				closeTestPlugin(t, p)
				p = pluginForTest(t, h, clock.now, tr)
				if doc = readLongTermTest(t, p, "103"); doc.Content != want {
					t.Fatalf("document lost on restart: %q", doc.Content)
				}
			}
			clock.advance(p, 29)
			p.tick(map[string]time.Time{})
			if models.Load() != 2 || len(h.messages()) != 0 {
				t.Fatalf("early retry: models=%d messages=%d", models.Load(), len(h.messages()))
			}
			clock.advance(p, 1)
			until(t, func() bool { return stoppedPlan(p, s.ID) })
			slot := time.Date(2026, 12, 13, 0, 1, 0, 0, time.UTC)
			run := terminalRun(t, p, "103", stableID("scheduled:"+s.ID+":"+slot.Format(time.RFC3339)))
			if run.Status != "sent" || run.Try != 2 || run.Memory != "memory_committed" ||
				len(run.PreviousUsage) != 1 || !run.PreviousUsage[0].LongTermMemoryWritten {
				t.Fatalf("retry run = %+v", run)
			}
			if models.Load() != 5 || len(h.messages()) != 1 || h.messages()[0][0].Text != "已保留首次修改" {
				t.Fatalf("retry requests = %d, messages = %+v", models.Load(), h.messages())
			}
			if doc = readLongTermTest(t, p, "103"); doc.Content != want {
				t.Fatalf("final document = %+v", doc)
			}
			if rev, _ := revision.Load().(string); rev == "" || doc.Revision != rev {
				t.Fatalf("read revision %q != document revision %q", rev, doc.Revision)
			}
			m := readChatMemoryTest(t, p, "103")
			if len(m.Entries) != 1 || m.Entries[0].Assistant != "已保留首次修改" ||
				m.Entries[0].Reasoning == nil || len(m.Entries[0].Reasoning.Steps) != 2 ||
				m.Entries[0].Reasoning.Steps[0].Results[0] == expiredToolResult {
				t.Fatalf("committed memory = %+v", m)
			}
		})
	}
}

func TestLongTermMemoryRevokePending(t *testing.T) {
	h := &fakeHost{dir: t.TempDir(), send: func(sdk.Target) (sdk.SendResult, error) {
		return sdk.SendResult{}, &sdk.Error{Kind: sdk.Unavailable}
	}}
	p, clock, plan := newScheduleTest(t, h, func(*http.Request) (*http.Response, error) {
		return modelText("[SAY]\n待发答复"), nil
	}, scheduleForm{Remaining: 2})
	grant := func(f *configForm) { f.Groups[0].Tools = "manage_schedule,long_term_memory" }
	configureTest(t, p, grant)
	clock.advance(p, 60)
	until(t, func() bool { return pendingTry(p, plan.ID, 1) })
	p.stateMu.Lock()
	id := p.progress[plan.ID].Pending.ID
	p.stateMu.Unlock()
	configureTest(t, p, func(f *configForm) { f.Groups[0].Tools = scheduleToolName })
	configureTest(t, p, grant)
	closeTestPlugin(t, p)
	p = pluginForTest(t, h, clock.now, func(*http.Request) (*http.Response, error) {
		t.Error("stale scheduled answer regenerated")
		return modelText("unexpected"), nil
	})
	clock.advance(p, 30)
	if run := terminalRun(t, p, "103", id); run.Status != "canceled" || len(h.messages()) != 1 {
		t.Fatal("regrant revived a pending answer", run)
	}
}

func TestLongTermMemoryScheduleNextDue(t *testing.T) {
	const initial = "# 阶段\n阶段一\n"
	var clock *scheduleClock
	var sends, models atomic.Int32
	h := &fakeHost{dir: t.TempDir(), send: func(target sdk.Target) (sdk.SendResult, error) {
		n := sends.Add(1)
		return sdk.SendResult{Ref: sdk.MessageRef{Target: target, ID: int64(n)}, ConfirmedAt: clock.now()}, nil
	}}
	tr := func(r *http.Request) (*http.Response, error) {
		switch models.Add(1) {
		case 1:
			return deepSeekMemoryCalls(memoryToolCall("edit-1", `{"action":"edit","old_text":"阶段一","new_text":"阶段二"}`)), nil
		case 2:
			results := longTermScheduleResults(t, r)
			if res := results["edit-1"]; res["status"] != "ok" {
				t.Errorf("first due edit = %v", res)
			}
			return modelText("[SAY]\n第一次"), nil
		case 3:
			return deepSeekMemoryCalls(memoryToolCall("edit-2", `{"action":"edit","old_text":"阶段二","new_text":"阶段三"}`)), nil
		case 4:
			if res := longTermScheduleResults(t, r)["edit-2"]; res["status"] != "ok" {
				t.Errorf("next due edit = %v", res)
			}
			return modelText("[SAY]\n第二次"), nil
		default:
			t.Errorf("unexpected model request %d", models.Load())
			return nil, fmt.Errorf("unexpected model request")
		}
	}
	p, clock, s := newScheduleTest(t, h, tr, scheduleForm{Remaining: 2})
	configureTest(t, p, func(f *configForm) { f.Groups[0].Tools = "long_term_memory" })
	doc := readLongTermTest(t, p, "103")
	if _, err := p.SaveDocument(context.Background(), "long_term_memory", doc.Key, doc.Revision, initial); err != nil {
		t.Fatal(err)
	}
	firstSlot := time.Date(2026, 12, 13, 0, 1, 0, 0, time.UTC)
	secondSlot := firstSlot.Add(time.Minute)
	clock.advance(p, 60)
	first := terminalRun(t, p, "103", stableID("scheduled:"+s.ID+":"+firstSlot.Format(time.RFC3339)))
	until(t, func() bool { return !p.busySchedule(s.ID) })
	if first.Status != "sent" || first.Try != 1 || first.Memory != "memory_committed" || !first.Usage.LongTermMemoryWritten {
		t.Fatalf("first run = %+v", first)
	}
	if stoppedPlan(p, s.ID) {
		t.Fatal("schedule stopped before next due occurrence")
	}
	clock.advance(p, 60)
	second := terminalRun(t, p, "103", stableID("scheduled:"+s.ID+":"+secondSlot.Format(time.RFC3339)))
	until(t, func() bool { return stoppedPlan(p, s.ID) })
	if second.Status != "sent" || second.Try != 1 || second.Memory != "memory_committed" || !second.Usage.LongTermMemoryWritten {
		t.Fatalf("second run = %+v", second)
	}
	if models.Load() != 4 || sends.Load() != 2 {
		t.Fatalf("models=%d sends=%d", models.Load(), sends.Load())
	}
	sent := h.messages()
	if len(sent) != 2 || sent[0][0].Text != "第一次" || sent[1][0].Text != "第二次" {
		t.Fatalf("sent = %+v", sent)
	}
	if doc = readLongTermTest(t, p, "103"); doc.Content != "# 阶段\n阶段三\n" {
		t.Fatalf("document after next due = %q", doc.Content)
	}
}

func TestLongTermMemoryPendingAdminEditExpiresRead(t *testing.T) {
	const edited = "# 活动\n## 读书会\n每周六晚八点，线上举行。\n## 周末徒步\n每月第二个周日集合。\n"
	const adminEdited = "# 活动\n## 读书会\n每周六晚八点，线上举行。\n## 周末徒步\n每月第三个周日集合。\n"
	const editArgs = `{"action":"edit","old_text":"每周五晚八点","new_text":"每周六晚八点"}`
	const readArgs = `{"action":"read"}`
	var clock *scheduleClock
	var sends, models atomic.Int32
	var readRevision atomic.Value
	h := &fakeHost{dir: t.TempDir(), send: func(target sdk.Target) (sdk.SendResult, error) {
		n := sends.Add(1)
		if n == 1 {
			return sdk.SendResult{}, &sdk.Error{Kind: sdk.Unavailable}
		}
		return sdk.SendResult{Ref: sdk.MessageRef{Target: target, ID: int64(n)}, ConfirmedAt: clock.now()}, nil
	}}
	tr := func(r *http.Request) (*http.Response, error) {
		switch models.Add(1) {
		case 1:
			return deepSeekMemoryCalls(
				memoryToolCall("edit-1", editArgs),
				memoryToolCall("read-1", readArgs),
			), nil
		case 2:
			results := longTermScheduleResults(t, r)
			if res := results["edit-1"]; res["status"] != "ok" {
				t.Errorf("edit result = %v", res)
			}
			res := results["read-1"]
			content, _ := res["content"].(string)
			rev, _ := res["revision"].(string)
			if content != edited || rev == "" {
				t.Errorf("read result = %v", res)
			}
			readRevision.Store(rev)
			return modelText("[SAY]\n已改为周六晚八点。"), nil
		default:
			t.Errorf("unexpected model request %d", models.Load())
			return nil, fmt.Errorf("unexpected model request")
		}
	}
	p, clock, s := newScheduleTest(t, h, tr, scheduleForm{Remaining: 1})
	configureTest(t, p, func(f *configForm) { f.Groups[0].Tools = "long_term_memory" })
	ctx := context.Background()
	initial := readLongTermTest(t, p, "103")
	saved, err := p.SaveDocument(ctx, "long_term_memory", initial.Key, initial.Revision,
		"# 活动\n## 读书会\n每周五晚八点，线上举行。\n## 周末徒步\n每月第二个周日集合。\n")
	if err != nil {
		t.Fatal(err)
	}
	clock.advance(p, 60)
	until(t, func() bool { return pendingTry(p, s.ID, 1) })
	if models.Load() != 2 || sends.Load() != 1 {
		t.Fatalf("models=%d sends=%d", models.Load(), sends.Load())
	}
	if m := readChatMemoryTest(t, p, "103"); len(m.Entries) != 0 {
		t.Fatalf("unconfirmed turn entered memory: %+v", m)
	}
	beforeAdmin := readLongTermTest(t, p, "103")
	if beforeAdmin.Content != edited {
		t.Fatalf("model edit not saved on failed send: %q", beforeAdmin.Content)
	}
	if rev, _ := readRevision.Load().(string); rev == "" || beforeAdmin.Revision != rev {
		t.Fatalf("read revision %q != saved document revision %q", rev, beforeAdmin.Revision)
	}
	if saved.Revision == beforeAdmin.Revision {
		t.Fatal("setup save did not change revision")
	}
	afterAdmin, err := p.SaveDocument(ctx, "long_term_memory", beforeAdmin.Key, beforeAdmin.Revision, adminEdited)
	if err != nil {
		t.Fatal(err)
	}
	if afterAdmin.Content != adminEdited || afterAdmin.Revision == beforeAdmin.Revision {
		t.Fatalf("admin save = %+v", afterAdmin)
	}
	clock.advance(p, 30)
	until(t, func() bool { return stoppedPlan(p, s.ID) })
	if models.Load() != 2 || sends.Load() != 2 {
		t.Fatalf("delivery retry regenerated or resent wrong: models=%d sends=%d", models.Load(), sends.Load())
	}
	sent := h.messages()
	if len(sent) != 2 || sent[1][0].Text != "已改为周六晚八点。" {
		t.Fatalf("sent = %+v", sent)
	}
	if doc := readLongTermTest(t, p, "103"); doc.Content != adminEdited || doc.Revision != afterAdmin.Revision {
		t.Fatalf("final document = %+v", doc)
	}
	m := readChatMemoryTest(t, p, "103")
	if len(m.Entries) != 1 || m.Entries[0].Assistant != "已改为周六晚八点。" ||
		m.Entries[0].Reasoning == nil || len(m.Entries[0].Reasoning.Steps) != 1 {
		t.Fatalf("committed memory = %+v", m)
	}
	step := m.Entries[0].Reasoning.Steps[0]
	if len(step.Calls) != 2 || len(step.Results) != 2 ||
		step.Calls[0].ID != "edit-1" || step.Calls[0].Function.Name != "long_term_memory" || step.Calls[0].Function.Args != editArgs ||
		step.Calls[1].ID != "read-1" || step.Calls[1].Function.Args != readArgs {
		t.Fatalf("calls changed during expiry: %+v", step.Calls)
	}
	var editResult map[string]any
	if err := json.Unmarshal([]byte(step.Results[0]), &editResult); err != nil || editResult["status"] != "ok" {
		t.Fatalf("edit receipt = %q (%v)", step.Results[0], err)
	}
	if step.Results[1] != expiredToolResult {
		t.Fatalf("stale read survived admin edit: %q", step.Results[1])
	}
}
