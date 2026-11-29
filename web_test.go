package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

func TestWebSearchFetchAndCitedSources(t *testing.T) {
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
				return modelText(fmt.Sprintf("已读到版本变更。<ref>%s</ref> 第二项也在原文里。<ref>%s</ref><ref>made-up</ref>", citedID, citedID)), nil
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
	const wantReply = "已读到版本变更。[1] 第二项也在原文里。[1]\n\n来源\n[1] Release notes\n" + citedURL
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
