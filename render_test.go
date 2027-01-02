package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"github.com/ZhenForest/xsbot-core/sdk"
)

func TestRenderAnswer(t *testing.T) {
	const body = "## 标题\n\n$E=mc^2$\n\n</script><script>bad()</script>"
	const marked = "[RENDER]\r\n" + body
	for _, tc := range []struct {
		name, answer                   string
		enabled, render, fail, unknown bool
		text                           string
	}{
		{name: "plain", answer: body, enabled: true, text: body},
		{name: "only first line", answer: "hello\n[RENDER]", enabled: true, text: "hello\n[RENDER]"},
		{name: "inline", answer: "[RENDER] hello", enabled: true, text: "[RENDER] hello"},
		{name: "disabled", answer: marked, text: body},
		{name: "image", answer: marked, enabled: true, render: true},
		{name: "empty marker", answer: "[RENDER]", enabled: true, text: "渲染失败"},
		{name: "too tall", answer: marked, enabled: true, render: true, fail: true, text: "渲染失败\n" + body},
		{name: "send uncertain", answer: marked, enabled: true, render: true, unknown: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var renders atomic.Int32
			h := &fakeHost{dir: t.TempDir()}
			h.render = func(ctx context.Context, req sdk.RenderRequest) ([]byte, error) {
				renders.Add(1)
				if req.Width != 540 || req.Scale != 2 || strings.Contains(req.HTML, "</script><script>bad()") || strings.Contains(req.HTML, renderMarker) || !strings.Contains(req.HTML, "标题") {
					t.Error("incorrect render input")
				}
				for _, name := range []string{"reply.css", "reply.js", "markdown-it.js", "katex.js", "katex.css", "markdown-it-katex.js", "highlight.js", "highlight.css", "fonts/KaTeX_Main-Regular.woff2"} {
					if len(req.Assets[name]) == 0 {
						t.Errorf("missing %s", name)
					}
				}
				if tc.fail {
					return nil, &sdk.Error{Kind: sdk.TooLarge}
				}
				return []byte("image"), nil
			}
			if tc.unknown {
				h.send = func(sdk.Target) (sdk.SendResult, error) { return sdk.SendResult{}, &sdk.Error{Kind: sdk.Timeout} }
			}
			p := pluginForTest(t, h, nil, func(r *http.Request) (*http.Response, error) {
				b, _ := io.ReadAll(r.Body)
				if bytes.Contains(b, []byte(renderMarker)) != tc.enabled {
					t.Error("permission not reflected in prompt")
				}
				return modelText("[SAY]\n" + tc.answer), nil
			})
			configureTest(t, p, func(f *configForm) {
				f.Models[0].ModelKey = "mock"
				f.Models[0].Vision = false
				f.Groups = []groupSettings{{ID: "103", AllowRender: tc.enabled}}
			})
			msg := groupMessage(21, "question")
			deliverTest(t, p, msg)
			run := terminalRun(t, p, "103", stableID("chat:group-103:21"))
			if (renders.Load() == 1) != tc.render || renders.Load() > 1 || run.Usage.Model != 1 || run.Usage.Tools != 0 {
				t.Fatalf("calls %d, run %#v", renders.Load(), run)
			}
			sent := h.messages()
			if tc.answer == renderMarker {
				if len(sent) != 0 || run.Reason != "decision:invalid_decision" {
					t.Fatal("empty rendered answer sent", sent, run)
				}
				return
			}
			if len(sent) != 1 || len(sent[0]) != 2 || sent[0][0].Kind != sdk.Reply || sent[0][0].Ref.ID != 21 {
				t.Fatal("expected one quoted answer", sent)
			}
			part := sent[0][1]
			if tc.text != "" {
				if part.Kind != sdk.Text || part.Text != tc.text {
					t.Fatalf("unexpected text %#v", part)
				}
			} else if part.Kind != sdk.Image || part.Image == nil || string(part.Image.Bytes) != "image" {
				t.Fatal("image missing")
			}
			m, _, err := p.readMemory(msg.Ref.Target)
			if err != nil {
				t.Fatal(err)
			}
			if tc.unknown {
				if run.Status != "send_unknown" || len(m.Entries) != 1 || m.Entries[0].Kind != "incoming" {
					t.Fatal("uncertain delivery persisted")
				}
			} else if run.Status != "sent" || len(m.Entries) != 2 || m.Entries[1].Assistant != tc.answer {
				t.Fatalf("raw answer not preserved: %#v", m.Entries)
			}
		})
	}
}

func TestScheduledRender(t *testing.T) {
	slot := time.Date(2026, 11, 24, 0, 5, 0, 0, time.UTC)
	var now atomic.Int64
	now.Store(slot.Add(-time.Minute).UnixNano())
	h := &fakeHost{dir: t.TempDir(), render: func(context.Context, sdk.RenderRequest) ([]byte, error) { return []byte("pic"), nil }}
	p := pluginForTest(t, h, func() time.Time { return time.Unix(0, now.Load()).UTC() }, func(*http.Request) (*http.Response, error) { return modelText("[SAY]\n[RENDER]\n# 早安"), nil })
	c := configureTest(t, p, func(f *configForm) {
		f.Models[0].ModelKey = "mock"
		f.Groups = []groupSettings{{ID: "103", AllowRender: true}}
		f.Schedules = []scheduleForm{{Enabled: true, Time: "08:05", Group: "103", Prompt: "早安"}}
	})
	now.Store(slot.UnixNano())
	select {
	case p.wake <- struct{}{}:
	default:
	}
	r := terminalRun(t, p, "103", stableID("scheduled:"+c.Schedules[0].ID+":"+slot.Format(time.RFC3339)))
	if sent := h.messages(); r.Status != "sent" || len(sent) != 1 || len(sent[0]) != 1 || sent[0][0].Kind != sdk.Image {
		t.Fatal("scheduled output", r, sent)
	}
}

func TestRevokeRenderDuringCapture(t *testing.T) {
	started := make(chan struct{})
	h := &fakeHost{dir: t.TempDir(), render: func(ctx context.Context, _ sdk.RenderRequest) ([]byte, error) {
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	}}
	p := pluginForTest(t, h, nil, func(*http.Request) (*http.Response, error) { return modelText("[SAY]\n[RENDER]\nprivate"), nil })
	configureTest(t, p, func(f *configForm) {
		f.Models[0].ModelKey = "mock"
		f.Groups = []groupSettings{{ID: "103", AllowRender: true}}
	})
	deliverTest(t, p, groupMessage(22, "question"))
	select {
	case <-started:
	case <-time.After(4 * time.Second):
		t.Fatal("no capture")
	}
	configureTest(t, p, func(f *configForm) { f.Groups[0].AllowRender = false })
	if run := terminalRun(t, p, "103", stableID("chat:group-103:22")); run.Status != "canceled" || len(h.messages()) > 0 {
		t.Fatal("revoked render published", run)
	}
}
