package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"github.com/ZhenForest/xsbot-core/sdk"
)

func ordinary(id int64, text string) sdk.Message {
	m := groupMessage(id, text)
	m.WasAtBot = false
	m.BotID = sdk.Optional[int64]{State: sdk.Present, Value: 202}
	return m
}

func waitHistory(t *testing.T, p *assistant, n int) memoryFile {
	t.Helper()
	var m memoryFile
	until(t, func() bool {
		p.stateMu.Lock()
		defer p.stateMu.Unlock()
		var err error
		m, _, err = p.readMemory(groupMessage(1, "").Ref.Target)
		if err != nil {
			t.Fatal(err)
		}
		return len(m.Entries) >= n
	})
	return m
}

func TestHistoryImageExpiryAcrossTriggers(t *testing.T) {
	now := time.Unix(1000, 0)
	p := &assistant{now: func() time.Time { return now }, images: make(map[imageKey]uploadedImage)}
	g := groupSettings{ID: "103", Tools: longTermMemoryToolName + "," + scheduleToolName, AllowAttachments: true}
	history := memoryFile{Version: 2, Summary: "摘要", Entries: []memoryEntry{
		{Kind: "incoming", MessageID: "1", Seq: 1, User: []memoryPart{{Type: "text", Text: "照片"}, {Type: "image", Mark: "photo"}}},
	}}
	cfg := defaultConfig()
	for _, profile := range []modelProfile{cfg.modelProfile, relayProfile()} {
		cfg.modelProfile = profile
		expires := now.Add(imageTTL)
		p.cacheImage(imageKey{g.ID, "photo"}, uploadedImage{Value: "cached-photo", Expires: expires, Provider: imageProvider(profile)})
		for _, want := range []string{"cached-photo", "[历史图片不可用]"} {
			var prefix string
			for _, trigger := range []string{"mention", "reply", "proactive", "scheduled"} {
				job := &task{config: &cfg, run: runRecord{Group: g.ID, Trigger: trigger}}
				if trigger == "scheduled" {
					job.run.Trigger, job.run.ScheduleID = "", "plan"
				}
				c := chatConversation(job, g, history, []memoryPart{{Type: "text", Text: "本轮"}})
				// Compare the serialized system, summary and first historical message.
				var items any
				if profile.Protocol == "responses" {
					items = p.responsesInput(job, c).items[:3]
				} else {
					items = p.deepSeekMessages(job, c)[:3]
				}
				raw, err := json.Marshal(items)
				if err != nil || !strings.Contains(string(raw), want) || prefix != "" && prefix != string(raw) {
					t.Fatalf("%s %s: expected shared prefix with %q, got %s (%v)", profile.Protocol, trigger, want, raw, err)
				}
				prefix = string(raw)
			}
			now = expires
		}
	}
}

func TestInterruptedSilentDecision(t *testing.T) {
	p := pluginForTest(t, &fakeHost{dir: t.TempDir()}, nil, nil)
	closeTestPlugin(t, p)
	target, _ := groupTarget("103")
	now := time.Now().UTC()
	m := memoryFile{Version: 2, Revision: newID(), Entries: []memoryEntry{{ID: newID(), Kind: "silent", At: now}}}
	if err := p.writeMemory(target, m, nil); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ id, status, memory string }{
		{m.Entries[0].ID, "silent", "memory_committed"},
		{newID(), "failed", "memory_failed"},
	} {
		r := runRecord{ID: tc.id, Group: "103", Origin: "chat", Created: now, Status: "running", Decision: "pass", Memory: "memory_pending"}
		if err := p.putRun(r); err != nil {
			t.Fatal(err)
		}
		p.recoverTaskPanic(&task{target: target, run: r})
		got := terminalRun(t, p, r.Group, r.ID)
		if got.Status != tc.status || got.Memory != tc.memory {
			t.Fatal(got)
		}
	}
}

func TestDispatchSkipsBusyGroup(t *testing.T) {
	h := &fakeHost{dir: t.TempDir()}
	release := make(chan struct{}, 1)
	defer close(release)
	h.send = func(target sdk.Target) (sdk.SendResult, error) {
		id := int64(len(h.messages()))
		if id == 1 {
			<-release
		}
		return sdk.SendResult{Ref: sdk.MessageRef{Target: target, ID: id}, ConfirmedAt: time.Now()}, nil
	}
	p := pluginForTest(t, h, nil, func(*http.Request) (*http.Response, error) {
		return modelText("[SAY]\nok"), nil
	})
	configureTest(t, p, func(f *configForm) {
		f.Models[0].ModelKey = "test"
		f.Groups = []groupSettings{{ID: "103"}, {ID: "104"}}
	})
	deliverTest(t, p, groupMessage(1, "first"))
	until(t, func() bool { return len(h.messages()) == 1 })
	deliverTest(t, p, groupMessage(2, "same group"))
	waitHistory(t, p, 2)
	other := groupMessage(3, "other group")
	other.Ref.Target.ID = 104
	deliverTest(t, p, other)
	until(t, func() bool { return len(h.messages()) >= 2 })
	if sent := h.messages(); len(sent) != 2 || sent[1][0].Ref == nil || *sent[1][0].Ref != other.Ref {
		t.Fatal("expected the other group to proceed while the first send is blocked")
	}
	release <- struct{}{}
	until(t, func() bool { return len(h.messages()) == 3 })
	if ref := h.messages()[2][0].Ref; ref == nil || ref.ID != 2 {
		t.Fatal("second message did not resume in order")
	}
}

func TestOrdinaryInboxAndRestart(t *testing.T) {
	h := &fakeHost{dir: t.TempDir()}
	var calls, downloads atomic.Int32
	h.media = func(sdk.Resource) (sdk.MediaHandle, error) {
		downloads.Add(1)
		return nil, errors.New("unexpected media")
	}
	clock := new(scheduleClock)
	tr := func(req *http.Request) (*http.Response, error) {
		calls.Add(1)
		b, _ := io.ReadAll(req.Body)
		if !strings.Contains(string(b), "你正在主动查看群聊") || !strings.Contains(string(b), "[图片][文件]") || strings.Contains(string(b), "never-save-token") {
			t.Errorf("wrong proactive input %s", b)
		}
		return modelText("[PASS]\n他们正聊得开心。"), nil
	}
	p := pluginForTest(t, h, clock.now, tr)
	configureTest(t, p, func(f *configForm) {
		f.Models[0].ModelKey = "test"
		f.Groups = []groupSettings{{ID: "103", AllowAttachments: true}}
	})
	for i := 1; i <= 100; i++ {
		m := ordinary(int64(i), fmt.Sprintf("第%d条", i))
		if i == 2 {
			m.Segments = append(m.Segments, sdk.Segment{Kind: sdk.Image, Resource: &sdk.Resource{Token: "never-save-token"}}, sdk.Segment{Kind: sdk.File})
		}
		deliverTest(t, p, m)
	}
	deliverTest(t, p, ordinary(1, "duplicate"))
	closeTestPlugin(t, p)
	m, raw, err := p.readMemory(ordinary(1, "").Ref.Target)
	if err != nil || len(m.Entries) != 100 || m.Latest != 100 || m.Seen != 0 || calls.Load() != 0 || downloads.Load() != 0 || strings.Contains(string(raw), "never-save-token") {
		t.Fatal(err, len(m.Entries), calls.Load(), downloads.Load())
	}
	for i, e := range m.Entries {
		if e.Seq != uint64(i+1) || e.MessageID != decimal(int64(i+1)) {
			t.Fatal(i, e)
		}
	}
	p = pluginForTest(t, h, clock.now, tr)
	clock.advance(p, 31*60)
	m = waitHistory(t, p, 101)
	if m.Seen != 100 || m.Entries[100].Kind != "silent" || m.Entries[100].Reason != "他们正聊得开心。" {
		t.Fatal(m.Seen, m.Entries[100])
	}
	until(t, func() bool { p.mu.Lock(); defer p.mu.Unlock(); return len(p.activeByGroup) == 0 })
	clock.advance(p, 31*60)
	p.tickViews()
	closeTestPlugin(t, p)
	_, raw, _ = p.readMemory(ordinary(1, "").Ref.Target)
	if calls.Load() != 1 || downloads.Load() != 0 || len(h.messages()) != 0 || strings.Contains(string(raw), "主动查看群聊") {
		t.Fatal("empty poll or internal instruction leaked", calls.Load())
	}
}

func TestProactiveViewRendersWithoutQuote(t *testing.T) {
	first := ordinary(-73, "早上好")
	h := &fakeHost{dir: t.TempDir()}
	h.render = func(_ context.Context, r sdk.RenderRequest) ([]byte, error) {
		if strings.Contains(r.HTML, "[SAY") || strings.Contains(r.HTML, "[RENDER]") || !strings.Contains(r.HTML, "$x^2$") || !strings.Contains(r.HTML, "# 标题") {
			t.Error("wrong rendered markup")
		}
		return []byte("ok"), nil
	}
	clock := new(scheduleClock)
	reading, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	p := pluginForTest(t, h, clock.now, func(req *http.Request) (*http.Response, error) {
		b, _ := io.ReadAll(req.Body)
		switch calls.Add(1) {
		case 1:
			if strings.Count(string(b), "早上好") != 1 || strings.Contains(string(b), "[消息 ") {
				t.Errorf("missing unnumbered history %s", b)
			}
			close(reading)
			select {
			case <-release:
			case <-req.Context().Done():
				return nil, req.Context().Err()
			}
			return modelText("[SAY]\n[RENDER]\n# 标题\n$x^2$"), nil
		case 2:
			if !strings.Contains(string(b), "后来消息") || !strings.Contains(string(b), "我已发言") {
				t.Error("missing follow up", string(b))
			}
			return modelText("[PASS]"), nil
		default:
			t.Error("extra request")
			return nil, errors.New("extra")
		}
	})
	configureTest(t, p, func(f *configForm) {
		f.Models[0].ModelKey = "test"
		f.Groups = []groupSettings{{ID: "103", AllowRender: true}}
	})
	deliverTest(t, p, first)
	waitHistory(t, p, 1)
	clock.advance(p, 31*60)
	select {
	case <-reading:
	case <-time.After(3 * time.Second):
		t.Fatal("no proactive view")
	}
	deliverTest(t, p, ordinary(-74, "后来消息"))
	waitHistory(t, p, 2)
	close(release)
	m := waitHistory(t, p, 3)
	if m.Seen != 1 || m.Latest != 2 || m.Entries[2].ReplyTo != "" || m.Entries[2].Author != "202" {
		t.Fatal(m)
	}
	sent := h.messages()
	if len(sent) != 1 || len(sent[0]) != 1 || sent[0][0].Kind != sdk.Image {
		t.Fatal(sent)
	}
	clock.advance(p, 5*60)
	m = waitHistory(t, p, 4)
	if m.Seen != 2 || calls.Load() != 2 || len(h.messages()) != 1 {
		t.Fatal(m)
	}
}

func TestMentionAndReplyTriggerOnce(t *testing.T) {
	h := &fakeHost{dir: t.TempDir()}
	var calls atomic.Int32
	p := pluginForTest(t, h, nil, func(req *http.Request) (*http.Response, error) {
		b, _ := io.ReadAll(req.Body)
		if calls.Add(1) == 1 {
			return modelText("[SAY]\n收到"), nil
		}
		if strings.Contains(string(b), "主动查看群聊") {
			t.Error("treated direct as proactive")
		}
		return modelText("[PASS]\n无需重复"), nil
	})
	configureTest(t, p, func(f *configForm) { f.Models[0].ModelKey = "test"; f.Groups = []groupSettings{{ID: "103"}} })
	msg := ordinary(-1, "")
	msg.WasAtBot = true
	deliverTest(t, p, msg)
	terminalRun(t, p, "103", stableID("chat:group-103:-1"))
	ref := sdk.MessageRef{Target: msg.Ref.Target, ID: 1}
	for i := int64(2); i <= 5; i++ {
		m := ordinary(-i, "回复")
		q := &sdk.Message{Sender: sdk.Sender{ID: 202}, Ref: ref}
		if i == 3 {
			m.WasAtBot = true
		}
		if i == 4 {
			q = nil
		}
		if i == 5 {
			q.Sender.ID = 90
		}
		m.Segments = append(m.Segments, sdk.Segment{Kind: sdk.Reply, Ref: &ref, Quoted: q})
		deliverTest(t, p, m)
		if i < 5 {
			r := terminalRun(t, p, "103", stableID("chat:group-103:"+decimal(-i)))
			if r.Status != "silent" || r.Decision != "pass" {
				t.Fatal(r)
			}
		}
	}
	m := waitHistory(t, p, 9)
	if calls.Load() != 4 || len(h.messages()) != 1 || m.Latest != 5 || m.Seen != 4 {
		t.Fatal(calls.Load(), m)
	}
}

func TestProgressThenPassAndBadDecision(t *testing.T) {
	h := &fakeHost{dir: t.TempDir()}
	var calls atomic.Int32
	p := pluginForTest(t, h, nil, func(*http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			return jsonResponse(progressEvent + strings.ReplaceAll(completedEvent, "最终回答", "[PASS]\\n没有补充")), nil
		}
		return responseText("[SAY 1]\n不能指定引用"), nil
	})
	configureTest(t, p, func(f *configForm) {
		f.Models = append(f.Models, relayProfile())
		f.Groups = []groupSettings{{ID: "103", Profile: "relay"}}
	})
	if r := webTurn(t, p, 11); r.Status != "silent" {
		t.Fatal(r)
	}
	if r := webTurn(t, p, 12); r.Status != "failed" {
		t.Fatal(r)
	}
	m := waitHistory(t, p, 3)
	if len(h.messages()) != 0 || m.Seen != 1 || m.Latest != 2 || m.Entries[1].Reason != "没有补充" {
		t.Fatal(m, h.messages())
	}
}

func TestDueViewYieldsToMentions(t *testing.T) {
	clock := new(scheduleClock)
	h := &fakeHost{dir: t.TempDir()}
	var calls atomic.Int32
	p := pluginForTest(t, h, clock.now, func(req *http.Request) (*http.Response, error) {
		calls.Add(1)
		b, _ := io.ReadAll(req.Body)
		if strings.Contains(string(b), "你正在主动查看群聊") || strings.Count(string(b), "本次找你的消息") != 1 {
			t.Errorf("expected one direct prompt: %s", b)
		}
		return modelText("[PASS]\n知道了"), nil
	})
	configureTest(t, p, func(f *configForm) {
		f.Models[0].ModelKey = "test"
		f.Groups = []groupSettings{{ID: "103", viewSettings: viewSettings{2, 2, 1, 1, 5}}, {ID: "104", viewSettings: viewSettings{20, 20, 1, 1, 5}}}
	})
	deliverTest(t, p, ordinary(1, "普通来信"))
	waitHistory(t, p, 1)
	// Both the scheduler and the writer must observe the same ready queue.
	p.stateMu.Lock()
	clock.advance(p, 120)
	a := p.Deliver(groupMessage(2, "第一个问题"))
	b := p.Deliver(groupMessage(3, "第二个问题"))
	p.stateMu.Unlock()
	if !a.Accepted || !b.Accepted {
		t.Fatal(a, b)
	}
	for _, id := range []string{"2", "3"} {
		r := terminalRun(t, p, "103", stableID("chat:group-103:"+id))
		if r.Status != "silent" || r.Trigger != "mention" {
			t.Fatal(r)
		}
	}
	p.tickViews()
	p.mu.Lock()
	first, second := *p.views["103"], *p.views["104"]
	p.mu.Unlock()
	if first.active || first.deadline.Sub(clock.now()) != 2*time.Minute || second.deadline.Sub(clock.now()) != 18*time.Minute || calls.Load() != 2 || len(h.messages()) != 0 {
		t.Fatal(first, second, calls.Load())
	}
}

func TestPartialDecisionConfirmation(t *testing.T) {
	h := &fakeHost{dir: t.TempDir()}
	h.send = func(target sdk.Target) (sdk.SendResult, error) {
		if len(h.messages()) == 1 {
			return sdk.SendResult{Ref: sdk.MessageRef{Target: target, ID: 10}, ConfirmedAt: time.Now()}, nil
		}
		return sdk.SendResult{}, &sdk.Error{Kind: sdk.Unavailable}
	}
	p := pluginForTest(t, h, nil, nil)
	c := configureTest(t, p, func(f *configForm) { f.Groups = []groupSettings{{ID: "103"}} })
	deliverTest(t, p, ordinary(17, "question"))
	m := waitHistory(t, p, 1)
	job, r := fileTask(t, p, c, answerContent{{Text: "正文"}, fileBlock("附件.txt", "data")})
	job.run.Trigger, job.run.Decision = "mention", "say"
	p.deliverAnswer(t.Context(), job, c.Groups[0], m, r)
	run := terminalRun(t, p, "103", job.run.ID)
	got := waitHistory(t, p, 2)
	if run.Status != "send_unavailable" || run.confirmedCount() != 1 || got.Entries[1].Assistant != "正文" || got.Entries[1].MessageID != "10" {
		t.Fatal(run, got)
	}
}

func TestSilenceCommitsSummaryAndKeepsReasonPrivate(t *testing.T) {
	h := &fakeHost{dir: t.TempDir()}
	var summaries atomic.Int32
	p := pluginForTest(t, h, nil, func(req *http.Request) (*http.Response, error) {
		raw, _ := io.ReadAll(req.Body)
		if strings.Contains(string(raw), "请总结以上") {
			summaries.Add(1)
			if !strings.Contains(string(raw), "我未发言") || !strings.Contains(string(raw), "理由只供自己") || strings.Contains(string(raw), "本次找你的消息") {
				t.Error("incorrect summary input", string(raw))
			}
			return modelText("旧消息摘要"), nil
		}
		return modelText("[PASS]\n理由只供自己"), nil
	})
	configureTest(t, p, func(f *configForm) {
		f.MaxRounds, f.KeepRounds = 2, 1
		f.Models[0].ModelKey = "test"
		f.Groups = []groupSettings{{ID: "103"}}
	})
	for id := int64(1); id <= 3; id++ {
		if r := webTurn(t, p, id); r.Status != "silent" {
			t.Fatal(r)
		}
	}
	got := waitHistory(t, p, 4)
	if summaries.Load() != 1 || len(h.messages()) != 0 || got.Summary != "旧消息摘要" || got.Seen != 3 || got.Entries[0].Seq != 2 {
		t.Fatal(got)
	}
}
