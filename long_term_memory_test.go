package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
	"github.com/ZhenForest/xsbot-core/sdk"
)

func readLongTermTest(t *testing.T, p *assistant, group string) sdk.Document {
	t.Helper()
	doc, err := p.ReadDocument(t.Context(), "long_term_memory", fmt.Sprintf(`{"group":%q}`, group))
	if err != nil {
		t.Fatal(err)
	}
	return doc
}

func readChatMemoryTest(t *testing.T, p *assistant, group string) memoryFile {
	t.Helper()
	target, err := groupTarget(group)
	if err != nil {
		t.Fatal(err)
	}
	p.stateMu.Lock()
	defer p.stateMu.Unlock()
	m, _, err := p.readMemory(target)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func saveLongTermTest(t *testing.T, p *assistant, text string) sdk.Document {
	t.Helper()
	doc := readLongTermTest(t, p, "103")
	saved, err := p.SaveDocument(t.Context(), longTermMemoryToolName, doc.Key, doc.Revision, text)
	if err != nil || saved.Content != text || saved.Revision != stableID(text) {
		t.Fatal(saved, err)
	}
	return saved
}

func memoryJob(t *testing.T, p *assistant) *task {
	t.Helper()
	cfg := configureTest(t, p, func(f *configForm) {
		f.Groups = []groupSettings{{ID: "103", Tools: longTermMemoryToolName}, {ID: "104"}}
	})
	job := &task{target: groupMessage(1, "").Ref.Target, config: cfg.forGroup("103"), run: runRecord{ID: newID(), Group: "103", Origin: "chat"}}
	p.prepareLongTerm(job)
	return job
}

func TestLongTermMemoryDocuments(t *testing.T) {
	ctx := t.Context()
	p := pluginForTest(t, &fakeHost{dir: t.TempDir()}, nil, nil)
	editors, err := p.DocumentEditors(ctx)
	if err != nil || len(editors) != 2 || editors[1].Format != "text" || editors[1].MaxBytes != 64<<10 {
		t.Fatal(editors, err)
	}
	empty := readLongTermTest(t, p, "103")
	target := groupMessage(1, "").Ref.Target
	path := p.longTermPath(target)
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) || empty.Content != "" || empty.Key != "group-103" {
		t.Fatal(empty, err)
	}
	const text = "开头无标题\r\n# 活动\r\n## 读书会\r\n周五 📖\r\n"
	first := saveLongTermTest(t, p, text)
	if _, err := p.SaveDocument(ctx, longTermMemoryToolName, first.Key, empty.Revision, "覆盖"); !errors.Is(err, sdk.ErrDocumentConflict) {
		t.Fatal(err)
	}
	for _, bad := range []string{string([]byte{0xff}), strings.Repeat("a", longTermMemoryLimit+1)} {
		if _, err := p.SaveDocument(ctx, longTermMemoryToolName, first.Key, first.Revision, bad); err == nil {
			t.Fatal("accepted bad input")
		}
	}
	if _, err := p.SaveDocument(ctx, longTermMemoryToolName, "group-../103", first.Revision, text); err == nil {
		t.Fatal("accepted path")
	}
	saved := saveLongTermTest(t, p, text+"备注")
	if saveLongTermTest(t, p, saved.Content) != saved || readLongTermTest(t, p, "104").Content != "" {
		t.Fatal("revision or isolation")
	}
	if b, err := os.ReadFile(path + ".bak"); err != nil || string(b) != text {
		t.Fatal(string(b), err)
	}
	if _, err := p.clearMemory(ctx, p.config.Revision, "103"); err != nil || readLongTermTest(t, p, "103") != saved {
		t.Fatal(err)
	}
	for _, bad := range []string{string([]byte{0xff}), strings.Repeat("a", longTermMemoryLimit+1)} {
		if err := os.WriteFile(path, []byte(bad), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := p.ReadDocument(ctx, longTermMemoryToolName, `{"group":"103"}`); err == nil {
			t.Fatal("read corrupt file")
		}
		if _, err := p.SaveDocument(ctx, longTermMemoryToolName, saved.Key, saved.Revision, "replacement"); err == nil {
			t.Fatal("overwrote corrupt file")
		}
		if b, _ := os.ReadFile(path); string(b) != bad {
			t.Fatal("corrupt file changed")
		}
	}
}

func TestLongTermMemoryMarkdown(t *testing.T) {
	const md = "前言\n# 活动 ##\r\n## 重名\n周五\n````go\n# 假标题\n```\n## 隐藏\n````\n  ~~~\n## 隐藏\n~~~~\n### 子节\n###无空格\n    # 缩进\n####### 过深\n## 重名\n周五\n# 结束"
	if got := memoryOutline(md); got != "1 活动\n  2 重名\n    3 子节\n  4 重名\n5 结束" {
		t.Fatal(got)
	}
	start, end, err := memoryRange(md, 2)
	if err != nil || !strings.HasPrefix(md[start:end], "## 重名\n周五") || !strings.Contains(md[start:end], "### 子节") || md[end:] != "## 重名\n周五\n# 结束" {
		t.Fatal(start, end, err)
	}
	edit := func(text string, n int, old, newText string) string {
		t.Helper()
		got, err := (longTermArgs{number: n, Old: &old, New: &newText}).edit(text)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	got := edit(md, 4, "周五", "周六")
	got = edit(got, 4, "", "报名")
	if !strings.HasSuffix(got, "## 重名\n周六\n报名\n# 结束") || edit(got, 4, "", "报名") != got || edit(got, 4, "报名\n", "") != edit(md, 4, "周五", "周六") {
		t.Fatal(got)
	}
	if edit("末行", 0, "", "继续\n") != "末行\n继续\n" {
		t.Fatal("append")
	}
	win := edit("# 标题\r\n上周五\r\n# 下节", 1, "", "周五")
	if win != "# 标题\r\n上周五\r\n周五\r\n# 下节" || edit(win, 1, "", "周五") != win {
		t.Fatal(win)
	}
	for _, args := range []string{
		`{"action":"edit","old_text":"周五","new_text":"周一"}`,
		`{"action":"edit","section":6,"old_text":"","new_text":"周一"}`,
		`{"action":"edit","section":2,"old_text":"前言","new_text":""}`,
		`{"action":"edit","old_text":"` + "\x60\x60\x60" + `","new_text":""}`,
	} {
		a, err := decodeLongTermArgs([]byte(args))
		if err != nil {
			t.Fatal(err)
		}
		if _, err = a.edit(md); err == nil {
			t.Fatal(args)
		}
	}
}

func TestLongTermMemoryPagination(t *testing.T) {
	md := strings.Repeat("## 资料📖\n含反斜线\\、<>&、引号\"及换行\n", 800)
	ref := memoryReference(md)
	if utf8.RuneCountInString(ref) > 1024 || !strings.Contains(ref, "截短") || strings.Contains(ref, "反斜线") {
		t.Fatal(ref)
	}
	rev := stableID(md)
	for _, text := range []string{md, memoryOutline(md), ""} {
		var got strings.Builder
		offset := 0
		for {
			b, err := longTermPage(text, rev, offset)
			var result longTermResult
			if err != nil || len(b) > 8192 || json.Unmarshal(b, &result) != nil || result.Content == nil || result.Revision != rev {
				t.Fatal(offset, len(b), err)
			}
			got.WriteString(*result.Content)
			if result.Next == 0 {
				break
			}
			if result.Next <= offset || result.Next != utf8.RuneCountInString(got.String()) {
				t.Fatal(result.Next)
			}
			offset = result.Next
		}
		if got.String() != text {
			t.Fatal("incomplete page")
		}
		if _, err := longTermPage(text, rev, utf8.RuneCountInString(text)+1); err == nil {
			t.Fatal("offset")
		}
	}
}

func TestLongTermMemoryConflictAndRevocation(t *testing.T) {
	p := pluginForTest(t, &fakeHost{dir: t.TempDir()}, nil, nil)
	saveLongTermTest(t, p, "# 原标题\n旧")
	job := memoryJob(t, p)
	for _, args := range []string{
		`{"action":"read","group":"104"}`, `{"action":"read","path":"abc"}`, `{"action":"write"}`,
		`{"action":"edit","old_text":""}`, `{"action":"edit","old_text":"","new_text":""}`,
		`{"action":"read","section":-1}`, `{"action":"read","section":"1"}`, `{"action":"read","offset":-1}`,
		`{"action":"edit","section":"outline","old_text":"","new_text":"x"}`, `{"action":"read","new_text":"x"}`,
	} {
		if got := p.executeTool(t.Context(), job, "test", longTermMemoryToolName, args); got != toolError("invalid_arguments") {
			t.Fatal(args, got)
		}
	}
	call := func(args string) string { return p.executeTool(t.Context(), job, "test", longTermMemoryToolName, args) }
	const appendArgs = `{"action":"edit","section":1,"old_text":"","new_text":"追加"}`
	admin := saveLongTermTest(t, p, "# 新标题\n新\n# 原标题\n旧")
	for _, args := range []string{appendArgs, `{"action":"read","section":1}`, `{"action":"read","offset":1}`} {
		if got := call(args); !strings.Contains(got, memoryConflict) {
			t.Fatal(got)
		}
	}
	if got := call(`{"action":"read","section":"\u006futline"}`); !strings.Contains(got, "1 新标题") {
		t.Fatal(got)
	}
	if got := call(appendArgs); !strings.Contains(got, memoryConflict) {
		t.Fatal("same response reused a stale section", got)
	}
	job.run.Usage.Model++
	for _, id := range []string{"a", "a", "b"} {
		got, err := p.invokeTool(t.Context(), job, id, longTermMemoryToolName, appendArgs)
		if err != nil || !strings.Contains(got, `"status":"ok"`) {
			t.Fatal(got, err)
		}
	}
	if _, err := p.invokeTool(t.Context(), job, "a", longTermMemoryToolName, `{"action":"read"}`); err == nil {
		t.Fatal("conflicting call ID")
	}
	if _, err := p.SaveDocument(t.Context(), longTermMemoryToolName, admin.Key, admin.Revision, "lost"); !errors.Is(err, sdk.ErrDocumentConflict) {
		t.Fatal(err)
	}
	configureTest(t, p, func(f *configForm) { f.Groups[0].Tools = "" })
	if got := call(appendArgs); got != toolError("not_authorized") {
		t.Fatal(got)
	}
	if doc := readLongTermTest(t, p, "103"); doc.Content != "# 新标题\n新\n追加\n# 原标题\n旧" {
		t.Fatal(doc)
	}
}

func TestLongTermMemoryConcurrentWriters(t *testing.T) {
	p := pluginForTest(t, &fakeHost{dir: t.TempDir()}, nil, nil)
	for range 8 {
		job := memoryJob(t, p)
		before := readLongTermTest(t, p, "103")
		done := make(chan string, 1)
		go func() {
			done <- p.executeTool(t.Context(), job, "test", longTermMemoryToolName, `{"action":"edit","old_text":"","new_text":"模型"}`)
		}()
		_, err := p.SaveDocument(t.Context(), longTermMemoryToolName, before.Key, before.Revision, before.Content+"管理")
		res := <-done
		after := readLongTermTest(t, p, "103")
		if err == nil {
			if !strings.Contains(res, memoryConflict) || after.Content != before.Content+"管理" {
				t.Fatal(res, after)
			}
		} else if !errors.Is(err, sdk.ErrDocumentConflict) || !strings.Contains(res, `"status":"ok"`) || !strings.HasSuffix(after.Content, "模型") {
			t.Fatal(err, res, after)
		}
		saveLongTermTest(t, p, "")
	}
}

func TestLongTermMemoryExpiry(t *testing.T) {
	now := time.Now()
	doc := longTermDocument(groupMessage(1, "").Ref.Target, "资料")
	page, _ := longTermPage(doc.Content, doc.Revision, 0)
	receipt := `{"status":"ok","message":"已保存"}`
	makeEntry := func(at time.Time) memoryEntry {
		step := historyStep(longTermMemoryToolName, longTermMemoryToolName, weatherToolName)
		step.Results[0], step.Results[1] = string(page), receipt
		step.Calls[1].Function.Args = `{ "action":"edit","old_text":"A","new_text":"B" }`
		return historyEntry(at, step)
	}
	for _, policy := range []toolMemorySettings{{}, {LongTermMemory: true, Minutes: 60, Rounds: 1}, {LongTermMemory: true, Weather: true, Minutes: 60, Rounds: 1}} {
		entries := []memoryEntry{makeEntry(now.Add(-time.Hour)), historyEntry(now, historyStep(weatherToolName))}
		step := entries[0].Reasoning.Steps[0]
		policy.expire(entries, now, &doc)
		if (step.Results[0] == expiredToolResult) != policy.Weather || (step.Results[1] == expiredToolResult) != policy.Weather {
			t.Fatal(step.Results)
		}
		original := step.Results[0]
		step.Results[0] = expiredToolResult
		want, _ := json.Marshal(entries)
		step.Results[0] = original
		policy.expire(entries, now, &sdk.Document{})
		after, _ := json.Marshal(entries)
		if string(want) != string(after) {
			t.Fatal("only the read result should expire", string(after))
		}
	}
	for _, result := range []string{string(page), `{"content":"资料"}`, `{"status":"ok","revision":7,"content":"坏"}`, `{"error":"x","content":"旧"}`, "bad JSON", receipt, toolError("invalid_arguments")} {
		e := makeEntry(now)
		step := e.Reasoning.Steps[0]
		step.Results[0] = result
		changed := doc
		changed.Revision = stableID("其他章节已改")
		policy := toolMemorySettings{}
		policy.expire([]memoryEntry{e}, now, &changed)
		if (step.Results[0] == expiredToolResult) != (result != receipt && result != toolError("invalid_arguments")) {
			t.Fatal(result)
		}
	}
	for _, policy := range []toolMemorySettings{{LongTermMemory: true, Minutes: 60, Rounds: 1}, {LongTermMemory: true, Minutes: 60}, {LongTermMemory: true, Rounds: 1}} {
		e := makeEntry(now)
		if policy.Minutes > 0 && policy.Rounds > 0 {
			e.Confirmed = now.Add(-time.Hour - time.Nanosecond)
		}
		policy.expire([]memoryEntry{e}, now, &doc)
		if got := e.Reasoning.Steps[0].Results; got[0] != expiredToolResult || got[1] != expiredToolResult || got[2] == expiredToolResult {
			t.Fatal(got)
		}
	}
}
