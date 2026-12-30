package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/color/palette"
	"image/gif"
	"image/png"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"github.com/ZhenForest/xsbot-core/sdk"
)

func TestResponsesDocumentFormats(t *testing.T) {
	var odt bytes.Buffer
	w := zip.NewWriter(&odt)
	f, _ := w.Create("mimetype")
	_, _ = io.WriteString(f, "application/vnd.oasis.opendocument.text")
	_, _ = w.Create("content.xml")
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, content, mime string }{
		{"demo.odt", odt.String(), "application/vnd.oasis.opendocument.text"},
		{"demo.RTF", "{\\rtf1\\ansi abc}", "application/rtf"},
		{"demo.iif", "!ACCNT\tNAME", "text/x-iif"},
		{"demo.PY", "print(1)", "text/x-python"},
		{"demo.go", "package main", "text/x-go"},
		{"demo.sql", "select 1", "text/x-sql"},
		{"demo.eml", "Subject: Hi\r\n\r\nok", "message/rfc822"},
		{"demo.yaml", "test: true", "application/yaml"},
		{"demo.toml", "value = 1", "application/toml"},
		{"deck.key", string(officeAttachmentFixture(t, "Index/Document.iwa")), "application/vnd.apple.keynote"},
		{"doc.pages", string(officeAttachmentFixture(t, "Index/Document.iwa")), "application/vnd.apple.pages"},
	} {
		name, mime := responseDocument(tc.name, []byte(tc.content))
		if mime != tc.mime || name != tc.name {
			t.Errorf("%q became %q %q", tc.name, name, mime)
		}
	}
	for _, ext := range strings.Fields("doc dot pot ppa pps ppt pwz wiz xla xlb xlc xlm xls xlt xlw") {
		name := "demo." + ext
		got, mime := responseDocument(name, []byte("\xd0\xcf\x11\xe0\xa1\xb1\x1a\xe1"))
		if got != name || mime == "" {
			t.Errorf("unsupported legacy Office %s", ext)
		}
	}
	for _, data := range [][]byte{[]byte("text\x00binary"), officeAttachmentFixture(t, "unknown.bin"), []byte("II\x2a\x00\x08\x00\x00\x00")} {
		if _, mime := responseDocument("test.py", data); mime != "" {
			t.Errorf("binary accepted as %q", mime)
		}
	}
}

func TestResponsesAudioContainers(t *testing.T) {
	for _, tc := range []struct{ name, header, mime string }{
		{"sample.wav", "RIFF\x08\x00\x00\x00WAVEfmt ", "audio/wav"},
		{"sample.mp3", "ID3\x04\x00\x00\x00\x00\x00\x00", "audio/mpeg"},
		{"sample.ogg", "OggS\x00\x02", "audio/ogg"},
		{"sample.m4a", "\x00\x00\x00\x18ftypM4A ", "audio/mp4"},
		{"sample.webm", "\x1a\x45\xdf\xa3A_OPUS", "audio/webm"},
		{"movie.webm", "\x1a\x45\xdf\xa3V_VP9", "video/webm"},
	} {
		data := []byte(tc.header)
		if got := responsesAVType(tc.name, data, http.DetectContentType(data)); got != tc.mime {
			t.Errorf("%s: %q", tc.name, got)
		}
	}
}

func TestInputProtocolSeparation(t *testing.T) {
	p := newAssistant()
	c := defaultConfig()
	group := groupSettings{AllowAttachments: true}
	files := []chatPart{{attachment: &incomingAttachment{name: "a.py"}}, {attachment: &incomingAttachment{name: "b.py"}}}
	_, phase, err := p.prepareChatParts(context.Background(), &task{config: &c, parts: files}, group)
	if phase != "attachment" || err == nil || err.Error() != "too_many_attachments" {
		t.Fatal("DeepSeek multiple-file guard changed")
	}
	c.modelProfile = relayProfile()
	input := p.responsesInput(&task{config: &c}, conversation{current: []memoryPart{{Type: "attachment", Text: "document", Payload: "file-api-abc"}}})
	raw, err := json.Marshal(input.items)
	if err != nil || bytes.Contains(raw, []byte("file-api-abc")) || !bytes.Contains(raw, []byte("document")) {
		t.Fatal("foreign file ID or missing attachment label", string(raw), err)
	}
	for _, ext := range strings.Fields("doc ppt xls") {
		if _, err := inspectDeepSeekAttachment("sample."+ext, []byte("\xd0\xcf\x11\xe0\xa1\xb1\x1a\xe1")); err != nil {
			t.Fatal(ext, err)
		}
	}
}

func TestResponsesMediaLimits(t *testing.T) {
	var b responsesBudget
	if b.document(responsesFileBytes) == nil || b.document(21<<20) != nil || b.document(responsesFileBytes-(21<<20)) != nil || b.document(1) == nil {
		t.Fatal("per-file and combined document limits")
	}
	b.inline = responsesRequestBytes - 1
	if _, err := b.encode("text/plain", []byte("x")); err == nil {
		t.Fatal("missing wire size guard")
	}
	var photo bytes.Buffer
	if err := png.Encode(&photo, image.NewGray(image.Rect(0, 0, 8193, 1))); err != nil {
		t.Fatal(err)
	}
	b = responsesBudget{}
	if _, err := b.image(photo.Bytes()); err != nil {
		t.Fatal(err)
	}
	if _, err := imageFormat(photo.Bytes(), 8192); err == nil {
		t.Fatal("DeepSeek dimensions changed")
	}
	frame := image.NewPaletted(image.Rect(0, 0, 1, 1), palette.Plan9)
	for n := 1; n <= 2; n++ {
		var buf bytes.Buffer
		if err := gif.EncodeAll(&buf, &gif.GIF{Image: []*image.Paletted{frame, frame}[:n], Delay: []int{1, 1}[:n]}); err != nil {
			t.Fatal(err)
		}
		_, err := b.image(buf.Bytes())
		if n == 1 && err != nil || n == 2 && (err == nil || err.Error() != "animated_gif") {
			t.Fatalf("%d frame GIF: %v", n, err)
		}
	}
	msg := groupMessage(1, "hi")
	for range responsesImageCount {
		msg.Segments = append(msg.Segments, sdk.Segment{Kind: sdk.Image, Resource: &sdk.Resource{Token: strings.Repeat("a", 64)}})
	}
	if _, err := chatInput(msg, time.Now(), "a", "responses"); err != nil {
		t.Fatal(err)
	}
	msg.Segments = append(msg.Segments, sdk.Segment{Kind: sdk.Image})
	if _, err := chatInput(msg, time.Now(), "a", "responses"); err == nil {
		t.Fatal("accepted too many images")
	}
	msg.Segments = msg.Segments[:10]
	if _, err := chatInput(msg, time.Now(), "a", "deepseek"); err == nil {
		t.Fatal("DeepSeek image limit changed")
	}
}

func TestResponsesNineImagesAndAV(t *testing.T) {
	var photo bytes.Buffer
	if err := png.Encode(&photo, image.NewGray(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	video := []byte("\x00\x00\x00\x18ftypmp42\x00\x00\x00\x00mp42isom")
	audio := []byte("ID3\x04\x00\x00\x00\x00\x00\x00")
	var uploads, deletes, calls atomic.Int32
	h := &fakeHost{dir: t.TempDir(), media: func(r sdk.Resource) (sdk.MediaHandle, error) {
		data := photo.Bytes()
		switch r.Token {
		case "image":
		case "movie.mp4":
			data = video
		case "clip.mp3":
			data = audio
		case "unknown.zip":
			data = []byte("PK\x03\x04\x00")
		default:
			t.Error("native voice or video read", r.Token)
		}
		return &fakeMedia{data: data, released: &atomic.Bool{}}, nil
	}}
	p := pluginForTest(t, h, nil, func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Authorization") != "Bearer relay-secret" {
			t.Error("unexpected credential")
		}
		switch r.Method + " " + r.URL.Path {
		case "POST /v1/files":
			uploads.Add(1)
			if err := r.ParseMultipartForm(1024); err != nil {
				return nil, err
			}
			file, header, err := r.FormFile("file")
			if err != nil {
				return nil, err
			}
			defer file.Close()
			raw, _ := io.ReadAll(file)
			if r.FormValue("purpose") != "user_data" || r.FormValue("expires_after[seconds]") != "3600" || header.Header.Get("Content-Type") != "video/mp4" || !bytes.Equal(raw, video) {
				t.Error("unexpected video upload")
			}
			return jsonResponse(fmt.Sprintf(`{"id":"file-abc","object":"file","purpose":"user_data","bytes":%d}`, len(video))), nil
		case "DELETE /v1/files/file-abc":
			deletes.Add(1)
			return jsonResponse(`{"deleted":true}`), nil
		case "POST /v1/responses":
			calls.Add(1)
			raw, _ := io.ReadAll(r.Body)
			for _, want := range []string{`"type":"input_audio"`, dataURL("audio/mpeg", audio), `"type":"input_video_reference"`, `"file_id":"file-abc"`, `"type":"video_read"`, `"execution":"server"`} {
				if !bytes.Contains(raw, []byte(want)) {
					t.Errorf("missing %s", want)
				}
			}
			if bytes.Count(raw, []byte(`"type":"input_image"`)) != 9 {
				t.Error("image count")
			}
			return jsonResponse(`{"status":"completed","output":[{"type":"video_read_call","execution":"server"},{"type":"video_read_call_output"},{"type":"message","role":"assistant","content":[{"type":"output_text","text":"[SAY]\nok"}]}]}`), nil
		}
		return nil, fmt.Errorf("unexpected endpoint %s", r.URL.Path)
	})
	configureTest(t, p, func(f *configForm) {
		f.Models = append(f.Models, relayProfile())
		f.Groups = []groupSettings{{ID: "103", Profile: "relay", AllowAttachments: true}}
	})
	addFile := func(m *sdk.Message, name string) {
		m.Segments = append(m.Segments, sdk.Segment{Kind: sdk.File, Resource: &sdk.Resource{Token: name}, Metadata: map[string]sdk.Scalar{"name": {String: &name}}})
	}
	m := groupMessage(901, "compare")
	for range 9 {
		m.Segments = append(m.Segments, sdk.Segment{Kind: sdk.Image, Resource: &sdk.Resource{Token: "image"}})
	}
	for _, kind := range []sdk.SegmentKind{sdk.Video, sdk.Record} {
		m.Segments = append(m.Segments, sdk.Segment{Kind: kind, Resource: &sdk.Resource{Token: "native"}})
	}
	addFile(&m, "movie.mp4")
	addFile(&m, "clip.mp3")
	deliverTest(t, p, m)
	if r := terminalRun(t, p, "103", stableID("chat:group-103:901")); r.Memory != "memory_committed" {
		t.Fatal(r)
	}
	memory, raw, err := p.readMemory(m.Ref.Target)
	if err != nil || len(memory.Entries) != 2 || bytes.Contains(raw, []byte("file-abc")) || bytes.Contains(raw, []byte("base64,")) {
		t.Fatal("invalid or leaked memory", err)
	}
	m = groupMessage(902, "fail")
	addFile(&m, "movie.mp4")
	addFile(&m, "unknown.zip")
	deliverTest(t, p, m)
	if r := terminalRun(t, p, "103", stableID("chat:group-103:902")); r.ChatFailure != "attachment:attachment_format_unsupported" {
		t.Fatal(r)
	}
	if calls.Load() != 1 || uploads.Load() != 2 || deletes.Load() != 2 {
		t.Fatal("missing cleanup or partial request", calls.Load(), uploads.Load(), deletes.Load())
	}
}

func TestResponsesPCMAndVideoAuthorization(t *testing.T) {
	p := newAssistant()
	c := defaultConfig()
	c.modelProfile = relayProfile()
	for _, name := range []string{"a.pcm", "a.7000.pcm", "a.16000.pcm"} {
		part, err := p.responsesAttachment(context.Background(), &task{config: &c}, &responsesBudget{}, name, []byte{0, 0})
		if name == "a.16000.pcm" {
			if err != nil || part.Format == nil || part.Format.SampleRate != 16000 || part.Format.Type != "audio/pcm" {
				t.Fatal(part, err)
			}
		} else if err == nil {
			t.Fatal("guessed PCM format")
		}
	}
	if _, err := parseResponses(strings.NewReader(`{"status":"completed","output":[{"type":"video_read_call"}]}`), responseOptions{}, &usage{}); err == nil {
		t.Fatal("unauthorized video read")
	}
}
