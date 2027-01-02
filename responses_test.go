package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"github.com/ZhenForest/xsbot-core/sdk"
)

func relayProfile() modelProfile {
	return modelProfile{Name: "relay", ModelURL: "https://relay.example/v1/responses", ModelKey: "relay-secret", Model: "gpt-test", Protocol: "responses", Vision: true, Thinking: true, Effort: "high"}
}
func responseText(answer string) *http.Response {
	return jsonResponse(fmt.Sprintf(`{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":%q}]}],"usage":{"input_tokens":12,"output_tokens":5}}`, answer))
}

func checkResponseSession(t *testing.T, r *http.Request, body []byte, first string) string {
	t.Helper()
	var fields struct {
		Key string `json:"prompt_cache_key"`
	}
	if err := json.Unmarshal(body, &fields); err != nil {
		t.Error(err)
	}
	sessionID, threadID := r.Header.Get("Session-Id"), r.Header.Get("Thread-Id")
	if fields.Key == "" || sessionID != fields.Key || threadID != fields.Key || first != "" && sessionID != first {
		t.Errorf("prompt_cache_key=%q Session-Id=%q Thread-Id=%q first=%q", fields.Key, sessionID, threadID, first)
	}
	return sessionID
}

func checkNoResponseSession(t *testing.T, r *http.Request, body []byte) {
	t.Helper()
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		t.Error(err)
	}
	if _, ok := fields["prompt_cache_key"]; ok || len(r.Header.Values("Session-Id")) != 0 || len(r.Header.Values("Thread-Id")) != 0 {
		t.Errorf("unexpected Responses session on %s", r.URL.Path)
	}
}

func TestProfileMigrationAndIsolation(t *testing.T) {
	h := &fakeHost{dir: t.TempDir()}
	c := defaultConfig()
	c.Groups = []groupSettings{{ID: "103", Tools: "get_weather,deepseek_web_search,deepseek_read_url"}}
	m := c.Models[0]
	m.ModelKey, m.FilesKey, m.SearchKey = "original-secret", "files-secret", "search-secret"
	legacy := struct {
		config
		modelProfile
	}{c, m}
	legacy.Models = nil
	raw, _ := json.Marshal(legacy)
	raw = bytes.ReplaceAll(raw, []byte(`"models":null,`), nil)
	if err := os.WriteFile(filepath.Join(h.dir, "config.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	p := pluginForTest(t, h, nil, nil)
	ctx := context.Background()
	loaded, _ := p.managementConfig(ctx, "")
	if len(loaded.Models) != 1 || loaded.Models[0] != m || loaded.Groups[0].Tools != "get_weather" {
		t.Fatal("legacy profile or permissions migrated incorrectly")
	}
	configureTest(t, p, func(f *configForm) {
		f.Models = append(f.Models, relayProfile())
		f.Groups = append(f.Groups, groupSettings{ID: "104", Profile: "relay"})
	})
	cfg := configureTest(t, p, func(f *configForm) { slices.Reverse(f.Models) })
	if cfg.forGroup("103").modelProfile != m || cfg.forGroup("104").ModelKey != "relay-secret" || cfg.forGroup("104").ModelURL != "https://relay.example/v1" {
		t.Fatal("credentials did not follow profile")
	}
	closeTestPlugin(t, p)
	p = pluginForTest(t, h, nil, nil)
	form, err := p.Configuration(ctx)
	if err != nil || strings.Contains(form.Values, "-secret") {
		t.Fatal("configuration redaction", err)
	}
	for _, update := range []func(*configForm){
		func(f *configForm) { f.Models = nil },
		func(f *configForm) { f.Models = f.Models[1:] },
		func(f *configForm) { f.Models[0].Name = "default" },
		func(f *configForm) { f.Models[0].ModelURL = "https://other.example/v1" },
		func(f *configForm) { f.Models[0].ModelKey = "new"; f.Models[0].ClearModelKey = true },
		func(f *configForm) { f.Groups[0].Profile = "missing" },
	} {
		var f configForm
		if err = json.Unmarshal([]byte(form.Values), &f); err != nil {
			t.Fatal(err)
		}
		update(&f)
		data, _ := json.Marshal(f)
		if p.SaveConfiguration(ctx, form.Revision, string(data)) == nil {
			t.Fatal("invalid configuration accepted")
		}
	}
	cfg = configureTest(t, p, func(f *configForm) { f.Models[0].ClearModelKey = true })
	if cfg.forGroup("104").ModelKey != "" || cfg.forGroup("103").modelProfile != m {
		t.Fatal("credential clear crossed profiles")
	}
}

func TestResponsesTurnAndSharedHistory(t *testing.T) {
	var calls atomic.Int32
	var session string
	h := &fakeHost{dir: t.TempDir()}
	p := pluginForTest(t, h, nil, func(r *http.Request) (*http.Response, error) {
		data, _ := io.ReadAll(r.Body)
		body := string(data)
		n := calls.Add(1)
		if n == 3 {
			checkNoResponseSession(t, r, data)
			if r.URL.Path != "/chat/completions" || r.Header.Get("Authorization") != "Bearer ds-test" || strings.Contains(body, "opaque-private") || !strings.Contains(body, "weather-one") || !strings.Contains(body, "first answer") || strings.Contains(body, "https://docs.example/info") {
				t.Error("cross-profile history", body)
			}
			return modelText("[SAY]\nsecond answer"), nil
		}
		if r.URL.String() != "https://relay.example/v1/responses" || r.Header.Get("Authorization") != "Bearer relay-secret" {
			t.Error("incorrect backend")
		}
		for _, want := range []string{"不加引用角标", `"type":"web_search"`, `"type":"function"`, `"name":"get_weather"`, `"store":false`, `"stream":true`, `"effort":"high"`, `"max_output_tokens":8192`} {
			if !strings.Contains(body, want) {
				t.Errorf("missing %s in %s", want, body)
			}
		}
		if strings.Contains(body, `"max_tool_calls"`) {
			t.Error("relay rejects max_tool_calls on web search requests")
		}
		for _, bad := range []string{"web_fetch", "reasoning_content", `"tool_calls"`, `"tool_call_id"`, `"role":"tool"`, `"messages"`, `"function":{`} {
			if strings.Contains(body, bad) {
				t.Error("wrong format", bad, body)
			}
		}
		session = checkResponseSession(t, r, data, session)
		if n == 1 {
			return jsonResponse(progressEvent + "event: response.completed\ndata: " + `{"type":"response.completed","response":{"status":"completed","output":[` + progressItem + `,{"type":"reasoning","id":"rs_1","encrypted_content":"opaque-private","summary":[]},{"type":"function_call","id":"fc_1","call_id":"weather-one","name":"get_weather","arguments":"{}"}]}}` + "\n\n"), nil
		}
		if !strings.Contains(body, `"phase":"commentary"`) || !strings.Contains(body, "正在查找") || !strings.Contains(body, "opaque-private") || !strings.Contains(body, `"type":"function_call_output"`) || strings.Count(body, "weather-one") != 2 {
			t.Error("missing paired continuation", body)
		}
		return jsonResponse(`{"status":"completed","output":[{"type":"web_search_call","action":{"type":"search"}},{"type":"web_search_call","action":{"type":"open_page"}},{"type":"message","role":"assistant","content":[{"type":"output_text","text":"[SAY]\nfirst answer","annotations":[{"type":"url_citation","end_index":12,"url":"https://docs.example/info"}]}]}],"usage":{"input_tokens":17,"output_tokens":3}}`), nil
	})
	configureTest(t, p, func(f *configForm) {
		f.Models[0].ModelKey = "ds-test"
		f.Models = append(f.Models, relayProfile())
		f.Groups = []groupSettings{{ID: "103", Profile: "relay", Tools: "web_fetch,web_search,get_weather"}}
	})
	first := webTurn(t, p, 210)
	if first.Memory != "memory_committed" || first.Usage.Search != 1 || first.Usage.Fetch != 1 || first.Usage.Tools != 1 || first.Usage.Input != 17 {
		t.Fatal(first)
	}
	_, raw, err := p.readMemory(groupMessage(1, "").Ref.Target)
	sent := h.messages()
	if err != nil || bytes.Contains(raw, []byte("opaque-private")) || bytes.Contains(raw, []byte("正在查找")) || bytes.Contains(raw, []byte(`"sources"`)) ||
		bytes.Contains(raw, []byte("https://docs.example/info")) || len(sent) != 1 || sent[0][1].Text != "first answer" {
		t.Fatal("unexpected reply or metadata leaked", err)
	}
	configureTest(t, p, func(f *configForm) { f.Groups[0].Profile = "" })
	if turn := webTurn(t, p, 211); turn.Memory != "memory_committed" || calls.Load() != 3 {
		t.Fatal(turn)
	}
}

func TestResponsesMediaAndHistory(t *testing.T) {
	var photo bytes.Buffer
	if err := png.Encode(&photo, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	pdf := []byte("%PDF-1.7\nTEST")
	h := &fakeHost{dir: t.TempDir(), media: func(r sdk.Resource) (sdk.MediaHandle, error) {
		data := pdf
		if r.Token == "pic" {
			data = photo.Bytes()
		}
		return &fakeMedia{data: data, released: &atomic.Bool{}}, nil
	}}
	var calls atomic.Int32
	p := pluginForTest(t, h, nil, func(r *http.Request) (*http.Response, error) {
		body, _ := io.ReadAll(r.Body)
		n := calls.Add(1)
		if r.URL.Path != "/v1/responses" || bytes.Contains(body, []byte(`"file_id"`)) {
			t.Error("unexpected file upload")
		}
		imagePresent := bytes.Contains(body, []byte(dataURL("image/png", photo.Bytes()))) && bytes.Contains(body, []byte(`"type":"input_image"`))
		docPresent := bytes.Contains(body, []byte(dataURL("application/pdf", pdf))) && bytes.Contains(body, []byte(`"type":"input_file"`)) && bytes.Contains(body, []byte(`"filename":"notes.pdf"`))
		if imagePresent != (n != 3) || docPresent != (n == 1) {
			t.Errorf("media request %d %s", n, body)
		}
		return responseText("[SAY]\ndone"), nil
	})
	configureTest(t, p, func(f *configForm) {
		f.Models = append(f.Models, relayProfile())
		f.Groups = []groupSettings{{ID: "103", Profile: "relay", AllowAttachments: true}}
	})
	m := groupMessage(220, "read")
	name := "notes.pdf"
	m.Segments = append(m.Segments, sdk.Segment{Kind: sdk.Reply, QuoteStatus: sdk.QuoteReady, Quoted: &sdk.Message{Sender: sdk.Sender{ID: 99}, Segments: []sdk.Segment{{Kind: sdk.Image, Resource: &sdk.Resource{Token: "pic"}}}}}, sdk.Segment{Kind: sdk.File, Resource: &sdk.Resource{Token: "doc"}, Metadata: map[string]sdk.Scalar{"name": {String: &name}}})
	deliverTest(t, p, m)
	if r := terminalRun(t, p, "103", stableID("chat:group-103:220")); r.Memory != "memory_committed" {
		t.Fatal(r)
	}
	if r := webTurn(t, p, 221); r.Memory != "memory_committed" {
		t.Fatal(r)
	}
	configureTest(t, p, func(f *configForm) { f.Models[1].Model = "another" })
	if r := webTurn(t, p, 222); r.Memory != "memory_committed" || calls.Load() != 3 {
		t.Fatal(r)
	}
	_, raw, err := p.readMemory(m.Ref.Target)
	if err != nil || bytes.Contains(raw, []byte("base64,")) || !bytes.Contains(raw, []byte(name)) {
		t.Fatal("file bytes retained or label lost", err)
	}
}

func TestResponsesNativeFileTypes(t *testing.T) {
	for _, tc := range []struct {
		name string
		data []byte
		mime string
	}{
		{"sheet.xlsx", officeAttachmentFixture(t, "xl/workbook.xml"), "spreadsheetml.sheet"},
		{"slides.pptx", officeAttachmentFixture(t, "ppt/presentation.xml"), "presentationml.presentation"},
		{"text.docx", officeAttachmentFixture(t, "word/document.xml"), "wordprocessingml.document"},
		{"note.txt", []byte("test"), "text/plain"},
		{"data.csv", []byte("a,b\n1,2"), "text/csv"},
	} {
		name, mime := responseDocument(tc.name, tc.data)
		if name != tc.name || !strings.HasSuffix(mime, tc.mime) {
			t.Errorf("%s: %s %s", tc.name, name, mime)
		}
	}
}

func TestResponsesRejectPartialAndUnauthorized(t *testing.T) {
	for _, raw := range []string{
		`data: {"type":"response.output_item.done","item":{"type":"function_call"}}`,
		`{"status":"incomplete"}`,
		`{"status":"completed","output":[{"type":"web_search_call","action":{"type":"search"}}]}`,
		`{"status":"completed","output":[{"type":"function_call","status":"in_progress"}]}`,
	} {
		if _, err := parseResponses(strings.NewReader(raw), responseOptions{}, &usage{}); err == nil {
			t.Error("accepted", raw)
		}
	}
}

func TestResponsesScheduledRoutingAndConnection(t *testing.T) {
	h := &fakeHost{dir: t.TempDir()}
	var requests atomic.Int32
	p, clock, s := newScheduleTest(t, h, func(r *http.Request) (*http.Response, error) {
		b, _ := io.ReadAll(r.Body)
		if r.URL.Path != "/v1/responses" || r.Header.Get("Authorization") != "Bearer relay-secret" || bytes.Contains(b, []byte("web_search")) || bytes.Contains(b, []byte("web_fetch")) {
			t.Error("wrong model or permissions", string(b))
		}
		requests.Add(1)
		if bytes.Contains(b, []byte("scheduled_task/")) {
			checkResponseSession(t, r, b, "")
			return responseText("[SAY]\nOK"), nil
		}
		checkNoResponseSession(t, r, b)
		return responseText("OK"), nil
	}, scheduleForm{Remaining: 1})
	c := configureTest(t, p, func(f *configForm) {
		f.Models = append(f.Models, relayProfile())
		f.Groups[0].Profile = "relay"
		f.Groups[0].Tools = webFetchToolName
	})
	if _, err := p.RunConfigurationAction(context.Background(), c.Revision, "test_connection", `{"profile":"relay"}`); err != nil {
		t.Fatal(err)
	}
	clock.advance(p, 60)
	until(t, func() bool { return stoppedPlan(p, s.ID) })
	if requests.Load() != 2 || len(h.messages()) != 1 {
		t.Fatal("unexpected requests", requests.Load())
	}
}

func TestResponsesHistoryLimitsAndPrivateData(t *testing.T) {
	p := newAssistant()
	c := defaultConfig()
	c.modelProfile = relayProfile()
	e := historyEntry(p.now(), historyStep(weatherToolName, webFetchToolName, webSearchToolName))
	private := "prior-private-text"
	e.Reasoning.Steps[0].Text = &private
	g := groupSettings{Tools: "get_weather,web_fetch,web_search"}
	job := &task{config: &c}
	conv := chatConversation(job, g, memoryFile{Entries: []memoryEntry{e}}, []memoryPart{{Type: "text", Text: "next"}})
	input := p.responsesInput(job, conv)
	raw, err := json.Marshal(input.items)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"prior-private-text", "retained reasoning", "final reasoning", "web_fetch", "web_search", "reasoning_content", e.LegacySources, "历史相关链接"} {
		if bytes.Contains(raw, []byte(forbidden)) {
			t.Fatalf("private or revoked record leaked: %s", forbidden)
		}
	}
	if !bytes.Contains(raw, []byte("result-get_weather")) || !bytes.Contains(raw, []byte("function_call_output")) {
		t.Error("authorized pair not replayed")
	}
	var pics responseInput
	for range responsesImageCount + 1 {
		pics.items = append(pics.items, responseUserMessage{"user", []responsePart{{Type: "input_image", ImageURL: "data:image/png;base64,abc"}}})
	}
	pics.boundMedia(true)
	if pics.images != responsesImageCount || pics.items[0].(responseUserMessage).Content[0].Type != "input_text" || pics.items[responsesImageCount].(responseUserMessage).Content[0].Type != "input_image" {
		t.Fatal("current image displaced by old history")
	}
}

func TestRetryCanceledOnProfileSwitch(t *testing.T) {
	var calls, sends atomic.Int32
	h := &fakeHost{dir: t.TempDir(), send: func(target sdk.Target) (sdk.SendResult, error) {
		sends.Add(1)
		return sdk.SendResult{}, &sdk.Error{Kind: sdk.Unavailable}
	}}
	p, clock, s := newScheduleTest(t, h, func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		return modelText("[SAY]\npending"), nil
	}, scheduleForm{Remaining: 1})
	clock.advance(p, 60)
	until(t, func() bool { return pendingTry(p, s.ID, 1) })
	configureTest(t, p, func(f *configForm) { f.Models = append(f.Models, relayProfile()); f.Groups[0].Profile = "relay" })
	clock.advance(p, 30)
	until(t, func() bool { return stoppedPlan(p, s.ID) })
	if sends.Load() != 1 || calls.Load() != 1 {
		t.Fatalf("stale reply retried after profile switch, sends=%d calls=%d", sends.Load(), calls.Load())
	}
}

func TestResponsesRejectLocalSearch(t *testing.T) {
	var calls atomic.Int32
	h := &fakeHost{dir: t.TempDir()}
	p := pluginForTest(t, h, nil, func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		return jsonResponse(`{"status":"completed","output":[{"type":"function_call","name":"web_search","call_id":"untrusted","arguments":"{\"query\":\"abc\"}"}]}`), nil
	})
	configureTest(t, p, func(f *configForm) {
		f.Models = append(f.Models, relayProfile())
		f.Groups = []groupSettings{{ID: "103", Profile: "relay", Tools: "web_search,web_fetch"}}
	})
	r := webTurn(t, p, 245)
	if calls.Load() != 1 || r.ChatFailure != "tool:invalid_tool_call" || r.Usage.Search != 0 {
		t.Fatalf("local search attempted: %+v", r)
	}
}

func TestResponsesStopsAtCompletedEvent(t *testing.T) {
	reader, writer := io.Pipe()
	defer reader.Close()
	defer writer.Close()
	done := make(chan error, 1)
	go func() {
		reply, err := parseResponses(reader, responseOptions{}, &usage{})
		if err == nil && reply.finalText(64<<10) != "done" {
			err = fmt.Errorf("final answer missing")
		}
		done <- err
	}()
	_, err := io.WriteString(writer, "data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"done\"}]}]}}\n\n")
	if err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("waited for EOF after completed event")
	}
}

// Start with v1 memory from DeepSeek. Keep the visible conversation and
// portable functions across a round trip without rewriting private records.
func TestResponsesRoundTripGroupMemory(t *testing.T) {
	h := &fakeHost{dir: t.TempDir()}
	var requests atomic.Int32
	p := pluginForTest(t, h, nil, func(r *http.Request) (*http.Response, error) {
		raw, _ := io.ReadAll(r.Body)
		body := string(raw)
		for _, want := range []string{"shared-summary", "earlier-notice", "visible-question", "visible-answer", "result-get_weather"} {
			if !strings.Contains(body, want) {
				t.Errorf("missing %q in %s", want, body)
			}
		}
		switch requests.Add(1) {
		case 1:
			if r.URL.Path != "/v1/responses" || !strings.Contains(body, `"type":"web_search"`) {
				t.Error(body)
			}
			for _, bad := range []string{"secret-search", "secret-fetch", "result-web_search", "result-web_fetch", "retained reasoning", "final reasoning", "web_search-", "web_fetch-"} {
				if strings.Contains(body, bad) {
					t.Errorf("leaked %q in %s", bad, body)
				}
			}
			type item struct {
				Type                    string
				CallID                  string `json:"call_id"`
				Name, Arguments, Output string
			}
			var req struct{ Input []item }
			if err := json.Unmarshal(raw, &req); err != nil {
				return nil, err
			}
			var pairs []item
			for _, v := range req.Input {
				if v.Type != "" {
					pairs = append(pairs, v)
				}
			}
			if !slices.Equal(pairs, []item{
				{Type: "function_call", CallID: "get_weather-1", Name: weatherToolName, Arguments: `{"query":"test"}`},
				{Type: "function_call_output", CallID: "get_weather-1", Output: "result-get_weather"},
			}) {
				t.Errorf("wrong call pairs %v", pairs)
			}
			return responseText("[SAY]\nvisible-GPT-answer"), nil
		case 2:
			if r.URL.Path != "/chat/completions" {
				t.Error(r.URL.Path)
			}
			for _, want := range []string{"secret-search", "secret-fetch", "result-web_search", "result-web_fetch", "visible-GPT-answer", "retained reasoning", "final reasoning"} {
				if !strings.Contains(body, want) {
					t.Errorf("missing %q after switching back: %s", want, body)
				}
			}
			return modelText("[SAY]\nback"), nil
		}
		return nil, fmt.Errorf("unexpected request")
	})
	cfg := configureTest(t, p, func(f *configForm) {
		f.Models[0].ModelKey = "memory-test"
		f.Models = append(f.Models, relayProfile())
		f.Groups = []groupSettings{{ID: "103", Tools: "web_search,web_fetch,get_weather"}}
	})
	step := historyStep(webSearchToolName, weatherToolName, webFetchToolName)
	step.Calls[0].Function.Args = `{"query":"secret-search"}`
	step.Calls[2].Function.Args = `{"url":"secret-fetch"}`
	e := historyEntry(p.now(), step)
	e.User[0].Text, e.Assistant = "visible-question", "visible-answer"
	e.Reasoning.Provider = cfg.forGroup("103").historyProvider()
	m := emptyMemory()
	m.Revision, m.Summary = newID(), "shared-summary"
	m.Entries = []memoryEntry{e, {ID: newID(), Kind: "notice", Confirmed: p.now(), Assistant: "earlier-notice"}}
	target := groupMessage(1, "").Ref.Target
	if err := p.writeMemory(target, m, nil); err != nil {
		t.Fatal(err)
	}
	for i, profile := range []string{"relay", ""} {
		configureTest(t, p, func(f *configForm) { f.Groups[0].Profile = profile })
		if r := webTurn(t, p, int64(812+i)); r.Memory != "memory_committed" {
			t.Fatal(r)
		}
	}
	got, _, err := p.readMemory(target)
	if err != nil || got.Version != 2 || got.Summary != m.Summary || len(got.Entries) != 6 || got.Entries[0].ID != e.ID || requests.Load() != 2 {
		t.Fatal(got, err)
	}
}

func TestResponsesSummaryUsesVisibleHistory(t *testing.T) {
	h := &fakeHost{dir: t.TempDir()}
	var requests atomic.Int32
	p := pluginForTest(t, h, nil, func(r *http.Request) (*http.Response, error) {
		raw, _ := io.ReadAll(r.Body)
		body := string(raw)
		if r.URL.Path != "/v1/responses" || !strings.Contains(body, `"input":[`) || strings.Contains(body, "retained reasoning") || strings.Contains(body, "result-") {
			t.Error(body)
		}
		switch requests.Add(1) {
		case 1:
			checkNoResponseSession(t, r, raw)
			if !strings.Contains(body, `"max_output_tokens":512`) || !strings.Contains(body, "old-answer") || strings.Contains(body, "recent-answer") || strings.Contains(body, `"tools"`) || strings.Contains(body, "function_call") {
				t.Error(body)
			}
			return responseText("shared-compressed"), nil
		case 2:
			checkResponseSession(t, r, raw, "")
			if strings.Contains(body, "old-answer") || !strings.Contains(body, "shared-compressed") || !strings.Contains(body, "recent-answer") || !strings.Contains(body, `"tools"`) {
				t.Error(body)
			}
			return responseText("[SAY]\nlatest-answer"), nil
		}
		return nil, fmt.Errorf("unexpected request")
	})
	configureTest(t, p, func(f *configForm) {
		f.Models = append(f.Models, relayProfile())
		f.Groups = []groupSettings{{ID: "103", Profile: "relay", Tools: "get_weather"}}
		f.MaxRounds, f.KeepRounds, f.SummaryTokens = 2, 1, 512
	})
	m := emptyMemory()
	m.Revision = newID()
	m.Entries = []memoryEntry{historyEntry(p.now(), historyStep(weatherToolName)), historyEntry(p.now())}
	m.Entries[0].Assistant, m.Entries[1].Assistant = "old-answer", "recent-answer"
	target := groupMessage(1, "").Ref.Target
	if err := p.writeMemory(target, m, nil); err != nil {
		t.Fatal(err)
	}
	if r := webTurn(t, p, 820); r.Memory != "memory_committed" || r.Usage.Model != 2 {
		t.Fatal(r)
	}
	got, _, err := p.readMemory(target)
	if err != nil || got.Summary != "shared-compressed" || len(got.Entries) != 3 || got.Entries[0].ID != m.Entries[1].ID || got.Entries[2].Assistant != "latest-answer" {
		t.Fatal(got, err)
	}
}
