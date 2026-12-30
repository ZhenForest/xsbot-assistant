package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"github.com/ZhenForest/xsbot-core/sdk"
)

func TestToolMemoryConfiguration(t *testing.T) {
	h := &fakeHost{dir: t.TempDir()}
	p := pluginForTest(t, h, nil, nil)
	ctx := context.Background()
	c, err := p.managementConfig(ctx, "")
	want := toolMemorySettings{Search: true, Fetch: true, LongTermMemory: true, Minutes: 60, Rounds: 10}
	if err != nil || c.ToolMemory != want || c.InputBudget != 393216 || c.MaxRounds != 1000 ||
		c.KeepRounds != 100 || c.SummaryTokens != 32768 || c.MaxTokens != 8192 || c.ChatSeconds != 180 {
		t.Fatalf("new config: %+v, %v", c, err)
	}
	view, err := p.Configuration(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	for _, field := range view.Fields {
		if field.Kind == "panel" && field.Key == "tool_memory" && field.Label == "工具记忆" {
			for _, child := range field.Fields {
				keys = append(keys, child.Key+":"+child.Kind)
			}
		}
	}
	if strings.Join(keys, ",") != "web_search:checkbox,web_fetch:checkbox,get_weather:checkbox,long_term_memory:checkbox,minutes:number,rounds:number" {
		t.Fatalf("panel fields: %v", keys)
	}
	for _, limits := range [][2]int{{-1, 10}, {1441, 10}, {60, -1}, {60, 101}, {1440, 100}} {
		test := *c
		test.ToolMemory.Minutes, test.ToolMemory.Rounds = limits[0], limits[1]
		if (p.validateConfig(&test) == nil) != (limits == [2]int{1440, 100}) {
			t.Errorf("limits %v", limits)
		}
	}
	saved := configureTest(t, p, func(f *configForm) {
		f.ToolMemory = toolMemorySettings{}
		f.Groups = []groupSettings{{ID: "103", Tools: "web_search"}}
		f.MaxRounds, f.KeepRounds, f.SummaryTokens = 52, 7, 1536
	})
	b, _ := json.Marshal(saved)
	older := bytes.Replace(b, []byte(`"long_term_memory":false,`), nil, 1)
	upgraded, err := decodeStoredConfig(older)
	if err != nil || upgraded.ToolMemory != (toolMemorySettings{LongTermMemory: true}) || upgraded.Groups[0].Tools != "web_search" {
		t.Fatal("old disk settings", upgraded.ToolMemory, err)
	}
	closeTestPlugin(t, p)
	p = pluginForTest(t, h, nil, nil)
	view, err = p.Configuration(ctx)
	if err != nil || view.Revision != saved.Revision {
		t.Fatalf("restart: %v", err)
	}
	var legacy map[string]json.RawMessage
	if err := json.Unmarshal([]byte(view.Values), &legacy); err != nil {
		t.Fatal(err)
	}
	var policy toolMemorySettings
	if err := json.Unmarshal(legacy["tool_memory"], &policy); err != nil || policy != (toolMemorySettings{}) {
		t.Fatalf("empty selection: %+v %v", policy, err)
	}
	delete(legacy, "tool_memory")
	data, _ := json.Marshal(legacy)
	if err := p.SaveConfiguration(ctx, view.Revision, string(data)); err != nil {
		t.Fatal(err)
	}
	c, err = p.managementConfig(ctx, "")
	if err != nil || c.ToolMemory != policy || c.Groups[0].Tools != "web_search" || c.MaxRounds != 52 || c.KeepRounds != 7 || c.SummaryTokens != 1536 {
		t.Fatalf("old form changed settings: %+v %v", c, err)
	}
}

func historyStep(names ...string) reasoningStep {
	reason := "retained reasoning"
	step := reasoningStep{Reasoning: &reason}
	for i, name := range names {
		call := toolCall{ID: fmt.Sprintf("%s-%d", name, i), Type: "function"}
		call.Function.Name, call.Function.Args = name, `{"query":"test"}`
		step.Calls = append(step.Calls, call)
		step.Results = append(step.Results, "result-"+name)
	}
	return step
}

func historyEntry(at time.Time, steps ...reasoningStep) memoryEntry {
	e := memoryEntry{ID: newID(), Kind: "chat", User: []memoryPart{{Type: "text", Text: "question"}}, Assistant: "answer", Confirmed: at, LegacySources: "https://example.org/old"}
	if len(steps) > 0 {
		final := "final reasoning"
		e.Reasoning = &rememberedReasoning{Provider: defaultConfig().historyProvider(), Steps: steps, Final: &final}
	}
	return e
}

func TestLegacyWeatherHistoryKeepsOriginalAnswer(t *testing.T) {
	p := newAssistant()
	c := defaultConfig()
	g := groupSettings{Tools: weatherToolName}
	current := []memoryPart{{Type: "text", Text: "再查一次天气"}}
	for _, mode := range []string{"same", "previous-profile", "no-trace", "responses"} {
		t.Run(mode, func(t *testing.T) {
			cfg := c
			e := historyEntry(p.now(), historyStep(weatherToolName))
			e.Assistant = "多云，原文 https://example.org/report"
			switch mode {
			case "previous-profile":
				e.Reasoning.Provider = stableID("old-profile")
			case "no-trace":
				e.Reasoning = nil
			case "responses":
				cfg.modelProfile = relayProfile()
			}
			m := memoryFile{Entries: []memoryEntry{e}}
			job := &task{config: &cfg}
			conv := chatConversation(job, g, m, current)
			if mode == "responses" {
				in := p.responsesInput(job, conv)
				answer := in.items[len(in.items)-2].(map[string]string)
				if answer["role"] != "assistant" || answer["content"] != e.Assistant || len(answer) != 2 {
					t.Fatal(answer)
				}
				return
			}
			msgs := p.deepSeekMessages(job, conv)
			answer := msgs[len(msgs)-2]
			if answer.Role != "assistant" || answer.Content != e.Assistant || (answer.Reasoning != nil) != (mode == "same") {
				t.Fatalf("unexpected history answer: %+v", answer)
			}
		})
	}
}

func TestToolMemoryTimeAndScope(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	policy := defaultToolMemory()
	for _, tc := range []struct {
		at     time.Time
		expire bool
	}{{now, false}, {now.Add(-time.Hour), false}, {now.Add(-time.Hour - time.Nanosecond), true}, {time.Time{}, true}, {now.Add(time.Nanosecond), true}} {
		e := historyEntry(tc.at, historyStep(webSearchToolName, weatherToolName), historyStep(webFetchToolName))
		// A native exchange may also include local function results.
		e.Web = &webHistory{rememberedReasoning: *e.Reasoning, Content: "original", ServerCalls: readSteps}
		e.Reasoning = nil
		before, _ := json.Marshal(e)
		policy.expire([]memoryEntry{e}, now, nil)
		policy.expire([]memoryEntry{e}, now, nil)
		got, _ := json.Marshal(e)
		if tc.expire {
			marker, _ := json.Marshal(expiredToolResult)
			for _, name := range []string{webSearchToolName, webFetchToolName} {
				before = bytes.ReplaceAll(before, []byte(`"result-`+name+`"`), marker)
			}
		}
		if !bytes.Equal(before, got) {
			t.Errorf("unexpected edits at %v: %s", tc.at, got)
		}
	}
	for _, s := range []toolMemorySettings{{Search: true, Minutes: 60}, {Search: true, Rounds: 10}, {Weather: true}, {}} {
		e := historyEntry(now, historyStep(webSearchToolName, weatherToolName))
		s.expire([]memoryEntry{e}, now, nil)
		got := e.Reasoning.Steps[0].Results
		if (got[0] == expiredToolResult) != s.Search || (got[1] == expiredToolResult) != s.Weather {
			t.Fatalf("zero limits %+v: %v", s, got)
		}
	}
}

func TestToolMemorySharedRounds(t *testing.T) {
	now := time.Now().UTC()
	policy := defaultToolMemory()
	policy.Rounds = 2
	entries := []memoryEntry{
		historyEntry(now, historyStep(webSearchToolName, weatherToolName)),
		historyEntry(now, historyStep(webSearchToolName), historyStep(webFetchToolName, webFetchToolName)),
		historyEntry(now), historyEntry(now, historyStep(weatherToolName)),
		historyEntry(now, historyStep(webFetchToolName)),
	}
	entries[4].Reasoning.Steps[0].Results[0] = `{"status":"no_results"}`
	policy.expire(entries, now, nil)
	if entries[0].Reasoning.Steps[0].Results[0] != expiredToolResult || entries[0].Reasoning.Steps[0].Results[1] == expiredToolResult ||
		entries[1].Reasoning.Steps[1].Results[1] == expiredToolResult {
		t.Fatal("wrong shared ranking")
	}
	entries[4].Reasoning.Steps[0].Results[0] = `{"error":"tool_failed"}`
	policy.Rounds = 1
	policy.expire(entries, now, nil)
	if entries[1].Reasoning.Steps[0].Results[0] != expiredToolResult {
		t.Fatal("error did not count")
	}
	// Changing selection must count even a prior marker, without restoring its content.
	policy = toolMemorySettings{Search: true, Weather: true, Minutes: 60, Rounds: 2}
	policy.expire(entries, now, nil)
	if entries[0].Reasoning.Steps[0].Results[1] != expiredToolResult || entries[1].Reasoning.Steps[0].Results[0] != expiredToolResult ||
		entries[3].Reasoning.Steps[0].Results[0] == expiredToolResult {
		t.Fatal("selection change or prior marker ignored")
	}
	older := historyEntry(now.Add(-2*time.Hour), historyStep(weatherToolName))
	policy.expire(append([]memoryEntry{older}, entries...), now, nil)
	if older.Reasoning.Steps[0].Results[0] != expiredToolResult {
		t.Fatal("both limits exceeded")
	}
}

func TestToolMemoryConfirmedAppend(t *testing.T) {
	now := time.Now().UTC()
	p := pluginForTest(t, &fakeHost{dir: t.TempDir()}, func() time.Time { return now }, nil)
	target := groupMessage(1, "").Ref.Target
	other := target
	other.ID++
	policy := defaultToolMemory()
	m := emptyMemory()
	for i := 0; i < 10; i++ {
		m.Entries = append(m.Entries, historyEntry(now, historyStep(webSearchToolName)))
	}
	m.Revision = newID()
	for _, group := range []sdk.Target{target, other} {
		if err := p.writeMemory(group, m, nil); err != nil {
			t.Fatal(err)
		}
	}
	last := historyEntry(now, historyStep(webFetchToolName))
	job := &task{target: target, config: &config{serviceSettings: serviceSettings{ToolMemory: policy}}}
	if err := p.appendMemory(job, m, last); err != nil {
		t.Fatal(err)
	}
	if err := p.appendMemory(job, m, last); err != nil {
		t.Fatal(err)
	}
	if err := p.appendMemory(job, m, historyEntry(now)); !errors.Is(err, sdk.ErrDocumentConflict) {
		t.Fatalf("stale write: %v", err)
	}
	saved, _, err := p.readMemory(target)
	if err != nil || len(saved.Entries) != 11 {
		t.Fatalf("append: %v", err)
	}
	for i, e := range saved.Entries {
		if (e.Reasoning.Steps[0].Results[0] == expiredToolResult) != (i == 0) {
			t.Fatalf("wrong eviction at %d", i)
		}
	}
	untouched, _, err := p.readMemory(other)
	if err != nil || len(untouched.Entries) != 10 || untouched.Entries[0].Reasoning.Steps[0].Results[0] == expiredToolResult {
		t.Fatal("other group changed")
	}
}

func TestExpiredToolReplayBeforeBudgetAndAfterRestart(t *testing.T) {
	now := time.Now().UTC()
	clock := func() time.Time { return now }
	var sends, models atomic.Int32
	h := &fakeHost{dir: t.TempDir(), send: func(target sdk.Target) (sdk.SendResult, error) {
		if sends.Add(1) == 1 {
			return sdk.SendResult{}, &sdk.Error{Kind: sdk.Timeout}
		}
		return sdk.SendResult{Ref: sdk.MessageRef{Target: target, ID: 2}, ConfirmedAt: now}, nil
	}}
	p := pluginForTest(t, h, clock, nil)
	cfg := configureTest(t, p, func(f *configForm) {
		f.Models[0].ModelKey = "simulated"
		f.InputBudget = 4096
		f.Groups = []groupSettings{{ID: "103", Tools: "web_search"}}
	})
	target := groupMessage(1, "").Ref.Target
	m := emptyMemory()
	m.Revision = newID()
	entry := historyEntry(now.Add(-61*time.Minute), historyStep(webSearchToolName))
	entry.Reasoning.Provider = cfg.historyProvider()
	raw := strings.Repeat("payload", 1000)
	entry.Reasoning.Steps[0].Results[0] = raw
	m.Entries = []memoryEntry{entry}
	if err := p.writeMemory(target, m, nil); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(p.memoryPath(target))
	closeTestPlugin(t, p)
	tr := func(r *http.Request) (*http.Response, error) {
		models.Add(1)
		var req struct {
			Messages []deepSeekMessage `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			return nil, err
		}
		msg := req.Messages
		body, _ := json.Marshal(msg)
		if len(msg) != 5+int(models.Load()) || msg[2].Reasoning == nil || *msg[2].Reasoning != "retained reasoning" ||
			len(msg[2].Calls) != 1 || msg[2].Calls[0].ID != msg[3].CallID || msg[3].Role != "tool" || msg[3].Content != expiredToolResult ||
			msg[4].Reasoning == nil || *msg[4].Reasoning != "final reasoning" || msg[4].Content != "answer" ||
			bytes.Contains(body, []byte("payload")) || bytes.Contains(body, []byte(entry.LegacySources)) {
			t.Errorf("bad replay: %s", body)
		}
		return modelText("[SAY]\nfollow up"), nil
	}
	p = pluginForTest(t, h, clock, tr)
	if r := webTurn(t, p, 1); r.Status != "send_unknown" {
		t.Fatalf("first: %+v", r)
	}
	after, _ := os.ReadFile(p.memoryPath(target))
	if bytes.Equal(before, after) || bytes.Contains(after, []byte("follow up")) || !bytes.Contains(after, []byte("incoming")) {
		t.Fatal("unconfirmed send must keep only incoming")
	}
	if r := webTurn(t, p, 2); r.Memory != "memory_committed" || models.Load() != 2 {
		t.Fatalf("second: %+v", r)
	}
	saved, after, err := p.readMemory(target)
	backup, _ := os.ReadFile(p.memoryPath(target) + ".bak")
	if err != nil || len(saved.Entries) != 4 || saved.Entries[0].LegacySources != entry.LegacySources || !bytes.Contains(backup, []byte("incoming")) || bytes.Contains(after, []byte("payload")) {
		t.Fatal("bad commit or backup")
	}
	t.Logf("tool content bytes before %d, after %d", len(raw), len(expiredToolResult))
}

func TestToolMemoryZeroKeepsLiveResult(t *testing.T) {
	var models atomic.Int32
	p := pluginForTest(t, &fakeHost{dir: t.TempDir()}, nil, func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/v1/tools/search" {
			return jsonResponse(`{"results":[{"url":"https://example.org/x","summary":"live-only"}]}`), nil
		}
		if models.Add(1) == 1 {
			return jsonResponse(`{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","tool_calls":[{"id":"live","type":"function","function":{"name":"web_search","arguments":"{\"query\":\"test\"}"}}]}}]}`), nil
		}
		var req struct {
			Messages []deepSeekMessage `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			return nil, err
		}
		if !strings.Contains(fmt.Sprint(req.Messages[len(req.Messages)-1].Content), "live-only") {
			t.Error("lost current result")
		}
		return modelText("[SAY]\nvisible"), nil
	})
	configureTest(t, p, func(f *configForm) {
		f.Models[0].ModelKey = "simulated"
		f.ToolMemory.Rounds = 0
		f.Groups = []groupSettings{{ID: "103", Tools: "web_search"}}
	})
	if r := webTurn(t, p, 1); r.Memory != "memory_committed" || models.Load() != 2 {
		t.Fatalf("turn: %+v", r)
	}
	m, _, err := p.readMemory(groupMessage(1, "").Ref.Target)
	if err != nil || len(m.Entries) != 2 || m.Entries[1].Reasoning.Steps[0].Results[0] != expiredToolResult || m.Entries[1].Assistant != "visible" {
		t.Fatal("zero retention saved raw result or lost answer")
	}
}

const readSteps = `[{"index":0,"calls":[{"index":0,"id":"srv-1","type":"deepseek_read_url","kind":"read_link","action":{"type":"read_link","url":"https://example.org/a"},"status":"completed","page":{"published_at":null},"signature":"opaque-1","extra":{"future":null}}]}]`

func webTurn(t *testing.T, p *assistant, id int64) runRecord {
	t.Helper()
	deliverTest(t, p, groupMessage(id, "请查看 https://example.org/a"))
	return terminalRun(t, p, "103", stableID(fmt.Sprintf("chat:group-103:%d", id)))
}
