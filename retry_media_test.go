package main

import (
	"bytes"
	"encoding/base64"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"github.com/ZhenForest/xsbot-core/sdk"
)

func TestImageScheduleRetry(t *testing.T) {
	picture, item := generatedFixture(t)
	for _, mode := range []string{"restart", "exhausted", "revoked", "corrupt", "unknown"} {
		t.Run(mode, func(t *testing.T) {
			var sends, models atomic.Int32
			h := &fakeHost{dir: t.TempDir(), send: func(target sdk.Target) (sdk.SendResult, error) {
				n := sends.Add(1)
				if n == 1 || mode == "exhausted" && n <= 4 {
					return sdk.SendResult{}, &sdk.Error{Kind: sdk.Unavailable}
				}
				if mode == "unknown" {
					return sdk.SendResult{}, &sdk.Error{Kind: sdk.Timeout}
				}
				return sdk.SendResult{Ref: sdk.MessageRef{Target: target, ID: int64(n)}, ConfirmedAt: time.Now().UTC()}, nil
			}}
			tr := func(r *http.Request) (*http.Response, error) {
				models.Add(1)
				data, _ := io.ReadAll(r.Body)
				if !bytes.Contains(data, []byte(`"type":"image_generation"`)) {
					t.Error("missing scheduled tool")
				}
				return jsonResponse(`{"status":"completed","output":[` + item + "," + strings.Replace(finalItem, "最终回答", "[SAY]\\n最终回答", 1) + "]}"), nil
			}
			p, clock, s := newScheduleTest(t, h, tr, scheduleForm{Remaining: 1})
			configureTest(t, p, func(f *configForm) {
				f.Models = append(f.Models, relayProfile())
				f.Groups[0].Profile = "relay"
				f.Groups[0].Tools = imageGenerationToolName
			})
			clock.advance(p, 60)
			until(t, func() bool { return pendingTry(p, s.ID, 1) })
			l, err := p.readLedger("103")
			if err != nil || len(l.Runs) != 1 || l.Runs[0].Pending == nil || l.Runs[0].Pending.MediaDigest == "" || l.Runs[0].Usage.Images != 1 {
				t.Fatal(l, err)
			}
			path := p.retryMediaPath(l.Runs[0].ID)
			if _, err := os.Stat(path); err != nil {
				t.Fatal(err)
			}
			raw, err := os.ReadFile(p.ledgerPath("103"))
			if err != nil || bytes.Contains(raw, []byte(base64.StdEncoding.EncodeToString(picture))) || bytes.Contains(raw, []byte("ig_private")) {
				t.Fatal("ledger contains image or provider state", err)
			}
			want := 2
			switch mode {
			case "restart":
				closeTestPlugin(t, p)
				orphan := p.retryMediaPath(newID())
				if err := os.WriteFile(orphan, []byte("orphan"), 0600); err != nil {
					t.Fatal(err)
				}
				p = pluginForTest(t, h, clock.now, tr)
				if _, err := os.Stat(orphan); !os.IsNotExist(err) {
					t.Fatal("orphaned retry retained", err)
				}
			case "revoked":
				configureTest(t, p, func(f *configForm) { f.Groups[0].Tools = "" })
				want = 1
			case "corrupt":
				if err := os.WriteFile(path, []byte("bad"), 0600); err != nil {
					t.Fatal(err)
				}
				want = 1
			case "exhausted":
				want = 5 // Four attempts and the failure notice.
				for n := 2; n <= 3; n++ {
					clock.advance(p, 30)
					until(t, func() bool { return pendingTry(p, s.ID, n) })
				}
			}
			clock.advance(p, 30)
			until(t, func() bool { return stoppedPlan(p, s.ID) })
			sent := h.messages()
			if models.Load() != 1 || len(sent) != want {
				t.Fatal("regeneration or delivery count", models.Load(), sent)
			}
			if files, err := os.ReadDir(filepath.Dir(path)); err != nil || len(files) != 0 {
				t.Fatal("stale retry media", files, err)
			}
			for i, parts := range sent {
				if i == 4 {
					continue
				}
				if len(parts) != 2 || parts[0].Kind != sdk.Image || !bytes.Equal(parts[0].Image.Bytes, picture) || parts[1].Text != "最终回答" {
					t.Fatal(parts)
				}
			}
			mem, _, err := p.readMemory(groupMessage(1, "").Ref.Target)
			if err != nil {
				t.Fatal(err)
			}
			if mode == "restart" {
				if len(mem.Entries) != 1 || mem.Entries[0].Assistant != "[已发送图片]\n最终回答" {
					t.Fatal(mem)
				}
			} else if len(mem.Entries) != 0 {
				t.Fatal("unconfirmed reply entered memory")
			}
		})
	}
}
