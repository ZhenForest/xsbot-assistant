package main

import (
	"bytes"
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

const progressItem = `{"type":"message","id":"msg_1","role":"assistant","phase":"commentary","status":"completed","content":[{"type":"output_text","text":"正在查找"}]}`
const finalItem = `{"type":"message","role":"assistant","phase":"final_answer","status":"completed","content":[{"type":"output_text","text":"最终回答"}]}`
const progressEvent = `data: {"type":"response.output_item.done","output_index":0,"item":` + progressItem + "}\n\n"
const completedBody = `{"status":"completed","output":[` + progressItem + "," + finalItem + "]}"
const completedEvent = `data: {"type":"response.completed","response":` + completedBody + "}\n\n"

var chatCompletedEvent = strings.ReplaceAll(completedEvent, "最终回答", "[SAY]\\n最终回答")

func TestResponsesStreamSuppressesChatProgress(t *testing.T) {
	reader, writer := io.Pipe()
	defer writer.Close()
	h := &fakeHost{dir: t.TempDir()}
	p := pluginForTest(t, h, nil, func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: reader}, nil
	})
	defer reader.Close()
	configureTest(t, p, func(f *configForm) {
		f.Models = append(f.Models, relayProfile())
		f.Groups = []groupSettings{{ID: "103", Profile: "relay"}}
	})
	msg := groupMessage(242, "question")
	deliverTest(t, p, msg)
	if _, err := io.WriteString(writer, progressEvent); err != nil {
		t.Fatal(err)
	}
	if len(h.messages()) != 0 {
		t.Fatal("chat progress leaked")
	}
	if m, _, err := p.readMemory(msg.Ref.Target); err != nil || len(m.Entries) != 1 || m.Entries[0].Kind != "incoming" {
		t.Fatal("progress committed", err)
	}
	if _, err := io.WriteString(writer, progressEvent+chatCompletedEvent); err != nil {
		t.Fatal(err)
	}
	run := terminalRun(t, p, "103", stableID("chat:group-103:242"))
	sent := h.messages()
	if run.Status != "sent" || run.Attempt != 1 || run.MessageID != "1" || len(sent) != 1 ||
		len(sent[0]) != 2 || sent[0][0].Ref.ID != 242 || sent[0][1].Text != "最终回答" {
		t.Fatal("progress or final delivery", run, sent)
	}
	m, raw, err := p.readMemory(msg.Ref.Target)
	if err != nil || len(m.Entries) != 2 || m.Entries[1].Assistant != "最终回答" || bytes.Contains(raw, []byte("正在查找")) {
		t.Fatal("progress persisted", err)
	}
}

func TestResponsesNoSnapshotProgress(t *testing.T) {
	for _, raw := range []string{completedBody, completedEvent,
		`data: {"type":"response.output_text.delta","delta":"ignore"}` + "\n\n" +
			`data: {"type":"response.output_item.done","output_index":1,"item":` + finalItem + "}\n\n" + completedEvent} {
		r, err := parseResponses(strings.NewReader(raw), responseOptions{progress: func(s string) { t.Error("unexpected progress", s) }}, &usage{})
		if text := r.finalText(100); err != nil || text != "最终回答" {
			t.Fatal(r, err)
		}
	}
	count := 0
	_, err := parseResponses(strings.NewReader(progressEvent), responseOptions{progress: func(string) { count++ }}, &usage{})
	if err == nil || count != 1 {
		t.Fatal("progress mistaken for completion", count, err)
	}
}

func TestResponsesScheduledProgressRetry(t *testing.T) {
	h := &fakeHost{dir: t.TempDir()}
	var calls, sends atomic.Int32
	h.send = func(target sdk.Target) (sdk.SendResult, error) {
		switch sends.Add(1) {
		case 1:
			return sdk.SendResult{}, &sdk.Error{Kind: sdk.Timeout}
		case 2:
			return sdk.SendResult{}, &sdk.Error{Kind: sdk.Unavailable}
		}
		return sdk.SendResult{Ref: sdk.MessageRef{Target: target, ID: 3}, ConfirmedAt: time.Now()}, nil
	}
	p, clock, s := newScheduleTest(t, h, func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		if calls.Load() == 1 {
			return jsonResponse(progressEvent + completedEvent), nil
		}
		return jsonResponse(progressEvent + chatCompletedEvent), nil
	}, scheduleForm{Remaining: 1})
	c := configureTest(t, p, func(f *configForm) {
		f.Models = append(f.Models, relayProfile())
		f.Groups[0].Profile = "relay"
	})
	if _, err := p.RunConfigurationAction(context.Background(), c.Revision, "test_connection", `{"profile":"relay"}`); err != nil || sends.Load() != 0 {
		t.Fatal("connection test leaked progress", err)
	}
	clock.advance(p, 60)
	until(t, func() bool { return pendingTry(p, s.ID, 1) })
	l, err := p.readLedger("103")
	data, _ := json.Marshal(l)
	if err != nil || bytes.Contains(data, []byte("正在查找")) || !bytes.Contains(data, []byte("最终回答")) {
		t.Fatal("incorrect retry state", err)
	}
	clock.advance(p, 30)
	until(t, func() bool { return stoppedPlan(p, s.ID) })
	sent := h.messages()
	if calls.Load() != 2 || len(sent) != 3 || len(sent[0]) != 1 || sent[0][0].Text != "正在查找" ||
		sent[1][0].Text != "最终回答" || sent[2][0].Text != "最终回答" {
		t.Fatal(calls.Load(), sent)
	}
	m, _, err := p.readMemory(groupMessage(1, "").Ref.Target)
	if err != nil || len(m.Entries) != 1 || m.Entries[0].Assistant != "最终回答" {
		t.Fatal("scheduled memory", err)
	}
}

func TestResponsesOutputSemantics(t *testing.T) {
	parse := func(items string) (responseReply, error) {
		return parseResponses(strings.NewReader(`{"status":"completed","output":[`+items+`]}`), responseOptions{}, &usage{})
	}
	for _, item := range []string{
		strings.Replace(finalItem, "completed", "incomplete", 1),
		strings.Replace(finalItem, "final_answer", "unknown", 1),
		strings.Replace(finalItem, "output_text", "unknown", 1),
		`{"type":"image_generation_call","status":"completed","result":"wrong"}`,
		`{"type":"shell_call"}`,
	} {
		if _, err := parse(item); err == nil {
			t.Error("accepted", item)
		}
	}
	legacy := `{"type":"message","role":"assistant","content":[{"type":"output_text","text":"旧格式"}]}`
	r, err := parse(legacy + "," + finalItem)
	if text := r.finalText(100); err != nil || text != "最终回答" {
		t.Fatal(r, err)
	}
	r, err = parse(progressItem + "," + legacy + "," + legacy)
	if text := r.finalText(100); err != nil || text != "旧格式\n旧格式" {
		t.Fatal(r, err)
	}
	r, err = parse(progressItem)
	if err != nil || len(r.Content) != 0 {
		t.Fatal("commentary became final", r, err)
	}
	r, err = parse(`{"type":"message","role":"assistant","content":[{"type":"refusal","refusal":"无法回答"}]}`)
	if err != nil || r.finalText(100) != "" || !r.Refused || r.Content.historyText() != "无法回答" {
		t.Fatal(r, err)
	}
	r, err = parse(`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"[RENDER]\n甲😀乙","annotations":[{"type":"url_citation","end_index":11,"url":"https://example.org/x"},{"type":"file_citation","filename":"a.pdf","index":12,"file_id":"private-id"}]}]}`)
	var pending pendingReply
	if err != nil || pending.setAnswer(r.Content) != nil || pending.Entry.Assistant != "[RENDER]\n甲😀乙 【a.pdf】" {
		t.Fatal(pending.Entry.Assistant, err)
	}
}

func TestResponsesEnvelopeErrors(t *testing.T) {
	for reason, want := range map[string]string{"content_filter": "content_filter", "max_output_tokens": "output_or_context_limit", "other": "response_incomplete"} {
		body := fmt.Sprintf(`{"status":"incomplete","incomplete_details":{"reason":%q}}`, reason)
		for _, raw := range []string{body, `data: {"type":"response.incomplete","response":` + body + "}\n\n"} {
			if _, err := completedEnvelope(strings.NewReader(raw), responseOptions{}); err == nil || err.Error() != want {
				t.Error(raw, err)
			}
		}
	}
	for raw, want := range map[string]string{
		"data: [DONE]\n\n":                                     "response_interrupted",
		`data: {"type":"response.failed"}`:                     "generation_failed",
		`data: {"type":"error"}`:                               "generation_failed",
		`{"status":"completed","error":{"message":"private"}}`: "generation_failed",
		"data: {bad}\n\n":                                      "response_invalid",
	} {
		if _, err := completedEnvelope(strings.NewReader(raw), responseOptions{}); err == nil || err.Error() != want {
			t.Error(raw, err)
		}
	}
	raw := ": keepalive\r\n\r\nevent: response.completed\r\ndata: {\r\ndata: \"response\":" + completedBody + "}\r\n\r\n"
	if res, err := completedEnvelope(strings.NewReader(raw), responseOptions{}); err != nil || len(res.Output) != 2 {
		t.Fatal(err)
	}
	over := strings.Repeat("x", responseEnvelopeLimit)
	for _, prefix := range []string{"{", ": "} {
		if _, err := completedEnvelope(io.MultiReader(strings.NewReader(prefix), strings.NewReader(over)), responseOptions{}); err == nil || err.Error() != "response_too_large" {
			t.Fatal("size limit", err)
		}
	}
}

func TestResponsesProgressOnlyCompletedCommentary(t *testing.T) {
	var got []string
	send := func(s string) { got = append(got, s) }
	events := strings.Replace(progressEvent, "completed", "in_progress", 1) +
		strings.Replace(progressEvent, "assistant", "user", 1) +
		strings.Replace(progressEvent, "commentary", "final_answer", 1) +
		strings.Replace(progressEvent, `"output_index":0,`, "", 1) +
		progressEvent + progressEvent +
		strings.NewReplacer(`"output_index":0`, `"output_index":2`, "msg_1", "msg_2", "正在查找", "查到了").Replace(progressEvent)
	if _, err := parseResponses(strings.NewReader(events+completedEvent), responseOptions{progress: send}, &usage{}); err != nil || strings.Join(got, ",") != "正在查找,查到了" {
		t.Fatal(got, err)
	}
}

func TestResponsesMultipleCallsKeepItemOrder(t *testing.T) {
	const output = `[` + progressItem + `,{"type":"reasoning","encrypted_content":"opaque"},{"type":"function_call","id":"fc_1","call_id":"first","name":"get_weather","arguments":"{}"},{"type":"function_call","id":"fc_2","call_id":"second","name":"get_weather","arguments":"{}"}]`
	reply, err := parseResponses(strings.NewReader(`{"status":"completed","output":`+output+`}`), responseOptions{}, &usage{})
	if err != nil || len(reply.Calls) != 2 || len(reply.Content) != 0 {
		t.Fatal(reply, err)
	}
	var input responseInput
	input.continueWith(reply, []string{"晴", "雨"})
	if len(input.items) != 6 {
		t.Fatal(input.items)
	}
	raw, err := json.Marshal(input.items[:4])
	if err != nil || string(raw) != output {
		t.Fatal("output items changed", string(raw), err)
	}
	for i, id := range []string{"first", "second"} {
		result := input.items[4+i].(map[string]string)
		if result["type"] != "function_call_output" || result["call_id"] != id || result["output"] != []string{"晴", "雨"}[i] {
			t.Fatalf("wrong result at index %d: %v", i, result)
		}
	}
}
