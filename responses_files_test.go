package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"github.com/ZhenForest/xsbot-core/sdk"
)

const codeItem = `{"type":"code_interpreter_call","id":"ci_1","container_id":"cntr_task","status":"completed","code":"private-code","outputs":[{"type":"logs","logs":"private-log"}]}`

func artifactMessage(text string, ids ...string) string {
	var annotations []string
	for _, id := range ids {
		annotations = append(annotations, fmt.Sprintf(`{"type":"container_file_citation","container_id":"cntr_task","file_id":%q,"filename":"表格.csv","start_index":0,"end_index":0}`, id))
	}
	return fmt.Sprintf(`{"type":"message","role":"assistant","phase":"final_answer","status":"completed","content":[{"type":"output_text","text":%q,"annotations":[%s]}]}`, text, strings.Join(annotations, ","))
}

func generatedFileResponse(t *testing.T, r *http.Request) *http.Response {
	t.Helper()
	if r.Method != "GET" || r.URL.Host != "relay.example" || r.Header.Get("Authorization") != "Bearer relay-secret" || r.URL.RawQuery != "" {
		t.Error("unexpected container request", r.Method, r.URL.Path)
	}
	for _, id := range []string{"cfile_1", "cfile_2"} {
		path := "/v1/containers/cntr_task/files/" + id
		data := "raw-" + id + "\x00"
		switch r.URL.Path {
		case path:
			return jsonResponse(fmt.Sprintf(`{"object":"container.file","source":"assistant","id":%q,"container_id":"cntr_task","bytes":%d}`, id, len(data)))
		case path + "/content":
			return jsonResponse(data)
		}
	}
	t.Error("unexpected file request", r.URL.Path)
	return jsonResponse("{}")
}

func TestResponsesCodeInterpreterContinuation(t *testing.T) {
	var posts, gets atomic.Int32
	h := &fakeHost{dir: t.TempDir(), media: func(sdk.Resource) (sdk.MediaHandle, error) {
		return &fakeMedia{data: []byte("a,b\n1,2\n"), released: &atomic.Bool{}}, nil
	}}
	p := pluginForTest(t, h, nil, func(r *http.Request) (*http.Response, error) {
		if r.Method == "GET" {
			gets.Add(1)
			return generatedFileResponse(t, r), nil
		}
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			Tools []struct {
				Type      string
				Container struct{ Type string }
			}
			Store bool
		}
		if r.URL.Path != "/v1/responses" || json.Unmarshal(raw, &req) != nil || req.Store || !bytes.Contains(raw, []byte(`"type":"input_file"`)) ||
			len(req.Tools) != 2 || req.Tools[0].Type != codeInterpreterToolName || req.Tools[0].Container.Type != "auto" || bytes.Contains(raw, []byte("tool_choice")) {
			t.Error("unexpected hosted declaration or input", r.URL.Path)
		}
		if posts.Add(1) == 1 {
			// A tool continuation can refer back to the container. Its intermediate
			// message cannot authorize a download.
			return jsonResponse(`{"status":"completed","output":[` + codeItem + "," + artifactMessage("草稿", "cfile_draft") + `,{"type":"function_call","name":"get_weather","call_id":"wx","arguments":"{}"}]}`), nil
		}
		if !bytes.Contains(raw, []byte(codeItem)) || !bytes.Contains(raw, []byte(`"type":"function_call_output"`)) || gets.Load() != 0 {
			t.Error("lost original call or downloaded intermediate artifact")
		}
		final := artifactMessage("[SAY]\n已整理\n[下载](sandbox:/mnt/data/table.csv)", "cfile_2", "cfile_2", "cfile_1")
		return jsonResponse("data: " + `{"type":"response.output_item.done","output_index":0,"item":` + final + "}\n\ndata: " + `{"type":"response.completed","response":{"status":"completed","output":[` + final + "]}}\n\n"), nil
	})
	configureTest(t, p, func(f *configForm) {
		f.Models = append(f.Models, relayProfile())
		f.Groups = []groupSettings{{ID: "103", Profile: "relay", Tools: "code_interpreter,get_weather", AllowAttachments: true}}
	})
	msg := groupMessage(520, "整理附件")
	name := "source.csv"
	msg.Segments = append(msg.Segments, sdk.Segment{Kind: sdk.File, Resource: &sdk.Resource{Token: "fixture"}, Metadata: map[string]sdk.Scalar{"name": {String: &name}}})
	deliverTest(t, p, msg)
	r := terminalRun(t, p, "103", stableID("chat:group-103:520"))
	sent := h.messages()
	if r.Memory != "memory_committed" || posts.Load() != 2 || gets.Load() != 4 || r.Usage.Files != 2 || r.Usage.CodeCalls != 1 || r.Usage.Tools != 1 ||
		len(sent) != 3 || len(sent[0]) != 2 || sent[0][0].Kind != sdk.Reply || sent[0][1].Text != "已整理" {
		t.Fatal(r, sent, posts.Load(), gets.Load())
	}
	for i, id := range []string{"cfile_2", "cfile_1"} {
		parts := sent[i+1]
		if len(parts) != 1 || parts[0].Kind != sdk.File || parts[0].File.Name != "表格.csv" || string(parts[0].File.Bytes) != "raw-"+id+"\x00" || parts[0].File.URL != "" || parts[0].File.Path != "" {
			t.Fatal(parts)
		}
	}
	m, raw, err := p.readMemory(msg.Ref.Target)
	if err != nil || len(m.Entries) != 2 || m.Entries[1].Assistant != "已整理\n[已发送文件：表格.csv]\n[已发送文件：表格.csv]" {
		t.Fatal(m, err)
	}
	ledger, err := os.ReadFile(p.ledgerPath("103"))
	if err != nil {
		t.Fatal(err)
	}
	for _, private := range []string{"sandbox:", "cntr_task", "cfile_", "private-code", "private-log", "relay-secret"} {
		if bytes.Contains(raw, []byte(private)) || bytes.Contains(ledger, []byte(private)) {
			t.Fatal("private value persisted", private)
		}
	}
}

func TestResponsesCodeInterpreterEligibility(t *testing.T) {
	denied := newAssistant()
	deep := defaultConfig()
	if len(denied.deepSeekTools([]string{codeInterpreterToolName})) != 0 || toolPrompt(&deep, []string{codeInterpreterToolName}) != "" {
		t.Fatal("DeepSeek exposed Code Interpreter")
	}
	file := artifactMessage("[表格](sandbox:/mnt/data/a.csv)", "cfile_1")
	for _, tc := range []struct {
		items   string
		allowed bool
		want    string
	}{
		{codeItem, false, "unexpected_code_interpreter"},
		{strings.Replace(codeItem, "completed", "failed", 1), true, "code_interpreter_failed"},
		{file, true, "invalid_container_file"},
		{codeItem + "," + strings.Replace(file, "cntr_task", "cntr_other", 1), true, "invalid_container_file"},
		{codeItem + "," + strings.Replace(file, "final_answer", "commentary", 1) + "," + finalItem, true, ""},
		{codeItem + "," + strings.Replace(file, `"phase":"final_answer",`, "", 1) + "," + finalItem, true, ""},
		{codeItem + "," + strings.Replace(file, "container_file_citation", "file_path", 1), true, ""},
		{codeItem + "," + strings.Replace(file, "container_file_citation", "file_citation", 1), true, ""},
		{file, false, ""},
	} {
		var opts responseOptions
		if tc.allowed {
			opts.code = &responseCode{}
		}
		r, err := parseResponses(strings.NewReader(`{"status":"completed","output":[`+tc.items+"]}"), opts, &usage{})
		if tc.want != "" {
			if err == nil || err.Error() != tc.want {
				t.Fatal(tc, err)
			}
		} else if err != nil || opts.code != nil && len(opts.code.files) != 0 || strings.Contains(r.Content.historyText(), "sandbox:") {
			t.Fatal(tc, r, err)
		}
	}
}

func TestResponsesFileLinksAndProgress(t *testing.T) {
	public := "https://example.org/mnt/data/public.csv"
	content := answerContent{{Text: "[RENDER]\n[表格](sandbox:/mnt/data/test.csv)"}, {Text: "来源 " + public}, {Text: "另见 /mnt/data/result.csv"}}
	if got := cleanFileLinks(content, true).historyText(); got != "来源 "+public+"\n另见" {
		t.Fatal(got)
	}
	progress := streamProgress(func(string) { t.Error("private path in progress") })
	progress(0, json.RawMessage(strings.Replace(artifactMessage("[文件](sandbox:/mnt/data/x.csv)", "cfile_1"), "final_answer", "commentary", 1)))
}

func TestResponsesFileRevocationDuringDownload(t *testing.T) {
	h := &fakeHost{dir: t.TempDir()}
	started := make(chan struct{})
	p := pluginForTest(t, h, nil, func(r *http.Request) (*http.Response, error) {
		if r.Method == "POST" {
			return jsonResponse(`{"status":"completed","output":[` + codeItem + "," + artifactMessage("结果", "cfile_1") + "]}"), nil
		}
		if strings.HasSuffix(r.URL.Path, "/content") {
			close(started)
			<-r.Context().Done()
			return nil, r.Context().Err()
		}
		return generatedFileResponse(t, r), nil
	})
	configureTest(t, p, func(f *configForm) {
		f.Models = append(f.Models, relayProfile())
		f.Groups = []groupSettings{{ID: "103", Profile: "relay", Tools: codeInterpreterToolName}}
	})
	deliverTest(t, p, groupMessage(521, "生成表格"))
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("file download did not start")
	}
	configureTest(t, p, func(f *configForm) { f.Groups[0].Tools = "" })
	r := terminalRun(t, p, "103", stableID("chat:group-103:521"))
	if r.Status != "canceled" || len(h.messages()) != 0 || r.Memory == "memory_committed" {
		t.Fatal(r, h.messages())
	}
}

func TestScheduledResponsesCodeInterpreter(t *testing.T) {
	var posts, gets, sends atomic.Int32
	h := &fakeHost{dir: t.TempDir(), send: func(target sdk.Target) (sdk.SendResult, error) {
		if sends.Add(1) == 1 {
			return sdk.SendResult{}, &sdk.Error{Kind: sdk.Unavailable}
		}
		return sdk.SendResult{Ref: sdk.MessageRef{Target: target, ID: 22}, ConfirmedAt: time.Now()}, nil
	}}
	tr := func(r *http.Request) (*http.Response, error) {
		if r.Method == "GET" {
			gets.Add(1)
			return generatedFileResponse(t, r), nil
		}
		posts.Add(1)
		return jsonResponse(`{"status":"completed","output":[` + codeItem + "," + artifactMessage("[SAY]\n[表格](sandbox:/mnt/data/a.csv)", "cfile_1") + "]}"), nil
	}
	p, clock, s := newScheduleTest(t, h, tr, scheduleForm{Remaining: 1})
	configureTest(t, p, func(f *configForm) {
		f.Models = append(f.Models, relayProfile())
		f.Groups[0].Profile = "relay"
		f.Groups[0].Tools = codeInterpreterToolName
	})
	clock.advance(p, 60)
	until(t, func() bool { return pendingTry(p, s.ID, 1) })
	closeTestPlugin(t, p)
	p = pluginForTest(t, h, clock.now, tr)
	clock.advance(p, 30)
	until(t, func() bool { return stoppedPlan(p, s.ID) })
	sent := h.messages()
	if posts.Load() != 1 || gets.Load() != 2 || len(sent) != 2 || len(sent[0]) != 1 || len(sent[1]) != 1 || sent[0][0].Kind != sdk.File ||
		sent[1][0].Kind != sdk.File || !bytes.Equal(sent[0][0].File.Bytes, sent[1][0].File.Bytes) {
		t.Fatal(posts.Load(), gets.Load(), sent)
	}
}
