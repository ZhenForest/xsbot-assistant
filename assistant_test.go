package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"github.com/ZhenForest/xsbot-core/sdk"
)

type fakeHost struct {
	sdk.Host
	dir    string
	mu     sync.Mutex
	sent   [][]sdk.OutSegment
	send   func(sdk.Target) (sdk.SendResult, error)
	media  func(sdk.Resource) (sdk.MediaHandle, error)
	render func(context.Context, sdk.RenderRequest) ([]byte, error)
}

func (h *fakeHost) RenderHTML(ctx context.Context, req sdk.RenderRequest) ([]byte, error) {
	return h.render(ctx, req)
}

func (h *fakeHost) DataDir() string  { return h.dir }
func (*fakeHost) Log(string, string) {}

func (h *fakeHost) Send(_ context.Context, target sdk.Target, parts []sdk.OutSegment) (sdk.SendResult, error) {
	h.mu.Lock()
	h.sent = append(h.sent, slices.Clone(parts))
	id := int64(len(h.sent))
	h.mu.Unlock()
	if h.send != nil {
		return h.send(target)
	}
	return sdk.SendResult{Ref: sdk.MessageRef{Target: target, ID: id}, ConfirmedAt: time.Now().UTC()}, nil
}

func (h *fakeHost) messages() [][]sdk.OutSegment {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.sent)
}

func (h *fakeHost) AcquireMedia(_ context.Context, resource sdk.Resource) (sdk.MediaHandle, error) {
	if h.media == nil {
		return nil, &sdk.Error{Kind: sdk.Expired}
	}
	return h.media(resource)
}

type fakeMedia struct {
	sdk.MediaHandle
	data     []byte
	released *atomic.Bool
}

func (m *fakeMedia) Reader() (io.ReadCloser, error) {
	return io.NopCloser(bytes.NewReader(m.data)), nil
}
func (m *fakeMedia) Release() error {
	m.released.Store(true)
	return nil
}

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func jsonResponse(body string) *http.Response {
	return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
}

func modelText(text string) *http.Response {
	return jsonResponse(fmt.Sprintf(`{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":%q}}]}`, text))
}

func pluginForTest(t *testing.T, h *fakeHost, clock func() time.Time, transport transportFunc) *assistant {
	t.Helper()
	p := newAssistant()
	if clock != nil {
		p.now = clock
	}
	if transport != nil {
		p.client.Transport = transport
	}
	if err := p.Init(context.Background(), h); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { closeTestPlugin(t, p) })
	return p
}

func closeTestPlugin(t *testing.T, p *assistant) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := p.Close(ctx); err != nil {
		t.Fatal(err)
	}
}

func configureTest(t *testing.T, p *assistant, change func(*configForm)) *config {
	t.Helper()
	ctx := context.Background()
	c, err := p.Configuration(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var form configForm
	if err := json.Unmarshal([]byte(c.Values), &form); err != nil {
		t.Fatal(err)
	}
	change(&form)
	body, err := json.Marshal(form)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.SaveConfiguration(ctx, c.Revision, string(body)); err != nil {
		t.Fatal(err)
	}
	cfg, err := p.managementConfig(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func until(t *testing.T, check func() bool) {
	t.Helper()
	limit := time.Now().Add(5 * time.Second)
	for time.Now().Before(limit) {
		if check() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("condition did not become true")
}

func terminalRun(t *testing.T, p *assistant, group string, id string) runRecord {
	t.Helper()
	var found runRecord
	until(t, func() bool {
		p.stateMu.Lock()
		defer p.stateMu.Unlock()
		l, err := p.readLedger(group)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range l.Runs {
			if r.ID == id && !r.inFlight() {
				found = r
				return true
			}
		}
		return false
	})
	return found
}

func groupMessage(id int64, text string) sdk.Message {
	return sdk.Message{
		Ref:    sdk.MessageRef{Target: sdk.Target{Scene: sdk.Group, ID: 103}, ID: id},
		Sender: sdk.Sender{ID: 17}, WasAtBot: true,
		Segments: []sdk.Segment{{Kind: sdk.Text, Text: text}},
	}
}

func deliverTest(t *testing.T, p *assistant, m sdk.Message) {
	t.Helper()
	if r := p.Deliver(m); !r.Accepted {
		t.Fatalf("delivery rejected: %#v", r)
	}
}

func TestToolExchangeAndTextReplayAfterRestart(t *testing.T) {
	h := &fakeHost{dir: t.TempDir()}
	var calls atomic.Int32
	tr := func(r *http.Request) (*http.Response, error) {
		body, _ := io.ReadAll(r.Body)
		switch r.URL.Path {
		case "/v1/tools/search":
			if string(body) != `{"count":8,"need_content":false,"query":"weather"}` {
				t.Errorf("search request = %s", body)
			}
			return jsonResponse(`{"results":[{"url":"https://weather.example/forecast","summary":"raw-tool-only-data"}]}`), nil
		case "/chat/completions":
			if !strings.Contains(string(body), `"thinking":{"type":"disabled"}`) {
				t.Errorf("missing non-thinking tool mode: %s", body)
			}
			switch calls.Add(1) {
			case 1:
				return jsonResponse(`{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","content":null,"tool_calls":[{"id":"call-01","type":"function","function":{"name":"web_search","arguments":"{\"query\":\"weather\"}"}}]}}]}`), nil
			case 2:
				if !strings.Contains(string(body), `"content":null,"tool_calls":`) ||
					!strings.Contains(string(body), `"tool_call_id":"call-01"`) || !strings.Contains(string(body), "raw-tool-only-data") {
					t.Errorf("tool exchange missing from continuation: %s", body)
				}
				return modelText("[SAY]\nfirst answer"), nil
			case 3:
				if !strings.Contains(string(body), "first answer") || !strings.Contains(string(body), "first question") ||
					!strings.Contains(string(body), "raw-tool-only-data") || !strings.Contains(string(body), "call-01") ||
					!strings.Contains(string(body), `"role":"tool"`) {
					t.Errorf("unexpected persisted context: %s", body)
				}
				return modelText("[SAY]\nfollow-up answer"), nil
			}
		}
		return nil, fmt.Errorf("unexpected endpoint %s", r.URL.Path)
	}
	p := pluginForTest(t, h, nil, tr)
	configureTest(t, p, func(f *configForm) {
		f.Models[0].ModelKey = "simulated"
		f.Models[0].Thinking = false
		f.Groups = []groupSettings{{ID: "103", Persona: "Answer in a group.", Tools: "web_search"}}
	})
	m := groupMessage(-44, "first question")
	deliverTest(t, p, m)
	group := "103"
	id := stableID("chat:group-103:-44")
	if r := terminalRun(t, p, group, id); r.Status != "sent" || r.Memory != "memory_committed" ||
		r.Usage.Model != 2 || r.Usage.Tools != 1 {
		t.Fatalf("first run = %#v", r)
	}
	closeTestPlugin(t, p)
	p = pluginForTest(t, h, nil, tr)
	deliverTest(t, p, m)
	deliverTest(t, p, groupMessage(-45, "follow-up"))
	if r := terminalRun(t, p, group, stableID("chat:group-103:-45")); r.Status != "sent" {
		t.Fatalf("second run = %#v", r)
	}
	if sent := h.messages(); len(sent) != 2 || sent[0][0].Ref.ID != -44 || sent[1][1].Text != "follow-up answer" {
		t.Fatalf("unexpected QQ sends: %#v", sent)
	}
}

func TestThinkingToolHistoryAfterRestart(t *testing.T) {
	h := &fakeHost{dir: t.TempDir()}
	const (
		firstReasoning  = "  第一次思考。\n"
		secondReasoning = "\n拿到首个结果后的思考。  "
		finalReasoning  = "汇总两个工具结果。"
		directReasoning = "本轮直接回答。"
		plainReasoning  = "未声明工具时的思考。"
	)
	var calls atomic.Int32
	var searchCalls atomic.Int32
	toolReply := func(id, reasoning, query string) *http.Response {
		return jsonResponse(fmt.Sprintf(`{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","content":null,"reasoning_content":%q,"tool_calls":[{"id":%q,"type":"function","function":{"name":"web_search","arguments":%q}}]}}]}`,
			reasoning, id, fmt.Sprintf(`{"query":%q}`, query)))
	}
	textReply := func(text, reasoning string) *http.Response {
		return jsonResponse(fmt.Sprintf(`{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":%q,"reasoning_content":%q}}]}`, text, reasoning))
	}
	transport := func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/v1/tools/search" {
			searchCalls.Add(1)
			return jsonResponse(`{"results":[{"url":"https://example.com/source","summary":"tool data"}]}`), nil
		}
		var request struct {
			Messages []deepSeekMessage `json:"messages"`
			Tools    []deepSeekTool    `json:"tools"`
			Thinking struct {
				Type string `json:"type"`
			} `json:"thinking"`
			Effort string `json:"reasoning_effort"`
		}
		if r.URL.Path != "/chat/completions" {
			return nil, fmt.Errorf("unexpected endpoint: %s", r.URL.Path)
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			return nil, err
		}
		call := int(calls.Add(1))
		if call > 8 {
			return nil, fmt.Errorf("unexpected model call %d", call)
		}
		if request.Thinking.Type != "enabled" || request.Effort != "high" ||
			(len(request.Tools) > 0) != (call != 6) {
			t.Errorf("unexpected thinking or tool settings on call %d: %#v", call, request)
		}
		wantReasons := [][]string{
			nil,
			{firstReasoning},
			{firstReasoning, secondReasoning},
			{firstReasoning, secondReasoning, finalReasoning},
			{firstReasoning, secondReasoning, finalReasoning, directReasoning},
			nil,
			{firstReasoning, secondReasoning, finalReasoning, directReasoning, plainReasoning},
			nil,
		}
		var reasons, toolResults []string
		for i, m := range request.Messages {
			if m.Role == "assistant" {
				if (m.Reasoning == nil) != (call == 6) {
					t.Errorf("missing reasoning placeholder or unexpected reasoning on call %d: %#v", call, m)
				}
				if m.Reasoning != nil && *m.Reasoning != "" {
					reasons = append(reasons, *m.Reasoning)
				}
			}
			if m.Role == "tool" {
				toolResults = append(toolResults, m.CallID)
				if i == 0 || !slices.ContainsFunc(request.Messages[i-1].Calls, func(c toolCall) bool { return m.CallID == c.ID }) ||
					!strings.Contains(fmt.Sprint(m.Content), "tool data") {
					t.Errorf("tool result without its matching assistant message: %#v", request.Messages)
				}
			}
		}
		if !slices.Equal(reasons, wantReasons[call-1]) {
			t.Errorf("reasoning on call %d = %#v, want %#v", call, reasons, wantReasons[call-1])
		}
		wantResults := [][]string{nil, {"lookup-1"}, {"lookup-1", "lookup-2"}, {"lookup-1", "lookup-2"},
			{"lookup-1", "lookup-2"}, nil, {"lookup-1", "lookup-2"}, {"lookup-1", "lookup-2"}}
		if !slices.Equal(toolResults, wantResults[call-1]) {
			t.Errorf("tool results on call %d = %#v", call, toolResults)
		}
		switch call {
		case 1:
			return toolReply("lookup-1", firstReasoning, "first"), nil
		case 2:
			return toolReply("lookup-2", secondReasoning, "second"), nil
		case 3:
			return textReply("[SAY]\nfirst final answer", finalReasoning), nil
		case 4:
			return textReply("[SAY]\ndirect answer", directReasoning), nil
		case 6:
			return textReply("[SAY]\nplain answer", plainReasoning), nil
		default:
			return modelText("[SAY]\nnext answer"), nil
		}
	}
	p := pluginForTest(t, h, nil, transport)
	configureTest(t, p, func(f *configForm) {
		f.Models[0].ModelKey, f.Models[0].Effort = "simulated", "high"
		f.Groups = []groupSettings{{ID: "103", Tools: "web_search"}}
	})
	target, _ := groupTarget("103")
	legacy := emptyMemory()
	legacy.Revision = newID()
	legacy.Entries = append(legacy.Entries, memoryEntry{
		ID: newID(), Kind: "chat", User: []memoryPart{{Type: "text", Text: "old question"}}, Assistant: "old answer",
	})
	if err := p.writeMemory(target, legacy, nil); err != nil {
		t.Fatal(err)
	}
	send := func(id int64) {
		deliverTest(t, p, groupMessage(id, "question"))
		if r := terminalRun(t, p, "103", stableID(fmt.Sprintf("chat:group-103:%d", id))); r.Status != "sent" || r.Memory != "memory_committed" {
			t.Fatalf("thinking conversation run %d = %#v", id, r)
		}
	}
	send(20)
	closeTestPlugin(t, p)
	p = pluginForTest(t, h, nil, transport)
	send(21)
	send(22)
	configureTest(t, p, func(f *configForm) { f.Groups[0].Tools = "" })
	send(23)
	configureTest(t, p, func(f *configForm) { f.Groups[0].Tools = "web_search" })
	send(24)
	configureTest(t, p, func(f *configForm) { f.Models[0].Model = "another-model" })
	send(25)
	wantReplies := []string{"first final answer", "direct answer", "next answer", "plain answer", "next answer", "next answer"}
	sent := h.messages()
	if len(sent) != len(wantReplies) || calls.Load() != 8 || searchCalls.Load() != 2 {
		t.Fatalf("unexpected turn counts: sent=%d models=%d searches=%d", len(sent), calls.Load(), searchCalls.Load())
	}
	for i, want := range wantReplies {
		if len(sent[i]) != 2 || sent[i][1].Text != want {
			t.Errorf("reply %d must use final content only: %#v", i, sent[i])
		}
	}
}

func TestScheduledMessageUsesSharedQueueToolsAndMemory(t *testing.T) {
	h := &fakeHost{dir: t.TempDir()}
	target, _ := groupTarget("103")
	slot := time.Date(2026, 11, 24, 0, 5, 0, 0, time.UTC)
	var nanos atomic.Int64
	nanos.Store(slot.Add(-time.Minute).UnixNano())
	clock := func() time.Time { return time.Unix(0, nanos.Load()).UTC() }
	// Keep send confirmations on the same clock as history expiration.
	h.send = func(target sdk.Target) (sdk.SendResult, error) {
		return sdk.SendResult{Ref: sdk.MessageRef{Target: target, ID: int64(len(h.messages()))}, ConfirmedAt: clock()}, nil
	}
	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	var models atomic.Int32
	var searches atomic.Int32
	const stamp = "2026-11-24T08:05:00+08:00"
	const prompt = "Search for today's headlines."
	const answer = "Here are the headlines."
	var taskID atomic.Value
	tr := func(r *http.Request) (*http.Response, error) {
		body, _ := io.ReadAll(r.Body)
		if r.URL.Path == "/v1/tools/search" {
			searches.Add(1)
			return jsonResponse(`{"results":[{"url":"https://example.com/headlines","summary":"tool result"}]}`), nil
		}
		if r.URL.Path != "/chat/completions" {
			return nil, fmt.Errorf("unexpected path %s", r.URL.Path)
		}
		switch models.Add(1) {
		case 1:
			if !strings.Contains(string(body), "normal message") {
				t.Errorf("first queued message = %s", body)
			}
			close(firstStarted)
			select {
			case <-releaseFirst:
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
			return modelText("[SAY]\nnormal answer"), nil
		case 2:
			for _, value := range []string{"normal answer", "scheduled_task/" + taskID.Load().(string), stamp, prompt, `"name":"web_search"`} {
				if !strings.Contains(string(body), value) {
					t.Errorf("scheduled request missing %q: %s", value, body)
				}
			}
			return jsonResponse(`{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","content":null,"tool_calls":[{"id":"scheduled-call","type":"function","function":{"name":"web_search","arguments":"{\"query\":\"headlines\"}"}}]}}]}`), nil
		case 3:
			if !strings.Contains(string(body), `"tool_call_id":"scheduled-call"`) || !strings.Contains(string(body), "tool result") {
				t.Errorf("scheduled tool exchange = %s", body)
			}
			return modelText("[SAY]\n" + answer), nil
		case 4:
			for _, value := range []string{"scheduled_task/" + taskID.Load().(string), stamp, prompt, answer, "tool result"} {
				if !strings.Contains(string(body), value) {
					t.Errorf("follow-up missing %q: %s", value, body)
				}
			}
			return modelText("[SAY]\nfollow-up answer"), nil
		default:
			return nil, fmt.Errorf("unexpected model call")
		}
	}
	p := pluginForTest(t, h, clock, tr)
	c := configureTest(t, p, func(f *configForm) {
		f.Models[0].ModelKey = "simulated"
		f.Groups = []groupSettings{{ID: "103", Tools: "web_search"}}
		f.Schedules = []scheduleForm{{Enabled: true, Time: "08:05", Group: "103", Prompt: prompt}}
	})
	scheduled := c.Schedules[0]
	taskID.Store(scheduled.ID)

	deliverTest(t, p, groupMessage(1, "normal message"))
	select {
	case <-firstStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("group message did not start")
	}
	nanos.Store(slot.Add(10 * time.Second).UnixNano())
	select {
	case p.wake <- struct{}{}:
	default:
	}
	until(t, func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		return len(p.chatQueue) == 1 && p.chatQueue[0].run.ScheduleID == scheduled.ID
	})
	close(releaseFirst)
	id := stableID("scheduled:" + scheduled.ID + ":" + slot.Format(time.RFC3339))
	if r := terminalRun(t, p, "103", id); r.Status != "sent" || r.Memory != "memory_committed" ||
		r.Origin != "scheduled" || !r.Slot.Equal(slot) || !r.Created.Equal(clock()) || r.Usage.Tools != 1 || r.Usage.Model != 2 {
		t.Fatalf("scheduled run = %#v", r)
	}
	b, err := os.ReadFile(p.memoryPath(target))
	if err != nil {
		t.Fatal(err)
	}
	var saved memoryFile
	if err := json.Unmarshal(b, &saved); err != nil || len(saved.Entries) != 3 {
		t.Fatalf("saved memory = %s, %v", b, err)
	}
	if saved.Entries[0].Kind != "incoming" || saved.Entries[0].MessageID != "1" || saved.Entries[0].Assistant != "" {
		t.Fatalf("group message not kept as incoming: %#v", saved.Entries[0])
	}
	if saved.Entries[1].Kind != "sent" || saved.Entries[1].Assistant != "normal answer" || saved.Entries[1].MessageID != "1" {
		t.Fatalf("group reply not kept as sent: %#v", saved.Entries[1])
	}
	entry := saved.Entries[2]
	if entry.Kind != "chat" || entry.ID != id || entry.Assistant != answer {
		t.Fatalf("scheduled memory entry = %#v", entry)
	}
	for _, value := range []string{"scheduled_task/" + scheduled.ID, stamp, prompt} {
		if !slices.ContainsFunc(entry.User, func(part memoryPart) bool { return strings.Contains(part.Text, value) }) {
			t.Errorf("scheduled memory missing %q: %#v", value, entry.User)
		}
	}
	if sent := h.messages(); len(sent) != 2 || len(sent[0]) != 2 || sent[0][0].Ref.ID != 1 ||
		len(sent[1]) != 1 || sent[1][0].Kind != sdk.Text || sent[1][0].Text != answer {
		t.Fatalf("group and scheduled sends = %#v", sent)
	}
	closeTestPlugin(t, p)
	p = pluginForTest(t, h, clock, tr)
	deliverTest(t, p, groupMessage(2, "follow-up"))
	if r := terminalRun(t, p, "103", stableID("chat:group-103:2")); r.Status != "sent" {
		t.Fatalf("follow-up run = %#v", r)
	}
	if models.Load() != 4 || searches.Load() != 1 {
		t.Fatalf("unexpected external requests: model=%d search=%d", models.Load(), searches.Load())
	}
}

func TestScheduleRemovalRequiresExplicitList(t *testing.T) {
	p := pluginForTest(t, &fakeHost{dir: t.TempDir()}, nil, nil)
	saved := configureTest(t, p, func(f *configForm) {
		f.Groups = []groupSettings{{ID: "103"}}
		f.Schedules = []scheduleForm{{Time: "08:05", Group: "103", Prompt: "Hello"}}
	})
	ctx := context.Background()
	c, err := p.Configuration(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(c.Values), &fields); err != nil {
		t.Fatal(err)
	}
	delete(fields, "schedules")
	body, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.SaveConfiguration(ctx, c.Revision, string(body)); err == nil {
		t.Fatal("accepted an incomplete form and discarded existing schedules")
	}
	if current, err := p.managementConfig(ctx, saved.Revision); err != nil || !slices.Equal(current.Schedules, saved.Schedules) {
		t.Fatal("rejected save changed the active configuration")
	}
	if got := configureTest(t, p, func(f *configForm) { f.Schedules = []scheduleForm{} }); len(got.Schedules) != 0 {
		t.Fatal("explicit deletion failed")
	}
}

func TestLegacyWeatherConfigLoadsWithoutActiveSchedules(t *testing.T) {
	h := &fakeHost{dir: t.TempDir()}
	legacy := defaultConfig()
	legacy.Models[0].ModelKey = "simulated"
	legacy.Groups = []groupSettings{{ID: "103", Tools: "get_weather,web_search"}}
	data, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	var old map[string]json.RawMessage
	if err := json.Unmarshal(data, &old); err != nil {
		t.Fatal(err)
	}
	delete(old, "schedules")
	old["plans"] = json.RawMessage(`[{"enabled":true,"task_type":"weather","group":"103"}]`)
	old["targets"] = json.RawMessage(`[{"group":"103"}]`)
	old["plan_seconds"] = json.RawMessage(`120`)
	data, err = json.Marshal(old)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(h.dir, "config.json")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	p := pluginForTest(t, h, nil, nil)
	current, err := p.managementConfig(context.Background(), "")
	legacy.Groups[0].viewSettings = viewSettings{15, 30, 2, 5, 10}
	if err != nil || len(current.Schedules) != 0 || current.ModelKey != legacy.Models[0].ModelKey ||
		!slices.Equal(current.Groups, legacy.Groups) {
		t.Fatalf("loaded legacy configuration = %#v, %v", current, err)
	}
	configureTest(t, p, func(*configForm) {})
	saved, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var updated map[string]json.RawMessage
	if err := json.Unmarshal(saved, &updated); err != nil {
		t.Fatal(err)
	}
	if updated["plans"] != nil || updated["targets"] != nil || updated["plan_seconds"] != nil ||
		string(updated["schedules"]) != "[]" {
		t.Fatalf("unexpected schedule settings in saved configuration")
	}
}

func TestDisablingScheduledMessageCancelsInFlightReply(t *testing.T) {
	h := &fakeHost{dir: t.TempDir()}
	slot := time.Date(2026, 11, 24, 0, 5, 0, 0, time.UTC)
	var nanos atomic.Int64
	nanos.Store(slot.Add(-time.Minute).UnixNano())
	clock := func() time.Time { return time.Unix(0, nanos.Load()).UTC() }
	started := make(chan struct{})
	p := pluginForTest(t, h, clock, func(r *http.Request) (*http.Response, error) {
		close(started)
		<-r.Context().Done()
		return modelText("late reply"), nil
	})
	c := configureTest(t, p, func(f *configForm) {
		f.Models[0].ModelKey = "simulated"
		f.Groups = []groupSettings{{ID: "103"}}
		f.Schedules = []scheduleForm{{Enabled: true, Time: "08:05", Group: "103", Prompt: "Say hello."}}
	})
	nanos.Store(slot.UnixNano())
	select {
	case p.wake <- struct{}{}:
	default:
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("scheduled request did not start")
	}
	configureTest(t, p, func(f *configForm) { f.Schedules[0].Enabled = false })
	id := stableID("scheduled:" + c.Schedules[0].ID + ":" + slot.Format(time.RFC3339))
	if r := terminalRun(t, p, "103", id); r.Status != "canceled" || r.Attempt != 0 || len(h.messages()) != 0 {
		t.Fatalf("disabled schedule = %#v", r)
	}
}

func TestMemoryEditCancelsInFlightAnswer(t *testing.T) {
	h := &fakeHost{dir: t.TempDir()}
	entered := make(chan struct{})
	p := pluginForTest(t, h, nil, func(r *http.Request) (*http.Response, error) {
		close(entered)
		<-r.Context().Done()
		return modelText("old answer"), nil
	})
	c := configureTest(t, p, func(f *configForm) {
		f.Models[0].ModelKey = "simulated"
		f.Groups = []groupSettings{{ID: "103"}}
	})
	deliverTest(t, p, groupMessage(10, "test cancellation"))
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("model request did not start")
	}
	if _, err := p.RunConfigurationAction(context.Background(), c.Revision, "clear_memory", `{"group":"103"}`); err != nil {
		t.Fatal(err)
	}
	r := terminalRun(t, p, "103", stableID("chat:group-103:10"))
	if r.Status != "canceled" || len(h.messages()) != 0 {
		t.Fatalf("old task was not canceled: %#v", r)
	}
}

func TestInterruptedSendIsNotRetried(t *testing.T) {
	h := &fakeHost{dir: t.TempDir()}
	p := pluginForTest(t, h, nil, nil)
	group := "103"
	start := time.Now().UTC()
	id := newID()
	p.stateMu.Lock()
	err := p.writeLedger(group, ledger{Version: 1, Runs: []runRecord{
		{ID: id, Origin: "scheduled", ScheduleID: newID(), Group: "103", Slot: start, Created: start, Status: "sending", Attempt: 1},
	}})
	p.stateMu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	closeTestPlugin(t, p)
	p = pluginForTest(t, h, nil, nil)
	if r := terminalRun(t, p, group, id); r.Status != "send_unknown" || r.Attempt != 1 || len(h.messages()) != 0 {
		t.Fatalf("unsafe recovery: %#v", r)
	}
}

func TestLegacyMemoryImportIsIdempotentAndKeepsGroupConfig(t *testing.T) {
	h := &fakeHost{dir: t.TempDir()}
	p := pluginForTest(t, h, nil, nil)
	ctx := context.Background()
	wantGroup := groupSettings{viewSettings: viewSettings{15, 30, 2, 5, 10}, ID: "103", Persona: "已手工填写的群人格", Tools: "web_search"}
	c := configureTest(t, p, func(f *configForm) {
		f.Models[0].ModelKey = "simulated"
		f.Groups = []groupSettings{wantGroup}
	})
	empty := emptyMemory()
	empty.Revision, empty.Summary = newID(), " \t\n\u3000"
	if err := p.writeMemory(groupMessage(1, "").Ref.Target, empty, nil); err != nil {
		t.Fatal(err)
	}
	arg := importRequest{Group: "103",
		Memory: `{"schema_version":1,"summary":"old summary","rounds":[{"user":[{"type":"text","text":"[历史图片 012345678901234567890123456789ab：若未附带原图则不可用，需重新发送或引用]"}],"assistant":"ok"}],"completed":1,"attempts":["-42"]}`,
	}
	preview, err := p.importSnapshot(ctx, c.Revision, arg, false)
	if err != nil {
		t.Fatal(err)
	}
	words := strings.Fields(preview)
	arg.Token = words[len(words)-1]
	if _, err := p.importSnapshot(ctx, c.Revision, arg, true); err != nil {
		t.Fatal(err)
	}
	saved, err := p.managementConfig(ctx, c.Revision)
	if err != nil || saved != c {
		t.Fatalf("memory import changed the configuration revision: %v", err)
	}
	if result, err := p.importSnapshot(ctx, c.Revision, arg, true); err != nil || result != "此快照已导入。" {
		t.Fatalf("repeat import = %q, %v", result, err)
	}
	if g, ok := c.group("103"); !ok || g != wantGroup || c.ModelKey != "simulated" {
		t.Fatalf("memory import changed the saved configuration: %#v", g)
	}
	m, b, err := p.readMemory(groupMessage(1, "").Ref.Target)
	if err != nil || len(m.Entries) != 1 || m.Entries[0].User[0].Text != "[历史图片不可用]" || strings.Contains(string(b), "-42") {
		t.Fatalf("unexpected imported memory: %s, %v", b, err)
	}
	if _, err := os.Stat(filepath.Join(h.dir, "import.pending.json")); !os.IsNotExist(err) {
		t.Fatalf("journal still exists: %v", err)
	}
}

func TestLegacyImportRecoversPendingJournalWithBlankSummary(t *testing.T) {
	h := &fakeHost{dir: t.TempDir()}
	p := pluginForTest(t, h, nil, nil)
	c, err := p.managementConfig(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	closeTestPlugin(t, p)
	target := groupMessage(1, "").Ref.Target
	before := emptyMemory()
	before.Revision, before.Generation, before.Summary = newID(), 7, " \t\n\u3000"
	if err := p.writeMemory(target, before, nil); err != nil {
		t.Fatal(err)
	}
	g := &groupSettings{ID: "103", Persona: "旧群人格"}
	imported, err := parseImport(importRequest{Group: "103",
		Memory: `{"schema_version":1,"summary":"旧摘要","rounds":[]}`})
	if err != nil {
		t.Fatal(err)
	}
	imported.Revision, imported.Generation = newID(), before.Generation+1
	j := importJournal{Version: 1, Group: "103", BeforeConfig: c.Revision, AfterConfig: newID(),
		BeforeMemory: before.Revision, NewGroup: g, Memory: imported}
	b, err := encode(j, memoryLimit+configLimit)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeFile(p.importPath(), b); err != nil {
		t.Fatal(err)
	}

	p = pluginForTest(t, h, nil, nil)
	c, err = p.managementConfig(context.Background(), j.AfterConfig)
	if err != nil {
		t.Fatal(err)
	}
	g.viewSettings = viewSettings{15, 30, 2, 5, 10}
	if got, ok := c.group("103"); !ok || got != *g {
		t.Fatalf("recovered group = %#v", got)
	}
	m, _, err := p.readMemory(target)
	if err != nil || m.Summary != imported.Summary || m.Revision != imported.Revision || m.Generation != imported.Generation {
		t.Fatalf("recovered memory = %#v, %v", m, err)
	}
	if _, err := os.Stat(p.importPath()); !os.IsNotExist(err) {
		t.Fatalf("journal still exists: %v", err)
	}
}

func TestLegacyMemoryImportActionsAcceptOnlyMemory(t *testing.T) {
	p := pluginForTest(t, &fakeHost{dir: t.TempDir()}, nil, nil)
	ctx := context.Background()
	cfg, err := p.Configuration(ctx)
	if err != nil {
		t.Fatal(err)
	}
	const oldMemory = `{"schema_version":1,"summary":"旧摘要","rounds":[]}`
	removed := fmt.Sprintf(`{"group":"103","memory_json":%q,"config_json":"{}"}`, oldMemory)
	for _, action := range []string{"preview_import", "commit_import"} {
		if _, err := p.RunConfigurationAction(ctx, cfg.Revision, action, removed); err == nil {
			t.Fatalf("%s accepted removed config_json", action)
		}
	}
	checked := 0
	for _, action := range cfg.Actions {
		var want []string
		switch action.ID {
		case "preview_import":
			want = []string{"group", "memory_json"}
		case "commit_import":
			want = []string{"group", "memory_json", "preview_token"}
		default:
			continue
		}
		var fields []string
		for _, field := range action.Fields {
			fields = append(fields, field.Key)
		}
		if !slices.Equal(fields, want) {
			t.Fatalf("%s fields = %v; want %v", action.ID, fields, want)
		}
		checked++
	}
	if checked != 2 {
		t.Fatalf("found %d memory import actions; want 2", checked)
	}
	preview, err := p.RunConfigurationAction(ctx, cfg.Revision, "preview_import",
		fmt.Sprintf(`{"group":"103","memory_json":%q}`, oldMemory))
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Fields(preview)
	if _, err := p.RunConfigurationAction(ctx, cfg.Revision, "commit_import",
		fmt.Sprintf(`{"group":"103","memory_json":%q,"preview_token":%q}`, oldMemory, parts[len(parts)-1])); err != nil {
		t.Fatal(err)
	}
}

func TestCivilScheduleAcrossDaylightSaving(t *testing.T) {
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	gap, _ := clockTime("02:30")
	spring := time.Date(2026, 3, 8, 0, 0, 0, 0, time.UTC)
	if slot := sessionSlot(spring, gap, loc); !slot.IsZero() {
		t.Fatalf("spring gap produced %s", slot)
	}
	repeated, _ := clockTime("01:30")
	fall := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	if slot := sessionSlot(fall, repeated, loc); slot != fall.Add(5*time.Hour+30*time.Minute) {
		t.Fatalf("repeated minute should use first UTC instance, got %s", slot)
	}
}

func TestQuotedImageUploadsAndKeepsInputOrder(t *testing.T) {
	var imageBytes bytes.Buffer
	if err := png.Encode(&imageBytes, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	var released atomic.Bool
	h := &fakeHost{dir: t.TempDir(), media: func(resource sdk.Resource) (sdk.MediaHandle, error) {
		if resource.Token != "quote-image" {
			return nil, fmt.Errorf("unexpected token")
		}
		return &fakeMedia{data: imageBytes.Bytes(), released: &released}, nil
	}}
	p := pluginForTest(t, h, nil, func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/files" {
			_, params, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
			reader := multipart.NewReader(r.Body, params["boundary"])
			var values []string
			for part, err := reader.NextPart(); err == nil; part, err = reader.NextPart() {
				b, err := io.ReadAll(part)
				if err != nil {
					return nil, err
				}
				if part.FormName() == "file" {
					if !bytes.Equal(b, imageBytes.Bytes()) || part.FileName() != "image.png" {
						t.Error("file content or format differs")
					}
					break
				}
				values = append(values, part.FormName()+"="+string(b))
			}
			if !released.Load() || !slices.Equal(values, []string{
				"purpose=user_data", "expires_after[anchor]=created_at", "expires_after[seconds]=3600",
			}) {
				t.Errorf("media handle or multipart contract not satisfied: %v", values)
			}
			now := time.Now().Unix()
			return jsonResponse(fmt.Sprintf(`{"id":"file-api-quoted","object":"file","bytes":%d,"created_at":%d,"expires_at":%d}`,
				imageBytes.Len(), now, now+3600)), nil
		}
		b, _ := io.ReadAll(r.Body)
		pre, photo, post := bytes.Index(b, []byte("before photo")), bytes.Index(b, []byte("file-api-quoted")), bytes.Index(b, []byte("after photo"))
		if pre < 0 || pre >= photo || photo >= post || bytes.Contains(b, []byte(`"tools"`)) {
			t.Errorf("ordered image input missing: %s", b)
		}
		return modelText("[SAY]\nsaw image"), nil
	})
	configureTest(t, p, func(f *configForm) {
		f.Models[0].ModelKey = "simulated"
		f.Groups = []groupSettings{{ID: "103"}}
	})
	m := groupMessage(9, "before photo")
	m.Segments = append(m.Segments, sdk.Segment{Kind: sdk.Reply, QuoteStatus: sdk.QuoteReady,
		Quoted: &sdk.Message{Sender: sdk.Sender{ID: 99}, Segments: []sdk.Segment{
			{Kind: sdk.Image, Resource: &sdk.Resource{Token: "quote-image"}},
		}}}, sdk.Segment{Kind: sdk.Text, Text: "after photo"})
	deliverTest(t, p, m)
	if r := terminalRun(t, p, "103", stableID("chat:group-103:9")); r.Memory != "memory_committed" {
		t.Fatalf("image turn did not commit: %#v", r)
	}
	_, b, err := p.readMemory(m.Ref.Target)
	if err != nil || !bytes.Contains(b, []byte("image_mark")) || bytes.Contains(b, []byte("file-api-quoted")) ||
		bytes.Contains(b, []byte("quote-image")) {
		t.Fatalf("image reference escaped into persisted memory: %s, %v", b, err)
	}
}

func TestSendTimeoutKeepsOnlyIncoming(t *testing.T) {
	h := &fakeHost{dir: t.TempDir(), send: func(sdk.Target) (sdk.SendResult, error) {
		return sdk.SendResult{}, &sdk.Error{Kind: sdk.Timeout}
	}}
	p := pluginForTest(t, h, nil, func(*http.Request) (*http.Response, error) { return modelText("[SAY]\npossible delivery"), nil })
	configureTest(t, p, func(f *configForm) {
		f.Models[0].ModelKey = "simulated"
		f.Groups = []groupSettings{{ID: "103"}}
	})
	msg := groupMessage(11, "Send timeout")
	deliverTest(t, p, msg)
	r := terminalRun(t, p, "103", stableID("chat:group-103:11"))
	m, _, err := p.readMemory(msg.Ref.Target)
	if r.Status != "send_unknown" || r.Attempt != 1 || err != nil || len(m.Entries) != 1 ||
		m.Entries[0].Kind != "incoming" || m.Entries[0].MessageID != "11" || m.Entries[0].Assistant != "" {
		t.Fatalf("uncertain delivery was handled as confirmed: %#v, %#v, %v", r, m, err)
	}
}

func TestExpiredImageRepliesWithDiagnosticOnly(t *testing.T) {
	h := &fakeHost{dir: t.TempDir()}
	p := pluginForTest(t, h, nil, func(*http.Request) (*http.Response, error) {
		t.Error("an expired image should fail before calling the provider")
		return nil, fmt.Errorf("unexpected request")
	})
	configureTest(t, p, func(f *configForm) {
		f.Models[0].ModelKey = "simulated"
		f.Groups = []groupSettings{{ID: "103"}}
	})
	msg := groupMessage(12, "")
	msg.Segments = []sdk.Segment{{Kind: sdk.Image, Resource: &sdk.Resource{Token: "expired"}}}
	deliverTest(t, p, msg)
	r := terminalRun(t, p, "103", stableID("chat:group-103:12"))
	sent := h.messages()
	if r.Status != "sent" || r.ChatFailure != "media:resource_expired" || r.Memory != "memory_not_requested" ||
		len(sent) != 1 || !strings.Contains(sent[0][1].Text, "图片") {
		t.Fatalf("unexpected media diagnostic: %#v, %#v", r, sent)
	}
}
