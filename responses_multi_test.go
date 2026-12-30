package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"github.com/ZhenForest/xsbot-core/sdk"
)

// Quoted and current files of one QQ turn must reach the relay as a single
// /responses request, in order, as inline input_file parts.
func TestResponsesMultipleFilesInOneRequest(t *testing.T) {
	files := []struct{ name, mime, body string }{
		{"script.py", "text/x-python", "print('one')\n"},
		{"ledger.iif", "text/x-iif", "!TRNS\tDATE\tAMOUNT\n"},
		{"memo.rtf", "application/rtf", "{\\rtf1\\ansi memo}\n"},
		{"rows.tsv", "text/tsv", "a\tb\n1\t2\n"},
	}
	bodies := map[string]string{}
	for _, f := range files {
		bodies[f.name] = f.body
	}
	segment := func(name string) sdk.Segment {
		label := name
		return sdk.Segment{Kind: sdk.File, Resource: &sdk.Resource{Token: name},
			Metadata: map[string]sdk.Scalar{"name": {String: &label}}}
	}
	message := func(id int64, text string) sdk.Message {
		m := groupMessage(id, text)
		m.Segments = append(m.Segments, sdk.Segment{Kind: sdk.Reply, QuoteStatus: sdk.QuoteReady, Quoted: &sdk.Message{
			Sender:   sdk.Sender{ID: 99},
			Segments: []sdk.Segment{segment(files[0].name), segment(files[1].name)},
		}})
		return m
	}
	var acquired, requests atomic.Int32
	h := &fakeHost{dir: t.TempDir(), media: func(r sdk.Resource) (sdk.MediaHandle, error) {
		body, ok := bodies[r.Token]
		if !ok {
			t.Errorf("unexpected media token %q", r.Token)
			return nil, &sdk.Error{Kind: sdk.Expired}
		}
		acquired.Add(1)
		return &fakeMedia{data: []byte(body), released: &atomic.Bool{}}, nil
	}}
	p := pluginForTest(t, h, nil, func(r *http.Request) (*http.Response, error) {
		body, _ := io.ReadAll(r.Body)
		if n := requests.Add(1); n != 1 || r.URL.Path != "/v1/responses" || bytes.Contains(body, []byte(`"file_id"`)) {
			t.Errorf("unexpected request %d to %s: %s", n, r.URL.Path, body)
			return responseText("[SAY]\ndone"), nil
		}
		var req struct {
			Input []struct {
				Content json.RawMessage `json:"content"`
			} `json:"input"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			t.Errorf("request is not JSON: %v", err)
			return responseText("[SAY]\ndone"), nil
		}
		type filePart struct {
			Type     string `json:"type"`
			Filename string `json:"filename"`
			FileData string `json:"file_data"`
		}
		var parts []filePart
		for _, item := range req.Input {
			var content []filePart
			if json.Unmarshal(item.Content, &content) == nil {
				for _, part := range content {
					if part.Type == "input_file" {
						parts = append(parts, part)
					}
				}
			}
		}
		if len(parts) != len(files) {
			t.Errorf("input_file count = %d, want %d: %s", len(parts), len(files), body)
			return responseText("[SAY]\ndone"), nil
		}
		for i, f := range files {
			prefix := "data:" + f.mime + ";base64,"
			data, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(parts[i].FileData, prefix))
			if parts[i].Filename != f.name || !strings.HasPrefix(parts[i].FileData, prefix) || err != nil || string(data) != f.body {
				t.Errorf("input_file %d = %q %q, want %q with %s", i, parts[i].Filename, parts[i].FileData, f.name, prefix)
			}
		}
		return responseText("[SAY]\ndone"), nil
	})
	configureTest(t, p, func(f *configForm) {
		f.Models = append(f.Models, relayProfile())
		f.Groups = []groupSettings{{ID: "103", Profile: "relay", AllowAttachments: true}}
	})

	m := message(230, "read all")
	m.Segments = append(m.Segments, segment(files[2].name), segment(files[3].name))
	deliverTest(t, p, m)
	if r := terminalRun(t, p, "103", stableID("chat:group-103:230")); r.Memory != "memory_committed" {
		t.Fatalf("turn did not commit: %#v", r)
	}
	if requests.Load() != 1 || acquired.Load() != int32(len(files)) {
		t.Fatalf("requests=%d media=%d", requests.Load(), acquired.Load())
	}
	_, raw, err := p.readMemory(m.Ref.Target)
	if err != nil || bytes.Contains(raw, []byte("base64,")) {
		t.Fatalf("file bytes retained in memory: %v", err)
	}
	for _, f := range files {
		if !bytes.Contains(raw, []byte(f.name)) {
			t.Errorf("memory keeps the wrong record for %s: %s", f.name, raw)
		}
	}

	// Without the group switch the same turn must not read any media.
	configureTest(t, p, func(f *configForm) { f.Groups[0].AllowAttachments = false })
	off := message(231, "read again")
	off.Segments = append(off.Segments, segment(files[2].name), segment(files[3].name))
	deliverTest(t, p, off)
	if r := terminalRun(t, p, "103", stableID("chat:group-103:231")); r.ChatFailure != "attachment:attachments_disabled" {
		t.Fatalf("attachments were not refused: %#v", r)
	}
	if acquired.Load() != int32(len(files)) || requests.Load() != 1 {
		t.Fatalf("media read or model called while disabled: media=%d requests=%d", acquired.Load(), requests.Load())
	}
}
