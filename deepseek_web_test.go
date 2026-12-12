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
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"github.com/ZhenForest/xsbot-core/sdk"
)

// Fixtures exercise the Chat Completions protocol through an in-memory transport.
const readSteps = `[{"index":0,"calls":[{"index":0,"id":"srv-1","type":"deepseek_read_url","kind":"read_link","action":{"type":"read_link","url":"https://example.org/a"},"status":"completed","page":{"published_at":null},"signature":"opaque-1","extra":{"future":null}}]}]`

func webTurn(t *testing.T, p *assistant, id int64) runRecord {
	t.Helper()
	deliverTest(t, p, groupMessage(id, "请查看 https://example.org/a"))
	return terminalRun(t, p, "103", stableID(fmt.Sprintf("chat:group-103:%d", id)))
}

func TestNativeWebConfiguration(t *testing.T) {
	p := newAssistant()
	for _, tc := range []struct {
		protocol, model, tools string
		valid                  bool
	}{
		{"deepseek", "deepseek-flash", nativeSearch, true},
		{"deepseek", "deepseek-flash", nativeRead, true},
		{"deepseek", "deepseek-flash", "deepseek_web_search,deepseek_read_url,web_search,web_fetch,get_weather", true},
		{"deepseek", "deepseek-v4-pro", nativeSearch, false},
		{"compatible", "deepseek-flash", nativeRead, false},
		{"compatible", "other", "web_search,web_fetch", true},
		{"deepseek", "deepseek-flash", "unknown", false},
	} {
		c := defaultConfig()
		c.Protocol, c.Model = tc.protocol, tc.model
		c.Groups = []groupSettings{{ID: "103", Tools: tc.tools}}
		if err := p.validateConfig(&c); (err == nil) != tc.valid {
			t.Fatalf("%+v: %v", tc, err)
		}
	}
	tools := p.modelTools(normalizeTokens("deepseek_web_search,deepseek_read_url,deepseek_web_search，web_fetch"))
	b, err := json.Marshal(tools)
	if err != nil || len(tools) != 3 || !strings.HasPrefix(string(b), `[{"type":"deepseek_read_url"},{"type":"deepseek_web_search"},{"type":"function","function":{"name":"web_fetch"`) {
		t.Fatalf("declarations: %s, %v", b, err)
	}
}

func TestNativeReadReplayWithoutThinking(t *testing.T) {
	host := &fakeHost{dir: t.TempDir()}
	var requests atomic.Int32
	transport := func(r *http.Request) (*http.Response, error) {
		b, _ := io.ReadAll(r.Body)
		body := string(b)
		if r.URL.Path != "/chat/completions" || r.Header.Get("Authorization") != "Bearer simulated" || strings.Contains(body, "<ref>") || strings.Contains(body, "tool_choice") {
			return nil, fmt.Errorf("unexpected request %s %s", r.URL.Path, body)
		}
		call := requests.Add(1)
		if call <= 2 {
			if !strings.Contains(body, `"tools":[{"type":"deepseek_read_url"}]`) || !strings.Contains(body, `"thinking":{"type":"disabled"}`) || strings.Contains(body, "reasoning_content") {
				t.Errorf("wrong non-thinking request: %s", body)
			}
		}
		switch call {
		case 1:
			deadline, ok := r.Context().Deadline()
			if !ok || time.Until(deadline) <= 90*time.Second || time.Until(deadline) > 171*time.Second {
				t.Error("native call did not reserve send time")
			}
			return jsonResponse(`{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"  猫🐈。 ","server_tool_calls":` + readSteps + `,"annotations":[{"type":"url_citation","url_citation":{"start_index":2,"end_index":4,"url":"https://example.org/a?utm_source=x","title":"来源 A"}}]}}],"usage":{"server_tool_use":{"tool_fetch":1}}}`), nil
		case 2, 3:
			if !strings.Contains(body, `"server_tool_calls":`+readSteps) || !strings.Contains(body, `"content":"  猫🐈。 "`) || strings.Contains(body, "[1]") {
				t.Errorf("lost original reply or signature: %s", body)
			}
		case 4, 5:
			if strings.Contains(body, "opaque-1") || strings.Contains(body, "server_tool_calls") || !strings.Contains(body, "猫🐈。") {
				t.Errorf("wrong history after provider or permission change: %s", body)
			}
		}
		return modelText("继续"), nil
	}
	p := pluginForTest(t, host, nil, transport)
	configureTest(t, p, func(f *configForm) {
		f.ModelKey = "simulated"
		f.Thinking = false
		f.Groups = []groupSettings{{ID: "103", Tools: nativeRead}}
	})
	first := webTurn(t, p, 1)
	if first.Memory != "memory_committed" || first.Usage.Server.Fetch != 1 || first.Usage.Tools != 0 || first.Usage.Fetch != 0 || first.Usage.Model != 1 {
		t.Fatalf("read: %+v", first)
	}
	if got := host.messages()[0][1].Text; got != "猫🐈。" {
		t.Fatalf("visible reply: %q", got)
	}
	m, _, err := p.readMemory(groupMessage(1, "").Ref.Target)
	if err != nil || len(m.Entries) != 1 || m.Entries[0].Assistant != "猫🐈。" || m.Entries[0].Sources != "https://example.org/a" {
		t.Fatalf("citation lost from internal memory: %+v (%v)", m, err)
	}
	closeTestPlugin(t, p)
	p = pluginForTest(t, host, nil, transport)
	for id := int64(2); id <= 5; id++ {
		switch id {
		case 3:
			configureTest(t, p, func(f *configForm) { f.Thinking = true })
		case 4:
			configureTest(t, p, func(f *configForm) { f.ModelURL = "https://other.example" })
		case 5:
			configureTest(t, p, func(f *configForm) { f.ModelURL = deepSeekURL; f.Groups[0].Tools = nativeSearch })
		}
		if r := webTurn(t, p, id); r.Memory != "memory_committed" {
			t.Fatalf("follow-up %d: %+v", id, r)
		}
	}
}

func TestNativeMixedToolExchange(t *testing.T) {
	host := &fakeHost{dir: t.TempDir()}
	const steps = `[{"index":0,"reasoning_content":"stage","calls":[{"type":"deepseek_web_search","kind":"deep_search","status":"completed","action":{"type":"search","queries":["a","b"]}},{"type":"deepseek_web_search","kind":"deep_search","status":"completed","action":{"type":"open_page"}},{"type":"deepseek_web_search","kind":"deep_search","status":"completed","action":{"type":"find_in_page"}},{"type":"deepseek_web_search","kind":"deep_image_search","status":"failed","error":{"code":"unavailable"}}]}]`
	var count atomic.Int32
	p := pluginForTest(t, host, nil, func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/v1/tools/fetch" {
			return jsonResponse(`{"title":"独立","content":"网页正文"}`), nil
		}
		if r.URL.Path != "/chat/completions" {
			return nil, fmt.Errorf("unexpected %s", r.URL.Path)
		}
		b, _ := io.ReadAll(r.Body)
		body := string(b)
		if !strings.Contains(body, `"thinking":{"type":"enabled"}`) || !strings.Contains(body, `"reasoning_effort":"max"`) || !strings.Contains(body, `{"type":"deepseek_web_search"}`) || !strings.Contains(body, `"name":"web_fetch"`) {
			t.Errorf("wrong tools: %s", body)
		}
		if count.Add(1) == 1 {
			return jsonResponse(`{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","content":null,"reasoning_content":"mid","server_tool_calls":` + steps + `,"tool_calls":[{"type":"function","id":"fetch-1","function":{"name":"web_fetch","arguments":"{\"url\":\"https://example.org/a\"}"}}]}}],"usage":{"server_tool_use":{"tool_search":2,"tool_fetch":1,"tool_image_search":1}}}`), nil
		}
		if !strings.Contains(body, `"server_tool_calls":`+steps) || !strings.Contains(body, `"reasoning_content":"mid"`) || !strings.Contains(body, `"tool_call_id":"fetch-1"`) || strings.Count(body, `"role":"tool"`) != 1 {
			t.Errorf("mixed exchange lost: %s", body)
		}
		if count.Load() == 3 {
			return modelText("追问"), nil
		}
		var req struct {
			Messages []modelMessage `json:"messages"`
		}
		if err := json.Unmarshal(b, &req); err != nil {
			return nil, err
		}
		var page webPage
		if err := json.Unmarshal([]byte(req.Messages[len(req.Messages)-1].Content.(string)), &page); err != nil || page.ID == "" {
			return nil, fmt.Errorf("no page: %s", body)
		}
		return jsonResponse(fmt.Sprintf(`{"choices":[{"finish_reason":"stop","message":{"role":"assistant","reasoning_content":"final","content":"甲🐈乙<ref>%s</ref>","annotations":[{"type":"url_citation","url_citation":{"start_index":0,"end_index":2,"url":"https://example.org/b"}}]}}],"usage":{"server_tool_use":{"tool_search":1}}}`, page.ID)), nil
	})
	configureTest(t, p, func(f *configForm) {
		f.ModelKey = "simulated"
		f.Effort = "max"
		f.Groups = []groupSettings{{ID: "103", Tools: "deepseek_web_search,web_fetch"}}
	})
	r := webTurn(t, p, 1)
	if r.Memory != "memory_committed" || r.Usage.Tools != 1 || r.Usage.Model != 2 || r.Usage.Fetch != 1 || r.Usage.Server != (serverUsage{Search: 3, Fetch: 1, Image: 1}) || !slices.Equal(r.Usage.ServerErrors, []string{"unavailable"}) {
		t.Fatalf("mixed run: %+v", r)
	}
	if got := host.messages()[0][1].Text; got != "甲🐈乙" {
		t.Fatalf("reply: %q", got)
	}
	m, _, err := p.readMemory(groupMessage(1, "").Ref.Target)
	if err != nil || len(m.Entries) != 1 || m.Entries[0].Sources != "https://example.org/b\nhttps://example.org/a" {
		t.Fatalf("mixed sources: %+v (%v)", m, err)
	}
	if r = webTurn(t, p, 2); r.Memory != "memory_committed" || count.Load() != 3 {
		t.Fatalf("mixed history: %+v", r)
	}
}

func TestNativeImageSearch(t *testing.T) {
	var img bytes.Buffer
	if err := png.Encode(&img, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"image_search", "deep_image_search"} {
		t.Run(kind, func(t *testing.T) {
			var released atomic.Bool
			host := &fakeHost{dir: t.TempDir(), media: func(sdk.Resource) (sdk.MediaHandle, error) {
				return &fakeMedia{data: img.Bytes(), released: &released}, nil
			}}
			thinking := kind == "deep_image_search"
			mode := "disabled"
			if thinking {
				mode = "enabled"
			}
			p := pluginForTest(t, host, nil, func(req *http.Request) (*http.Response, error) {
				if req.URL.Path == "/files" {
					now := time.Now().Unix()
					return jsonResponse(fmt.Sprintf(`{"id":"file-api-picture","object":"file","bytes":%d,"created_at":%d,"expires_at":%d}`, img.Len(), now, now+7200)), nil
				}
				b, _ := io.ReadAll(req.Body)
				if req.URL.Path != "/chat/completions" || !bytes.Contains(b, []byte(`"file_id":"file-api-picture"`)) ||
					!bytes.Contains(b, []byte(`"tools":[{"type":"deepseek_read_url"},{"type":"deepseek_web_search"}]`)) ||
					!bytes.Contains(b, []byte(`"thinking":{"type":"`+mode+`"}`)) {
					return nil, fmt.Errorf("unexpected image search request %s %s", req.URL.Path, b)
				}
				return jsonResponse(fmt.Sprintf(`{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"原图","server_tool_calls":[{"index":0,"calls":[{"type":"deepseek_web_search","kind":%q,"action":{"type":"search","queries":[]},"status":"completed","sources":[{"url":"https://example.org/a","image_url":"https://example.org/p.png"}]}]}],"annotations":[{"type":"url_citation","url_citation":{"url":"https://example.org/a","start_index":0,"end_index":2}}]}}],"usage":{"server_tool_use":{"tool_image_search":1}}}`, kind)), nil
			})
			configureTest(t, p, func(f *configForm) {
				f.ModelKey = "simulated"
				f.Thinking = thinking
				f.Groups = []groupSettings{{ID: "103", Tools: "deepseek_web_search,deepseek_read_url"}}
			})
			m := groupMessage(9, "找原图")
			m.Segments = append(m.Segments, sdk.Segment{Kind: sdk.Image, Resource: &sdk.Resource{Token: "picture"}})
			deliverTest(t, p, m)
			r := terminalRun(t, p, "103", stableID("chat:group-103:9"))
			if r.Memory != "memory_committed" || r.Usage.Server.Image != 1 || r.Usage.Tools != 0 ||
				host.messages()[0][1].Text != "原图" {
				t.Fatalf("image search: %+v", r)
			}
		})
	}
}

func TestNativeSearchAndRevoke(t *testing.T) {
	host := &fakeHost{dir: t.TempDir()}
	started := make(chan struct{})
	var requests atomic.Int32
	p := pluginForTest(t, host, nil, func(r *http.Request) (*http.Response, error) {
		b, _ := io.ReadAll(r.Body)
		if !bytes.Contains(b, []byte(`"tools":[{"type":"deepseek_web_search"}]`)) ||
			!bytes.Contains(b, []byte(`"thinking":{"type":"disabled"}`)) {
			t.Errorf("search declaration: %s", b)
		}
		if requests.Add(1) == 1 {
			return jsonResponse(`{
				"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"答复",
				"server_tool_calls":[{"index":0,"calls":[{"type":"deepseek_web_search","kind":"search",
				"action":{"type":"search","queries":["first","second"]},"status":"completed",
				"sources":[{"url":"https://unused.example/a","published_at":null}]}]}]}}],
				"usage":{"server_tool_use":{"tool_search":2}}
			}`), nil
		}
		close(started)
		<-r.Context().Done()
		return nil, r.Context().Err()
	})
	configureTest(t, p, func(f *configForm) {
		f.ModelKey = "simulated"
		f.Thinking = false
		f.Groups = []groupSettings{{ID: "103", Tools: nativeSearch}}
	})
	if r := webTurn(t, p, 1); r.Memory != "memory_committed" || r.Usage.Server.Search != 2 || host.messages()[0][1].Text != "答复" {
		t.Fatalf("search with no cited sources: %+v", r)
	}
	deliverTest(t, p, groupMessage(2, "再查一次"))
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("request did not start")
	}
	configureTest(t, p, func(f *configForm) { f.Groups[0].Tools = "" })
	r := terminalRun(t, p, "103", stableID("chat:group-103:2"))
	if r.Status != "canceled" || len(host.messages()) != 1 {
		t.Fatalf("revoked request: %+v", r)
	}
}

func TestNativeWebErrorsAndNoSearch(t *testing.T) {
	for _, tc := range []struct{ name, body, want string }{
		{"generation", `{"error":{"message":"private"},"usage":{"completion_tokens":18,"server_tool_use":{"tool_search":2}}}`, "model:generation_failed"},
		{"length", `{"choices":[{"finish_reason":"length","message":{"role":"assistant","content":"partial"}}]}`, "model:output_or_context_limit"},
		{"filter", `{"choices":[{"finish_reason":"content_filter","message":{"role":"assistant","content":""}}]}`, "model:content_filter"},
		{"unexpected_type", `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"bad","server_tool_calls":` + readSteps + `}}]}`, "model:invalid_server_tool_calls"},
		{"invalid", `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"bad","server_tool_calls":1}}]}`, "model:invalid_server_tool_calls"},
		{"ordinary", `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"你好","server_tool_calls":[]}}]}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := pluginForTest(t, &fakeHost{dir: t.TempDir()}, nil, func(*http.Request) (*http.Response, error) { return jsonResponse(tc.body), nil })
			configureTest(t, p, func(f *configForm) {
				f.ModelKey = "simulated"
				f.Groups = []groupSettings{{ID: "103", Tools: nativeSearch}}
			})
			r := webTurn(t, p, 1)
			if r.ChatFailure != tc.want || (r.Memory == "memory_committed") != (tc.want == "") || r.Usage.Model != 1 || r.Usage.Tools != 0 {
				t.Fatalf("failure handling: %+v", r)
			}
			if tc.name == "generation" && (r.Usage.Output != 18 || r.Usage.Server.Search != 2) {
				t.Fatalf("lost error usage: %+v", r)
			}
		})
	}
}

func TestNativeCitationBounds(t *testing.T) {
	raw := json.RawMessage(`[
 {"type":"url_citation","url_citation":{"url":"https://b.example/b","start_index":2,"end_index":3}},
 {"type":"url_citation","url_citation":{"url":"https://a.example/a?utm_source=ignore","start_index":0,"end_index":1}},
 {"type":"url_citation","url_citation":{"url":"https://127.0.0.1/b","start_index":0,"end_index":1}},
 {"type":"url_citation","url_citation":{"url":"https://c.example/?token=abcd","start_index":0,"end_index":1}},
 {"type":"url_citation","url_citation":{"url":"https://invalid.example/","start_index":1,"end_index":999}},
 {"type":"url_citation","url_citation":{"url":"https://invalid.example/","start_index":"no","end_index":2}}
 ]`)
	got, links := webReply("🍉甲乙<ref>id</ref><ref>bad</ref>", []webSource{{ID: "id", URL: "https://a.example/a"}}, nil, webCitations(raw))
	if got != "🍉甲乙" || !slices.Equal(links, []string{"https://a.example/a", "https://b.example/b"}) {
		t.Fatalf("citations: %q %v", got, links)
	}
}

func TestNativeHistoryBudget(t *testing.T) {
	p := pluginForTest(t, &fakeHost{dir: t.TempDir()}, nil, nil)
	cfg := defaultConfig()
	cfg.InputBudget = 4096
	group := groupSettings{ID: "103", Tools: nativeRead}
	task := &task{config: &cfg}
	m := emptyMemory()
	entry := func(size int) memoryEntry {
		return memoryEntry{ID: newID(), Kind: "chat", User: []memoryPart{{Type: "text", Text: "question"}}, Assistant: "visible", Web: &webHistory{
			rememberedReasoning: rememberedReasoning{Provider: cfg.historyProvider()}, Content: "original", ServerCalls: strings.Replace(readSteps, "opaque-1", strings.Repeat("x", size), 1),
		}}
	}
	m.Entries = []memoryEntry{entry(5000)}
	if fitsInput(p.messagesFor(task, group, m, nil), cfg.InputBudget) {
		t.Fatal("signature omitted from input budget")
	}
	if b, _ := json.Marshal(p.summaryMessages(task, m, 1)); strings.Contains(string(b), "server_tool_calls") || !strings.Contains(string(b), "visible") {
		t.Fatal("summary includes hidden trace")
	}
	reduced, err := p.compress(context.Background(), task, group, m, nil)
	if err != nil || reduced.Entries[0].Web != nil || reduced.Entries[0].Assistant != "visible" {
		t.Fatalf("budget: %v", err)
	}
	target := groupMessage(1, "").Ref.Target
	m.Entries = []memoryEntry{entry(memoryLimit / 2)}
	if err := p.appendMemory(target, m, entry(memoryLimit/2), cfg.ToolMemory); err != nil {
		t.Fatal(err)
	}
	saved, _, err := p.readMemory(target)
	if err != nil || len(saved.Entries) != 2 || saved.Entries[0].Web != nil || saved.Entries[1].Web == nil || saved.Entries[0].Assistant != "visible" {
		t.Fatalf("failed to evict oldest trace: %v", err)
	}
}
