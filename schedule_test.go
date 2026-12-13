package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"github.com/ZhenForest/xsbot-core/sdk"
)

func TestCalendarRules(t *testing.T) {
	p := newAssistant()
	base := time.Date(2026, 12, 31, 8, 0, 0, 0, time.UTC)
	for _, test := range []struct {
		form scheduleForm
		want string
	}{
		{scheduleForm{Kind: "daily", Time: "08:30,18:45"}, "2026-12-31 08:30"},
		{scheduleForm{Kind: "daily", Every: 3}, "2027-01-03 08:00"},
		{scheduleForm{Kind: "weekly", Weekdays: "1,3", Every: 2}, "2027-01-11 08:00"},
		{scheduleForm{Kind: "monthly", MonthDays: "last", Every: 2}, "2027-02-28 08:00"},
		{scheduleForm{Kind: "monthly", MonthDays: "31", Start: "2027-02-01"}, "2027-03-31 08:00"},
		{scheduleForm{Kind: "yearly", Annual: "02-29"}, "2028-02-29 08:00"},
		{scheduleForm{Kind: "once", Dates: "2027-01-01"}, "2027-01-01 08:00"},
		{scheduleForm{Kind: "dates", Dates: "2029-12-31,2028-01-01"}, "2028-01-01 08:00"},
		{scheduleForm{Kind: "interval", Every: 45}, "2026-12-31 08:45"},
		{scheduleForm{Kind: "cron", Expression: "30 8 * * 1-5"}, "2026-12-31 08:30"},
		{scheduleForm{Kind: "cron", Expression: "0 8 * * 1-5", Start: "2027-01-02"}, "2027-01-04 08:00"},
	} {
		f := test.form
		f.Zone = "UTC"
		f.Remaining = -1
		f.Enabled = true
		if f.Time == "" {
			f.Time = "08:00"
		}
		s, err := p.prepareSchedule(f, schedule{}, base)
		if err != nil {
			t.Fatal(test.want, err)
		}
		cal, _ := s.calendar()
		next := cal.Next(base)
		if got := next.Format("2006-01-02 15:04"); got != test.want {
			t.Errorf("%s: %s, want %s", f.Kind, got, test.want)
		}
		if f.Kind == "interval" && cal.Next(next).Sub(next) != 45*time.Minute {
			t.Fatal("interval reset")
		}
		if f.Kind == "once" && !cal.Next(next).IsZero() {
			t.Fatal("once repeated")
		}
	}
	for _, f := range []scheduleForm{{Kind: "weekly", Weekdays: "8"}, {Kind: "dates", Dates: "2027-02-29"}, {Kind: "cron", Expression: "@every 1m"}, {Kind: "cron", Expression: "* * * * * *"}, {Kind: "daily", End: "2026-12-31"}, {Kind: "interval", Every: -1}} {
		f.Time = "08:00"
		f.Zone = "UTC"
		f.Remaining = -1
		f.Enabled = true
		if _, err := p.prepareSchedule(f, schedule{}, base); err == nil {
			t.Errorf("accepted %+v", f)
		}
	}
}

type scheduleClock struct{ seconds atomic.Int64 }

func (c *scheduleClock) now() time.Time { return time.Unix(c.seconds.Load(), 0).UTC() }
func (c *scheduleClock) advance(p *assistant, seconds int64) {
	c.seconds.Add(seconds)
	select {
	case p.wake <- struct{}{}:
	default:
	}
}
func newScheduleTest(t *testing.T, h *fakeHost, tr transportFunc, row scheduleForm) (*assistant, *scheduleClock, schedule) {
	t.Helper()
	clock := new(scheduleClock)
	clock.seconds.Store(time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC).Unix())
	p := pluginForTest(t, h, clock.now, tr)
	row.Group, row.Prompt, row.Enabled = "103", "scheduled request", true
	if row.Kind == "" {
		row.Kind = "interval"
		row.Every = 1
	}
	c := configureTest(t, p, func(f *configForm) {
		f.ModelKey = "simulated"
		f.Groups = []groupSettings{{ID: "103", Tools: scheduleToolName}, {ID: "104"}}
		f.Schedules = []scheduleForm{row}
	})
	return p, clock, c.Schedules[0]
}
func pendingTry(p *assistant, id string, attempt int) bool {
	p.stateMu.Lock()
	defer p.stateMu.Unlock()
	r := p.progress[id].Pending
	return r != nil && r.Try == attempt && !p.busySchedule(id)
}
func stoppedPlan(p *assistant, id string) bool {
	c, _ := p.managementConfig(context.Background(), "")
	s, ok := c.schedule(id)
	return ok && !s.Enabled
}

func TestScheduleRetryAndFinalNotice(t *testing.T) {
	h := &fakeHost{dir: t.TempDir()}
	var calls atomic.Int32
	tr := func(*http.Request) (*http.Response, error) { calls.Add(1); return nil, fmt.Errorf("offline") }
	p, clock, s := newScheduleTest(t, h, tr, scheduleForm{Remaining: 1})
	clock.advance(p, 60)
	until(t, func() bool { return pendingTry(p, s.ID, 1) })
	closeTestPlugin(t, p)
	p = pluginForTest(t, h, clock.now, tr)
	for attempt := 1; attempt <= 3; attempt++ {
		clock.advance(p, 29)
		p.tick(map[string]time.Time{})
		if int(calls.Load()) != attempt || len(h.messages()) != 0 {
			t.Fatal("early retry or diagnostic")
		}
		clock.advance(p, 1)
		if attempt < 3 {
			until(t, func() bool { return pendingTry(p, s.ID, attempt+1) })
		}
	}
	until(t, func() bool { return stoppedPlan(p, s.ID) })
	if calls.Load() != 4 || len(h.messages()) != 1 || !strings.Contains(h.messages()[0][0].Text, "3 次") || !strings.Contains(h.messages()[0][0].Text, "模型未能生成") {
		t.Fatal("incorrect attempts or notice", calls.Load(), h.messages())
	}
	p.stateMu.Lock()
	defer p.stateMu.Unlock()
	l, err := p.readLedger("103")
	if err != nil || len(l.Runs) != 1 || l.Runs[0].NoticeResult != "sent" || l.Runs[0].Try != 4 || l.Plans[s.ID].Count != 1 {
		t.Fatalf("bad ledger %+v %v", l, err)
	}
}

func TestScheduleSendRetryOrUnknown(t *testing.T) {
	for _, kind := range []sdk.ErrorKind{sdk.Unavailable, sdk.Timeout} {
		t.Run(string(kind), func(t *testing.T) {
			h := &fakeHost{dir: t.TempDir()}
			var sends, models atomic.Int32
			h.send = func(target sdk.Target) (sdk.SendResult, error) {
				if sends.Add(1) == 1 {
					return sdk.SendResult{}, &sdk.Error{Kind: kind}
				}
				return sdk.SendResult{Ref: sdk.MessageRef{Target: target, ID: 2}, ConfirmedAt: time.Now()}, nil
			}
			p, clock, s := newScheduleTest(t, h, func(*http.Request) (*http.Response, error) { models.Add(1); return modelText("cached answer"), nil }, scheduleForm{Remaining: 1, AutoDelete: true})
			clock.advance(p, 60)
			want := int32(1)
			if kind == sdk.Unavailable {
				until(t, func() bool { return pendingTry(p, s.ID, 1) })
				clock.advance(p, 30)
				want = 2
			}
			until(t, func() bool { c, _ := p.managementConfig(context.Background(), ""); return len(c.Schedules) == 0 })
			if sends.Load() != want || models.Load() != 1 {
				t.Fatalf("models %d sends %d", models.Load(), sends.Load())
			}
		})
	}
}

func TestScheduleToolOperationsAndIsolation(t *testing.T) {
	p, clock, s := newScheduleTest(t, &fakeHost{dir: t.TempDir()}, nil, scheduleForm{Remaining: 5})
	call := func(group, input string) string {
		c, _ := p.managementConfig(context.Background(), "")
		job := &task{run: runRecord{Origin: "chat", Group: group}, config: c, messageAt: clock.now()}
		out, err := p.invokeTool(context.Background(), job, newID(), scheduleToolName, input)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	ok := func(input string) string {
		result := call("103", input)
		if !strings.Contains(result, "\"success\":true") {
			t.Fatalf("%s: %s", input, result)
		}
		return result
	}
	stale, _ := p.Configuration(context.Background())
	ok(`{"action":"create","name":"once","prompt":"wake","schedule":{"type":"once","after_minutes":12}}`)
	if err := p.SaveConfiguration(context.Background(), stale.Revision, stale.Values); err == nil {
		t.Fatal("stale web overwrite")
	}
	if !strings.Contains(ok(`{"action":"list"}`), "once") {
		t.Fatal("missing task")
	}
	for _, op := range []string{"get", "disable", "enable"} {
		ok(fmt.Sprintf(`{"action":%q,"id":%q}`, op, s.ID))
	}
	ok(fmt.Sprintf(`{"action":"update","id":%q,"remaining_runs":8,"schedule":{"type":"weekly","weekdays":[1,3,5],"times":["08:30","20:00"]}}`, s.ID))
	if !strings.Contains(call("104", `{"action":"list"}`), "not_authorized") {
		t.Fatal("unauthorized list")
	}
	configureTest(t, p, func(f *configForm) { f.Groups[1].Tools = scheduleToolName })
	if !strings.Contains(call("104", fmt.Sprintf(`{"action":"delete","id":%q}`, s.ID)), "task_not_found") {
		t.Fatal("foreign task accessible")
	}
	if !strings.Contains(call("103", `{"action":"list","group":"104"}`), "invalid_arguments") {
		t.Fatal("group injection")
	}
	ok(fmt.Sprintf(`{"action":"delete","id":%q}`, s.ID))
}

func TestScheduledToolCanDisableItself(t *testing.T) {
	h := &fakeHost{dir: t.TempDir()}
	var id atomic.Value
	var models atomic.Int32
	p, clock, s := newScheduleTest(t, h, func(r *http.Request) (*http.Response, error) {
		b, _ := io.ReadAll(r.Body)
		if models.Add(1) == 1 {
			if !strings.Contains(string(b), scheduleToolName) {
				t.Error("missing management tool")
			}
			args := fmt.Sprintf(`{"action":"disable","id":%q}`, id.Load())
			return jsonResponse(fmt.Sprintf(`{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","content":null,"tool_calls":[{"id":"stop","type":"function","function":{"name":"manage_schedule","arguments":%q}}]}}]}`, args)), nil
		}
		return modelText("done"), nil
	}, scheduleForm{Remaining: -1})
	id.Store(s.ID)
	clock.advance(p, 60)
	until(t, func() bool { return len(h.messages()) == 1 && !p.busySchedule(s.ID) })
	if !stoppedPlan(p, s.ID) || h.messages()[0][0].Text != "done" {
		t.Fatal("self-disable canceled final reply")
	}
}

func TestSchedulePreviewAndCatchUp(t *testing.T) {
	h := &fakeHost{dir: t.TempDir()}
	p, clock, s := newScheduleTest(t, h, nil, scheduleForm{Remaining: 4, CatchUp: 60})
	c, _ := p.Configuration(context.Background())
	b, _ := json.Marshal(s.scheduleForm)
	result, err := p.RunConfigurationAction(context.Background(), c.Revision, "preview_schedule", string(b))
	if err != nil || len(strings.Split(result, "\n")) != 4 {
		t.Fatal(result, err)
	}
	closeTestPlugin(t, p)
	clock.seconds.Add(625)
	p = pluginForTest(t, h, clock.now, func(*http.Request) (*http.Response, error) { return modelText("caught up"), nil })
	until(t, func() bool { return len(h.messages()) == 1 && !p.busySchedule(s.ID) })
	p.stateMu.Lock()
	stat := p.progress[s.ID]
	p.stateMu.Unlock()
	if stat.Count != 1 || !stat.Slot.Equal(clock.now().Add(-25*time.Second)) {
		t.Fatal(stat)
	}
	c, err = p.Configuration(context.Background())
	if err != nil || !strings.Contains(c.Values, "\"remaining_runs\":3") {
		t.Fatal("wrong balance", err)
	}
}

func TestScheduleOverlapAndStaleFormBalance(t *testing.T) {
	h := &fakeHost{dir: t.TempDir()}
	started, release := make(chan struct{}), make(chan struct{})
	var n atomic.Int32
	p, clock, s := newScheduleTest(t, h, func(r *http.Request) (*http.Response, error) {
		if n.Add(1) == 1 {
			close(started)
			select {
			case <-release:
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
		}
		return modelText("ok"), nil
	}, scheduleForm{Remaining: 2})
	ctx := context.Background()
	view, _ := p.Configuration(ctx)
	clock.advance(p, 60)
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("first attempt never started")
	}
	clock.advance(p, 65)
	p.tick(map[string]time.Time{})
	close(release)
	until(t, func() bool { return !p.busySchedule(s.ID) })
	if err := p.SaveConfiguration(ctx, view.Revision, view.Values); err != nil {
		t.Fatal(err)
	}
	p.tick(map[string]time.Time{})
	p.stateMu.Lock()
	left := p.scheduleView(p.config.Schedules[0], clock.now()).Remaining
	p.stateMu.Unlock()
	if n.Load() != 1 || left != 1 {
		t.Fatalf("overlap or stale reset: %d / %d", n.Load(), left)
	}
	clock.advance(p, 55)
	until(t, func() bool { return stoppedPlan(p, s.ID) })
	if len(h.messages()) != 2 {
		t.Fatal("did not complete exactly twice")
	}
}

func TestScheduleRetryAfterToolMutation(t *testing.T) {
	h := &fakeHost{dir: t.TempDir()}
	var models atomic.Int32
	p, clock, s := newScheduleTest(t, h, func(r *http.Request) (*http.Response, error) {
		step := models.Add(1)
		if step == 1 || step == 3 {
			args := `{"action":"create","prompt":"child","schedule":{"type":"daily","times":["12:00"]}}`
			return jsonResponse(fmt.Sprintf(`{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","content":null,"tool_calls":[{"id":"add-%d","type":"function","function":{"name":"manage_schedule","arguments":%q}}]}}]}`, step, args)), nil
		}
		if step == 2 {
			return nil, fmt.Errorf("temporary error")
		}
		return modelText("child added"), nil
	}, scheduleForm{Remaining: 1})
	clock.advance(p, 60)
	until(t, func() bool { return pendingTry(p, s.ID, 1) })
	clock.advance(p, 30)
	until(t, func() bool { return stoppedPlan(p, s.ID) })
	c, _ := p.managementConfig(context.Background(), "")
	if len(c.Schedules) != 2 || c.Schedules[1].Prompt != "child" || len(h.messages()) != 1 {
		t.Fatalf("write replay %+v", c.Schedules)
	}
}

func TestScheduleRevokeWhileWaiting(t *testing.T) {
	h := &fakeHost{dir: t.TempDir(), send: func(sdk.Target) (sdk.SendResult, error) { return sdk.SendResult{}, &sdk.Error{Kind: sdk.Unavailable} }}
	p, clock, s := newScheduleTest(t, h, func(*http.Request) (*http.Response, error) { return modelText("cached"), nil }, scheduleForm{Remaining: 1})
	clock.advance(p, 60)
	until(t, func() bool { return pendingTry(p, s.ID, 1) })
	configureTest(t, p, func(f *configForm) { f.Groups[0].Tools = "" })
	clock.advance(p, 30)
	until(t, func() bool { return stoppedPlan(p, s.ID) })
	if len(h.messages()) != 1 {
		t.Fatal("sent cached answer after revocation")
	}
}

func TestCalendarLegacyAndDST(t *testing.T) {
	cfg := defaultConfig()
	cfg.Groups = []groupSettings{{ID: "103"}}
	cfg.Schedules = []schedule{{scheduleForm: scheduleForm{ID: newID(), Group: "103", Time: "02:30", Zone: "America/New_York", Prompt: "hello", Enabled: true}, Since: time.Now().UTC(), Revision: newID()}}
	data, _ := json.Marshal(cfg)
	old, err := decodeStoredConfig(data)
	if err != nil || old.Schedules[0].Remaining != -1 || old.Schedules[0].Kind != "daily" || old.Schedules[0].ID != cfg.Schedules[0].ID {
		t.Fatal(err)
	}
	for _, kind := range []string{"daily", "cron"} {
		s := old.Schedules[0]
		s.Kind = kind
		s.Expression = "30 2 * * *"
		cal, err := s.calendar()
		if err != nil {
			t.Fatal(err)
		}
		got := cal.Next(time.Date(2027, 3, 14, 5, 0, 0, 0, time.UTC))
		if !got.Equal(time.Date(2027, 3, 15, 6, 30, 0, 0, time.UTC)) {
			t.Errorf("gap %s %s", kind, got)
		}
		s.Time = "01:30"
		s.Expression = "30 1 * * *"
		cal, _ = s.calendar()
		first := cal.Next(time.Date(2027, 11, 7, 4, 0, 0, 0, time.UTC))
		if first.Hour() != 5 || cal.Next(first).Day() != 8 {
			t.Fatal("repeated minute", first, cal.Next(first))
		}
	}
}
