package main

import (
	"archive/zip"
	"bytes"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"github.com/ZhenForest/xsbot-core/sdk"
)

func officeAttachmentFixture(t *testing.T, main string) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	for _, name := range []string{"[Content_Types].xml", main} {
		if _, err := w.Create(name); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestAttachmentPurpose(t *testing.T) {
	for _, tc := range []struct {
		name    string
		data    []byte
		purpose string
		image   bool
	}{
		{"scan.pdf", []byte("%PDF-1.7\n"), "rich_layout_recognition", false},
		{"scan.tiff", []byte("II\x2a\x00\x08\x00\x00\x00"), "rich_layout_recognition", false},
		{"renamed.pdf", []byte("\x89PNG\r\n\x1a\n"), "user_data", true},
		{"renamed.bin", officeAttachmentFixture(t, "ppt/presentation.xml"), "rich_layout_recognition", false},
		{"renamed.pdf", officeAttachmentFixture(t, "xl/workbook.xml"), "user_data", false},
		{"README", []byte("文字\n"), "user_data", false},
		{"script.txt", []byte("some text\x00binary contents"), "", false},
		{"archive.zip", officeAttachmentFixture(t, "unknown.xml"), "", false},
	} {
		info, err := inspectDeepSeekAttachment(tc.name, tc.data)
		got, image := info.purpose, info.image
		if got != tc.purpose || image != tc.image || (err != nil) != (tc.purpose == "") {
			t.Errorf("%s classified as (%q, %t, %v), want (%q, %t)", tc.name, got, image, err, tc.purpose, tc.image)
		}
	}
}

func TestSpreadsheetAttachmentAcceptsParsedSize(t *testing.T) {
	spreadsheet := officeAttachmentFixture(t, "xl/workbook.xml")
	h := &fakeHost{dir: t.TempDir(), media: func(sdk.Resource) (sdk.MediaHandle, error) {
		return &fakeMedia{data: spreadsheet, released: &atomic.Bool{}}, nil
	}}
	p := pluginForTest(t, h, nil, func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/files":
			if err := r.ParseMultipartForm(1 << 20); err != nil {
				return nil, err
			}
			defer r.MultipartForm.RemoveAll()
			if purpose := r.FormValue("purpose"); purpose != "user_data" {
				t.Errorf("unexpected upload purpose %q", purpose)
			}
			now := time.Now().Unix()
			return jsonResponse(fmt.Sprintf(`{"object":"file","id":"file-api-sheet","bytes":%d,"created_at":%d,"expires_at":%d}`, len(spreadsheet)+1, now, now+3600)), nil
		case "/chat/completions":
			body, err := io.ReadAll(r.Body)
			if err != nil {
				return nil, err
			}
			if !bytes.Contains(body, []byte(`"type":"file","file_id":"file-api-sheet"`)) {
				t.Errorf("spreadsheet missing from model request: %s", body)
			}
			return modelText("[SAY]\n表格摘要"), nil
		default:
			return nil, fmt.Errorf("unexpected endpoint %s", r.URL.Path)
		}
	})
	configureTest(t, p, func(f *configForm) {
		f.Models[0].ModelKey = "simulated"
		f.Groups = []groupSettings{{ID: "103", AllowAttachments: true}}
	})
	name := "清单.xlsx"
	m := groupMessage(85, "")
	m.Segments = []sdk.Segment{{Kind: sdk.File, Resource: &sdk.Resource{Token: "xlsx"},
		Metadata: map[string]sdk.Scalar{"file": {String: &name}}}}
	deliverTest(t, p, m)
	if r := terminalRun(t, p, "103", stableID("chat:group-103:85")); r.Memory != "memory_committed" {
		t.Fatalf("spreadsheet turn did not commit: %#v", r)
	}
}

func TestFileAttachmentSwitchesAndHistory(t *testing.T) {
	pdf := []byte("%PDF-1.7\n")
	var picture bytes.Buffer
	if err := png.Encode(&picture, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	var acquired, uploads, chats atomic.Int32
	var released atomic.Bool
	h := &fakeHost{dir: t.TempDir(), media: func(resource sdk.Resource) (sdk.MediaHandle, error) {
		acquired.Add(1)
		data := pdf
		if resource.Token == "png" {
			data = picture.Bytes()
		}
		return &fakeMedia{data: data, released: &released}, nil
	}}
	p := pluginForTest(t, h, nil, func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/files":
			uploads.Add(1)
			form, err := r.MultipartReader()
			if err != nil {
				return nil, err
			}
			for _, want := range []struct{ key, value string }{
				{"purpose", "rich_layout_recognition"}, {"expires_after[anchor]", "created_at"},
				{"expires_after[seconds]", "3600"}, {"file", string(pdf)},
			} {
				part, err := form.NextPart()
				if err != nil {
					return nil, err
				}
				body, err := io.ReadAll(part)
				if err != nil {
					return nil, err
				}
				if part.FormName() != want.key || string(body) != want.value ||
					want.key == "file" && part.FileName() != "合同.pdf" {
					t.Errorf("unexpected part %q %q %q", part.FormName(), part.FileName(), body)
				}
			}
			if !released.Load() {
				t.Error("media handle is still open")
			}
			now := time.Now().Unix()
			return jsonResponse(fmt.Sprintf(`{"object":"file","id":"file-api-contract","bytes":%d,"created_at":%d,"expires_at":%d}`, len(pdf), now, now+3600)), nil
		case "/chat/completions":
			body, err := io.ReadAll(r.Body)
			if err != nil {
				return nil, err
			}
			if chats.Add(1) == 1 {
				if !bytes.Contains(body, []byte(`"type":"file","file_id":"file-api-contract"`)) ||
					!bytes.Contains(body, []byte("[发言者提供了文件附件，未附带文字问题]")) || bytes.Contains(body, []byte("请概述这份附件")) {
					t.Errorf("expected file and neutral attachment label: %s", body)
				}
				return jsonResponse(`{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"[SAY]\n合同摘要","reasoning_content":"本轮文档内容"}}]}`), nil
			}
			if bytes.Contains(body, []byte("file-api-contract")) || bytes.Contains(body, []byte("本轮文档内容")) ||
				!bytes.Contains(body, []byte("合同.pdf")) || !bytes.Contains(body, []byte("合同摘要")) {
				t.Errorf("unexpected conversation history: %s", body)
			}
			return modelText("[SAY]\n跟进答复"), nil
		default:
			return nil, fmt.Errorf("unexpected endpoint %s", r.URL.Path)
		}
	})
	configureTest(t, p, func(f *configForm) {
		f.Models[0].ModelKey = "simulated"
		f.Models[0].Vision = false
		f.Groups = []groupSettings{{ID: "103"}}
	})
	deliver := func(id int64, name, token string) runRecord {
		t.Helper()
		m := groupMessage(id, "")
		m.Segments = []sdk.Segment{{Kind: sdk.Reply, QuoteStatus: sdk.QuoteReady, Quoted: &sdk.Message{
			Segments: []sdk.Segment{{Kind: sdk.File, Resource: &sdk.Resource{Token: token},
				Metadata: map[string]sdk.Scalar{"file": {String: &name}}}},
		}}}
		deliverTest(t, p, m)
		return terminalRun(t, p, "103", stableID(fmt.Sprintf("chat:group-103:%d", id)))
	}
	if r := deliver(81, "合同.pdf", "pdf"); r.ChatFailure != "attachment:attachments_disabled" || acquired.Load() != 0 {
		t.Fatalf("disabled attachment was accessed: %#v", r)
	}
	configureTest(t, p, func(f *configForm) { f.Groups[0].AllowAttachments = true })
	if r := deliver(82, "截图.png", "png"); r.ChatFailure != "attachment:attachment_vision_disabled" || uploads.Load() != 0 {
		t.Fatalf("image attachment bypassed the vision setting: %#v", r)
	}
	if r := deliver(83, "合同.pdf", "pdf"); r.Memory != "memory_committed" {
		t.Fatalf("document turn did not commit: %#v", r)
	}
	m := groupMessage(84, "继续刚才的话题")
	deliverTest(t, p, m)
	if r := terminalRun(t, p, "103", stableID("chat:group-103:84")); r.Memory != "memory_committed" ||
		uploads.Load() != 1 || chats.Load() != 2 {
		t.Fatalf("unexpected follow-up: %#v, uploads=%d chats=%d", r, uploads.Load(), chats.Load())
	}
	_, raw, err := p.readMemory(m.Ref.Target)
	if err != nil || strings.Contains(string(raw), "file-api-contract") || strings.Contains(string(raw), "本轮文档内容") {
		t.Fatalf("document context stored in memory: %s, %v", raw, err)
	}
}
