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
	h := &fakeHost{dir: t.TempDir()}
	p := pluginForTest(t, h, nil, func(r *http.Request) (*http.Response, error) {
		data, _ := io.ReadAll(r.Body)
		body := string(data)
		n := calls.Add(1)
		if n == 3 {
			if r.URL.Path != "/chat/completions" || r.Header.Get("Authorization") != "Bearer ds-test" || strings.Contains(body, "opaque-private") || !strings.Contains(body, "weather-one") || !strings.Contains(body, "first answer") || strings.Contains(body, "https://docs.example/info") {
				t.Error("cross-profile history", body)
			}
			return modelText("second answer"), nil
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
		if strings.Contains(body, "web_fetch") || strings.Contains(body, "reasoning_content") {
			t.Error("wrong format", body)
		}
		if n == 1 {
			return jsonResponse(progressEvent + "event: response.completed\ndata: " + `{"type":"response.completed","response":{"status":"completed","output":[` + progressItem + `,{"type":"reasoning","id":"rs_1","encrypted_content":"opaque-private","summary":[]},{"type":"function_call","id":"fc_1","call_id":"weather-one","name":"get_weather","arguments":"{}"}]}}` + "\n\n"), nil
		}
		if !strings.Contains(body, `"phase":"commentary"`) || !strings.Contains(body, "正在查找") || !strings.Contains(body, "opaque-private") || !strings.Contains(body, `"type":"function_call_output"`) || strings.Count(body, "weather-one") != 2 {
			t.Error("missing paired continuation", body)
		}
		return jsonResponse(`{"status":"completed","output":[{"type":"web_search_call","action":{"type":"search"}},{"type":"web_search_call","action":{"type":"open_page"}},{"type":"message","role":"assistant","content":[{"type":"output_text","text":"first answer","annotations":[{"type":"url_citation","end_index":12,"url":"https://docs.example/info"}]}]}],"usage":{"input_tokens":17,"output_tokens":3}}`), nil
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
		bytes.Contains(raw, []byte("https://docs.example/info")) || len(sent) != 2 || sent[0][1].Text != "正在查找" || sent[1][1].Text != "first answer" {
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
		return responseText("done"), nil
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
	e := historyEntry(p.now(), historyStep(weatherToolName, webFetchToolName))
	private := "prior-private-text"
	e.Reasoning.Steps[0].Text = &private
	g := groupSettings{Tools: "get_weather,web_fetch"}
	msgs := p.messagesFor(&task{config: &c}, g, memoryFile{Entries: []memoryEntry{e}}, []memoryPart{{Type: "text", Text: "next"}})
	input, _, err := responsesInput(msgs)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(input)
	for _, forbidden := range []string{"prior-private-text", "retained reasoning", "final reasoning", "result-web_fetch", "reasoning_content", e.LegacySources, "历史相关链接"} {
		if bytes.Contains(raw, []byte(forbidden)) {
			t.Fatalf("private or revoked record leaked: %s", forbidden)
		}
	}
	if !bytes.Contains(raw, []byte("result-get_weather")) || !bytes.Contains(raw, []byte("function_call_output")) {
		t.Error("authorized pair not replayed")
	}
	var pics []modelMessage
	for range responsesImageCount + 1 {
		pics = append(pics, modelMessage{Role: "user", Content: []responsePart{{Type: "input_image", ImageURL: "data:image/png;base64,abc"}}})
	}
	boundResponsesHistory(pics, true)
	_, n := inputSize(pics)
	if n != responsesImageCount || pics[0].Content.([]responsePart)[0].Type != "input_text" || pics[responsesImageCount].Content.([]responsePart)[0].Type != "input_image" {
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
		return modelText("pending"), nil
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
		if text, ok := finalText(reply, 64<<10); err == nil && (!ok || text != "done") {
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
