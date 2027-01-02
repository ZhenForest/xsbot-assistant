package main

import (
	"context"
	"io"
	"net/http"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"github.com/ZhenForest/xsbot-core/sdk"
)

func TestMentionParts(t *testing.T) {
	const literal = "@123 [提及 QQ 123] [AT all] [AT 0] [AT -1] [AT 01] [AT +1] [AT 9223372036854775808]"
	got := mentionParts(literal + "[AT 1][AT 9223372036854775807]！")
	want := []sdk.OutSegment{
		{Kind: sdk.Text, Text: literal},
		{Kind: sdk.Mention, UserID: 1},
		{Kind: sdk.Mention, UserID: 9223372036854775807},
		{Kind: sdk.Text, Text: "！"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatal(got)
	}
}

func TestDeepSeekChatMentions(t *testing.T) {
	const body = "[AT 333]请和[AT 444]一起去，@小明"
	h := &fakeHost{dir: t.TempDir()}
	clock := new(scheduleClock)
	p := pluginForTest(t, h, clock.now, func(req *http.Request) (*http.Response, error) {
		raw, _ := io.ReadAll(req.Body)
		if !strings.Contains(string(raw), "[AT QQ号]") {
			t.Error("missing mention instructions")
		}
		if strings.Contains(string(raw), "你正在主动查看群聊") {
			return modelText("[SAY]\n[AT 555]"), nil
		}
		return modelText("[SAY]\n" + body), nil
	})
	configureTest(t, p, func(f *configForm) {
		f.Models[0].ModelKey = "mock"
		f.Groups = []groupSettings{{ID: "103"}}
	})
	msg := groupMessage(31, "通知大家")
	deliverTest(t, p, msg)
	if m := waitHistory(t, p, 2); m.Entries[1].Assistant != body {
		t.Fatal(m.Entries)
	}
	deliverTest(t, p, ordinary(32, "还有人吗"))
	waitHistory(t, p, 3)
	clock.advance(p, 31*60)
	waitHistory(t, p, 4)
	want := [][]sdk.OutSegment{
		{
			{Kind: sdk.Reply, Ref: &msg.Ref},
			{Kind: sdk.Mention, UserID: 333}, {Kind: sdk.Text, Text: "请和"},
			{Kind: sdk.Mention, UserID: 444}, {Kind: sdk.Text, Text: "一起去，@小明"},
		},
		{{Kind: sdk.Mention, UserID: 555}},
	}
	if got := h.messages(); !reflect.DeepEqual(got, want) {
		t.Fatal(got)
	}
}

func TestRefusalMentionsStayPlain(t *testing.T) {
	var r pendingReply
	if err := r.setAnswer(answerContent{{Text: "无法通知 [AT 123]", plain: true}}); err != nil {
		t.Fatal(err)
	}
	got := newAssistant().answerParts(t.Context(), &task{}, groupSettings{}, &r)
	if len(got) != 1 || len(got[0]) != 1 || got[0][0].Kind != sdk.Text || got[0][0].Text != "无法通知 @123" {
		t.Fatal(got)
	}
}

func TestMentionsWithMedia(t *testing.T) {
	var r pendingReply
	if err := r.setAnswer(answerContent{
		{Text: "[AT 333]看图"}, {Image: []byte("png")}, {Text: "[AT 444]"},
		fileBlock("[AT 555].txt", "data"),
	}); err != nil {
		t.Fatal(err)
	}
	job := &task{ref: groupMessage(10, "").Ref}
	plan := newAssistant().answerParts(t.Context(), job, groupSettings{}, &r)
	if len(plan) != 2 || len(plan[0]) != 5 || plan[0][0].Kind != sdk.Reply ||
		plan[0][1].UserID != 333 || plan[0][2].Text != "看图" || plan[0][3].Kind != sdk.Image ||
		plan[0][4].UserID != 444 || len(plan[1]) != 1 || plan[1][0].File == nil || plan[1][0].File.Name != "[AT 555].txt" {
		t.Fatal(plan)
	}
}

func TestRenderedMentions(t *testing.T) {
	h := &fakeHost{render: func(_ context.Context, req sdk.RenderRequest) ([]byte, error) {
		if !strings.Contains(req.HTML, "请@123确认") || strings.Contains(req.HTML, "[AT ") {
			t.Fatal("wrong rendered mention")
		}
		return []byte("png"), nil
	}}
	p := &assistant{host: h}
	render := func() []sdk.OutSegment {
		return p.answerTextParts(t.Context(), &task{}, groupSettings{AllowRender: true}, "[RENDER]\n请[AT 123]确认")
	}
	if got := render(); len(got) != 2 || got[0].Kind != sdk.Mention || got[0].UserID != 123 || got[1].Kind != sdk.Image {
		t.Fatal(got)
	}
	h.render = func(context.Context, sdk.RenderRequest) ([]byte, error) { return nil, &sdk.Error{Kind: sdk.TooLarge} }
	if got := render(); len(got) != 3 || got[0].Text != "渲染失败\n请" || got[1].UserID != 123 || got[2].Text != "确认" {
		t.Fatal(got)
	}
}

func TestResponsesScheduledMentionRetry(t *testing.T) {
	h := &fakeHost{dir: t.TempDir()}
	var calls atomic.Int32
	h.send = func(target sdk.Target) (sdk.SendResult, error) {
		h.send = nil
		return sdk.SendResult{}, &sdk.Error{Kind: sdk.Unavailable}
	}
	p, clock, s := newScheduleTest(t, h, func(req *http.Request) (*http.Response, error) {
		calls.Add(1)
		raw, _ := io.ReadAll(req.Body)
		if !strings.Contains(string(raw), "[AT ") {
			t.Error("missing mention instructions")
		}
		return responseText("[SAY]\n[AT 123]早安"), nil
	}, scheduleForm{Remaining: 1})
	configureTest(t, p, func(f *configForm) {
		f.Models = append(f.Models, relayProfile())
		f.Groups[0].Profile = "relay"
	})
	clock.advance(p, 60)
	until(t, func() bool { return pendingTry(p, s.ID, 1) })
	clock.advance(p, 30)
	until(t, func() bool { return stoppedPlan(p, s.ID) })
	sent := h.messages()
	if calls.Load() != 1 || len(sent) != 2 || !reflect.DeepEqual(sent[0], sent[1]) ||
		len(sent[1]) != 2 || sent[1][0].Kind != sdk.Mention || sent[1][0].UserID != 123 || sent[1][1].Text != "早安" {
		t.Fatal(calls.Load(), sent)
	}
}
