package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"github.com/ZhenForest/xsbot-core/sdk"
)

func TestWebLinkOnRequest(t *testing.T) {
	const link = "https://example.org/info"
	const answer = "看第 [1] 项，原文在 " + link
	for _, tools := range []string{webSearchToolName, nativeSearch} {
		t.Run(tools, func(t *testing.T) {
			h := &fakeHost{dir: t.TempDir()}
			var calls atomic.Int32
			p := pluginForTest(t, h, nil, func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == "/v1/tools/search" {
					return jsonResponse(`{"results":[{"url":"https://example.org/info","title":"info"}]}`), nil
				}
				var req struct {
					Messages []modelMessage `json:"messages"`
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					return nil, err
				}
				system := fmt.Sprint(req.Messages[0].Content)
				if strings.Contains(system, "<ref>") || !strings.Contains(system, "明确索要链接") || !strings.Contains(system, "不加引用角标") {
					t.Errorf("wrong web prompt: %s", system)
				}
				if tools == webSearchToolName && calls.Add(1) == 1 {
					return webToolFixture("s", tools, `{"query":"info"}`), nil
				}
				return jsonResponse(fmt.Sprintf(`{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":%q,"annotations":[{"type":"url_citation","url_citation":{"start_index":0,"end_index":3,"url":%q}}]}}]}`, answer, link)), nil
			})
			configureTest(t, p, func(f *configForm) {
				f.ModelKey = "simulated"
				f.Thinking = false
				f.Groups = []groupSettings{{ID: "103", Tools: tools}}
			})
			msg := groupMessage(22, "把原文链接发给我")
			deliverTest(t, p, msg)
			run := terminalRun(t, p, "103", stableID("chat:group-103:22"))
			if run.Memory != "memory_committed" || h.messages()[0][1].Text != answer {
				t.Fatalf("reply changed: %+v %+v", run, h.messages())
			}
			mem, _, err := p.readMemory(msg.Ref.Target)
			if err != nil || len(mem.Entries) != 1 || mem.Entries[0].Sources != link {
				t.Fatalf("internal URL: %+v %v", mem, err)
			}
		})
	}
}

func TestToolPromptPermissions(t *testing.T) {
	p := newAssistant()
	c := defaultConfig()
	names := []string{nativeSearch, nativeRead, webSearchToolName, webFetchToolName, weatherToolName}
	for mask := 0; mask < 1<<len(names); mask++ {
		var enabled []string
		for i, name := range names {
			if mask&(1<<i) != 0 {
				enabled = append(enabled, name)
			}
		}
		g := groupSettings{Tools: strings.Join(enabled, ","), Persona: "用短句"}
		for _, thinking := range []bool{false, true} {
			for _, vision := range []bool{false, true} {
				c.Thinking, c.Vision = thinking, vision
				messages := p.messagesFor(&task{config: &c}, g, emptyMemory(), nil)
				system := messages[0].Content.(string)
				search := slices.Contains(enabled, nativeSearch) || slices.Contains(enabled, webSearchToolName)
				deep := thinking && slices.Contains(enabled, nativeSearch)
				read := slices.Contains(enabled, nativeRead) && !deep
				fetch := slices.Contains(enabled, webFetchToolName)
				for text, want := range map[string]bool{
					"【当前可用能力】":   mask != 0,
					"【联网查询原则】":   search || read || fetch,
					"【网页回复】":     search || read || fetch,
					"可以联网搜索":     search,
					"先主动搜索":      search,
					"以图搜图":       vision && slices.Contains(enabled, nativeSearch),
					"打开搜索结果":     deep,
					"前 10 个不同":   read,
					"先读取可用链接":    read || fetch,
					"web_search": slices.Contains(enabled, webSearchToolName),
					"web_fetch":  fetch,
					"逐日天气":       slices.Contains(enabled, weatherToolName),
				} {
					if strings.Contains(system, text) != want {
						t.Fatalf("tools=%v thinking=%t vision=%t: want %q present=%t in %s", enabled, thinking, vision, text, want, system)
					}
				}
			}
		}
	}
}

func TestNativeSearchPromptWithOldDenial(t *testing.T) {
	p := newAssistant()
	c := defaultConfig()
	g := groupSettings{Persona: "用短句", Tools: "deepseek_web_search,deepseek_read_url"}
	m := memoryFile{Entries: []memoryEntry{{User: []memoryPart{{Type: "text", Text: "你能上网吗？"}}, Assistant: "我不能联网。"}}}
	current := []memoryPart{{Type: "text", Text: "这个游戏最近更新了什么？"}}
	messages := p.messagesFor(&task{config: &c}, g, m, current)
	if len(messages) != 4 || messages[2].Content != m.Entries[0].Assistant || messages[3].Content != current[0].Text {
		t.Fatalf("unexpected conversation: %+v", messages)
	}
	system := messages[0].Content.(string)
	for _, part := range []string{"【群人格】\n用短句", "【当前可用能力】", "以本轮能力为准", "【联网查询原则】", "先主动搜索", "不要未经尝试", "私人信息", "不必搜索", "不要假装查过", "【网页回复】"} {
		var ok bool
		_, system, ok = strings.Cut(system, part)
		if !ok {
			t.Fatalf("missing or misplaced %q: %s", part, messages[0].Content)
		}
	}
}

func TestGroupPromptAndQuotedInput(t *testing.T) {
	p := newAssistant()
	c := defaultConfig()
	task := &task{config: &c}
	g := groupSettings{Persona: "用短句", Knowledge: "高中同学", Tools: "get_weather"}
	msg := groupMessage(3, "")
	msg.Segments = []sdk.Segment{{Kind: sdk.Reply, QuoteStatus: sdk.QuoteReady, Quoted: &sdk.Message{Sender: sdk.Sender{ID: 99}, Segments: []sdk.Segment{{Kind: sdk.Text, Text: "上次的问题"}}}}}
	parts, err := chatInput(msg, time.Now(), nameOf(msg.Sender))
	if err != nil {
		t.Fatal(err)
	}
	var current []memoryPart
	for _, part := range parts {
		current = append(current, memoryPart{Type: "text", Text: part.text})
	}
	messages := p.messagesFor(task, g, emptyMemory(), current)
	system := fmt.Sprint(messages[0].Content)
	if !strings.Contains(system, "【群背景设定】\n高中同学\n\n【群人格】\n用短句") || strings.Contains(system, "【网页回复】") {
		t.Fatalf("unexpected system prompt: %s", system)
	}
	user := fmt.Sprint(messages[1].Content)
	if !strings.Contains(user, "[发言者引用了上述消息，未附带文字问题]") || strings.Contains(user, "请回应") || !strings.Contains(user, "上次的问题") {
		t.Fatalf("unexpected user content: %s", user)
	}
	m := memoryFile{Entries: []memoryEntry{{User: current, Assistant: "答复", Sources: "https://example.org"}}}
	summary := p.summaryMessages(task, m, 1)
	instructions := fmt.Sprint(summary[0].Content)
	if !strings.Contains(instructions, "按发言者") || !strings.Contains(instructions, "未经确认") || strings.Contains(fmt.Sprint(summary), "example.org") || strings.Contains(instructions, g.Persona) {
		t.Fatalf("unexpected summary prompt: %+v", summary)
	}
}

func TestWebSearchFetchAndPrivateSources(t *testing.T) {
	host := &fakeHost{dir: t.TempDir()}
	var modelCalls atomic.Int32
	const citedURL = "https://example.com/release?id=123"
	var citedID string
	p := pluginForTest(t, host, nil, func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/v1/tools/search":
			var body struct {
				Query       string `json:"query"`
				Count       int    `json:"count"`
				NeedContent bool   `json:"need_content"`
			}
			if err := json.NewDecoder(req.Body).Decode(&body); err != nil ||
				body.Query != "project release site:example.com after:2026-11-01" || body.Count != 8 || body.NeedContent {
				t.Errorf("wrong search request: %#v (%v)", body, err)
			}
			return jsonResponse(`{"results":[
				{"title":"Release notes","url":"https://example.com/release?utm_source=tracker&id=123","summary":"","snippet":"Fallback excerpt from the search result.","site_name":"Project","date":"2026-11-25T08:00:00+08:00","authority":4},
				{"title":"Duplicate","url":"https://EXAMPLE.com/release?id=123#top","summary":"Duplicate result."},
				{"title":"Unused result","url":"https://other.example/unrelated","summary":"This result was never cited.","site_name":null,"date":null},
				{"title":"Private host","url":"http://127.0.0.1/internal","summary":"Filtered."}
			]}`), nil
		case "/v1/tools/fetch":
			var body struct {
				URL string `json:"url"`
			}
			if err := json.NewDecoder(req.Body).Decode(&body); err != nil || body.URL != citedURL {
				t.Errorf("wrong page request: %#v (%v)", body, err)
			}
			return jsonResponse(fmt.Sprintf(`{"title":"Official release notes","content":%q}`, strings.Repeat("正文\n", 4000))), nil
		case "/chat/completions":
			var body struct {
				Messages []modelMessage `json:"messages"`
				Tools    []modelTool    `json:"tools"`
			}
			if err := json.NewDecoder(req.Body).Decode(&body); err != nil || len(body.Messages) == 0 {
				return nil, fmt.Errorf("invalid model request: %v", err)
			}
			if len(body.Tools) != 2 || body.Tools[0].Function.Name != webFetchToolName || body.Tools[1].Function.Name != webSearchToolName {
				t.Errorf("unexpected tools: %#v", body.Tools)
			}
			last := body.Messages[len(body.Messages)-1]
			switch modelCalls.Add(1) {
			case 1:
				return webToolFixture("find", webSearchToolName, `{"query":"project release site:example.com after:2026-11-01"}`), nil
			case 2:
				var result webSearchResult
				if err := json.Unmarshal([]byte(fmt.Sprint(last.Content)), &result); err != nil || len(result.Results) != 2 {
					return nil, fmt.Errorf("wrong search result: %v, %#v", err, last)
				}
				hit := result.Results[0]
				if last.CallID != "find" || result.Status != "ok" || result.CandidateCount != 4 ||
					hit.URL != citedURL || hit.ID == "" || hit.Site != "Project" ||
					hit.PublishedAt != "2026-11-25T00:00:00Z" || hit.Authority == nil || *hit.Authority != 4 ||
					hit.Summary != "Fallback excerpt from the search result." {
					t.Errorf("wrong normalized search result: %#v", result)
				}
				citedID = hit.ID
				return webToolFixture("read", webFetchToolName, fmt.Sprintf(`{"source_id":%q}`, citedID)), nil
			case 3:
				content := fmt.Sprint(last.Content)
				var page webPage
				if err := json.Unmarshal([]byte(content), &page); err != nil || last.CallID != "read" ||
					page.Status != "ok" || page.ID != citedID || page.URL != citedURL ||
					!page.Truncated || !strings.HasPrefix(page.Content, "正文") || len(content) > webResultLimit {
					t.Errorf("wrong bounded page result: %#v (%v)", last, err)
				}
				return modelText("已读到版本变更。第二项也在原文里。"), nil
			}
		}
		return nil, fmt.Errorf("unexpected request: %s", req.URL)
	})
	configureTest(t, p, func(f *configForm) {
		f.ModelKey = "simulated"
		f.Groups = []groupSettings{{ID: "103", Tools: "web_search,web_fetch"}}
	})
	message := groupMessage(57, "请查阅项目的最新发布说明。")
	deliverTest(t, p, message)
	run := terminalRun(t, p, "103", stableID("chat:group-103:57"))
	if run.Status != "sent" || run.Memory != "memory_committed" || run.Usage.Search != 1 ||
		run.Usage.Fetch != 1 || run.Usage.Tools != 2 || run.Usage.Model != 3 {
		t.Fatalf("unexpected run: %#v", run)
	}
	const wantReply = "已读到版本变更。第二项也在原文里。"
	sent := host.messages()
	if len(sent) != 1 || len(sent[0]) != 2 || sent[0][1].Text != wantReply {
		t.Fatalf("QQ reply = %#v", sent)
	}
	memory, _, err := p.readMemory(message.Ref.Target)
	if err != nil || len(memory.Entries) != 1 || memory.Entries[0].Assistant != wantReply ||
		memory.Entries[0].Sources != citedURL {
		t.Fatalf("recorded sources = %#v (%v)", memory, err)
	}
}

func TestWebSearchDistinguishesEmptyAndFilteredResults(t *testing.T) {
	var calls atomic.Int32
	p := pluginForTest(t, &fakeHost{dir: t.TempDir()}, nil, func(req *http.Request) (*http.Response, error) {
		switch calls.Add(1) {
		case 1:
			response := jsonResponse("{}")
			response.StatusCode = http.StatusRequestTimeout
			return response, nil
		case 2:
			return jsonResponse(`{"results":[]}`), nil
		case 3:
			return jsonResponse(`{"results":[{"url":"https://localhost.local/something"},{"url":"https://user:pass@example.com/a"}]}`), nil
		default:
			return nil, fmt.Errorf("unexpected request: %s", req.URL)
		}
	})
	cfg := configureTest(t, p, func(f *configForm) {
		f.ModelKey = "simulated"
		f.Groups = []groupSettings{{ID: "103", Tools: "web_search"}}
	})
	task := &task{config: cfg, run: runRecord{ID: newID(), Group: "103", Origin: "chat"}}
	for _, want := range []struct {
		status string
		count  int
	}{{"no_results", 0}, {"no_usable_results", 2}} {
		raw, err := p.invokeTool(context.Background(), task, want.status, webSearchToolName, `{"query":"some keyword"}`)
		var r webSearchResult
		if err != nil || json.Unmarshal([]byte(raw), &r) != nil || r.Status != want.status ||
			r.Results == nil || len(r.Results) != 0 || r.CandidateCount != want.count {
			t.Fatalf("search = %s (%v)", raw, err)
		}
	}
	raw, err := p.invokeTool(context.Background(), task, "no-permission", webFetchToolName, `{"url":"https://example.com/page"}`)
	if err != nil || raw != toolError("not_authorized") || calls.Load() != 3 || task.run.Usage.Fetch != 0 {
		t.Fatalf("fetch authorization or search retries: %s, calls=%d (%v)", raw, calls.Load(), err)
	}
}

func TestWebFetchExplicitURLAndUnknownSource(t *testing.T) {
	p := pluginForTest(t, &fakeHost{dir: t.TempDir()}, nil, func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/v1/tools/fetch" {
			return nil, fmt.Errorf("unexpected request %s", req.URL)
		}
		return jsonResponse(`{"title":"Title","content":"   "}`), nil
	})
	cfg := configureTest(t, p, func(f *configForm) {
		f.ModelKey = "simulated"
		f.Groups = []groupSettings{{ID: "103", Tools: "web_fetch"}}
	})
	task := &task{config: cfg, run: runRecord{ID: newID(), Group: "103", Origin: "chat"}}
	for _, sample := range []struct{ id, args, status string }{
		{"invalid", `{"url":"https://192.168.1.2/private"}`, "invalid_arguments"},
		{"missing", `{"source_id":"made-up"}`, "source_not_found"},
		{"explicit", `{"url":"https://example.com/page"}`, "no_content"},
	} {
		raw, err := p.invokeTool(context.Background(), task, sample.id, webFetchToolName, sample.args)
		if err != nil || !strings.Contains(raw, fmt.Sprintf("%q", sample.status)) {
			t.Fatalf("fetch %s = %s (%v)", sample.id, raw, err)
		}
	}
	if task.run.Usage.Fetch != 1 || len(task.webSources) != 0 {
		t.Fatalf("unexpected fetch work: %#v", task)
	}
}

func webToolFixture(id, name, arguments string) *http.Response {
	return jsonResponse(fmt.Sprintf(
		`{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","tool_calls":[{"id":%q,"type":"function","function":{"name":%q,"arguments":%q}}]}}]}`,
		id, name, arguments,
	))
}
