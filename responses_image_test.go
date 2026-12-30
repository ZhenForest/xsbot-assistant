package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"github.com/ZhenForest/xsbot-core/sdk"
)

func imageGenerationPNG(t *testing.T, width int) ([]byte, string) {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewGray(image.Rect(0, 0, width, 1))); err != nil {
		t.Fatal(err)
	}
	data := buf.Bytes()
	return data, base64.StdEncoding.EncodeToString(data)
}

func TestResponsesImageGenerationChat(t *testing.T) {
	purePNG, pureB64 := imageGenerationPNG(t, 1)
	firstPNG, firstB64 := imageGenerationPNG(t, 2)
	secondPNG, secondB64 := imageGenerationPNG(t, 3)
	const mixedText = "生成好了，共两张。"

	var calls atomic.Int32
	h := &fakeHost{dir: t.TempDir()}
	p := pluginForTest(t, h, nil, func(r *http.Request) (*http.Response, error) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request: %v", err)
			return nil, err
		}
		n := calls.Add(1)
		var request struct {
			Store      *bool           `json:"store"`
			ToolChoice json.RawMessage `json:"tool_choice"`
			Tools      []struct {
				Type     string          `json:"type"`
				Function json.RawMessage `json:"function"`
			} `json:"tools"`
		}
		if err := json.Unmarshal(raw, &request); err != nil {
			t.Errorf("request is not JSON: %v", err)
		} else {
			if r.URL.Path != "/v1/responses" || request.Store == nil || *request.Store {
				t.Errorf("unexpected endpoint or store: %s %s", r.URL.Path, raw)
			}
			if len(request.Tools) != 1 || request.Tools[0].Type != "image_generation" || len(request.Tools[0].Function) != 0 {
				t.Errorf("hosted image_generation not declared alone: %s", raw)
			}
			if choice := bytes.TrimSpace(request.ToolChoice); len(choice) != 0 && string(choice) != `"auto"` {
				t.Errorf("forced tool_choice: %s", choice)
			}
		}
		imageItem := func(id, result string) map[string]any {
			return map[string]any{
				"type": "image_generation_call", "status": "completed", "id": id,
				"result": result, "output_format": "png",
			}
		}
		output := []any{imageItem("ig_pure", pureB64), map[string]any{"type": "message", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": "[SAY]"}}}}
		switch n {
		case 1:
		case 2:
			output = []any{
				map[string]any{
					"type": "message", "role": "assistant", "status": "completed",
					"content": []any{map[string]any{"type": "output_text", "text": "[SAY]\n" + mixedText}},
				},
				imageItem("ig_first", firstB64),
				imageItem("ig_second", secondB64),
			}
		default:
			t.Errorf("unexpected model request %d: %s", n, raw)
		}
		body, err := json.Marshal(map[string]any{"status": "completed", "output": output})
		if err != nil {
			return nil, err
		}
		return jsonResponse(string(body)), nil
	})
	configureTest(t, p, func(f *configForm) {
		f.Models = append(f.Models, relayProfile())
		f.Groups = []groupSettings{{ID: "103", Profile: "relay", Tools: "image_generation"}}
	})

	checkRun := func(run runRecord, messageID string) {
		t.Helper()
		if run.Status != "sent" || run.Memory != "memory_committed" || run.MessageID != messageID || run.Confirmed.IsZero() || run.ChatFailure != "" {
			t.Fatalf("image turn was not confirmed and committed: %+v", run)
		}
	}

	pureMsg := groupMessage(301, "画一张图")
	deliverTest(t, p, pureMsg)
	checkRun(terminalRun(t, p, "103", stableID("chat:group-103:301")), "1")

	mixedMsg := groupMessage(302, "再画两张")
	deliverTest(t, p, mixedMsg)
	checkRun(terminalRun(t, p, "103", stableID("chat:group-103:302")), "2")

	if calls.Load() != 2 {
		t.Fatalf("model calls = %d, want 2", calls.Load())
	}
	sent := h.messages()
	if len(sent) != 2 {
		t.Fatalf("sent messages = %d, want 2", len(sent))
	}
	pureOut := sent[0]
	if len(pureOut) != 2 || pureOut[0].Kind != sdk.Reply || pureOut[0].Ref == nil || *pureOut[0].Ref != pureMsg.Ref ||
		pureOut[1].Kind != sdk.Image || pureOut[1].Image == nil || !bytes.Equal(pureOut[1].Image.Bytes, purePNG) {
		t.Fatalf("unexpected pure image delivery: %+v", pureOut)
	}
	mixedOut := sent[1]
	if len(mixedOut) != 4 || mixedOut[0].Kind != sdk.Reply || mixedOut[0].Ref == nil || *mixedOut[0].Ref != mixedMsg.Ref ||
		mixedOut[1].Kind != sdk.Text || mixedOut[1].Text != mixedText ||
		mixedOut[2].Kind != sdk.Image || mixedOut[2].Image == nil || !bytes.Equal(mixedOut[2].Image.Bytes, firstPNG) ||
		mixedOut[3].Kind != sdk.Image || mixedOut[3].Image == nil || !bytes.Equal(mixedOut[3].Image.Bytes, secondPNG) {
		t.Fatalf("unexpected mixed image delivery: %+v", mixedOut)
	}

	memory, raw, err := p.readMemory(pureMsg.Ref.Target)
	if err != nil || len(memory.Entries) != 4 || memory.Entries[1].Assistant != "[已发送图片]" ||
		memory.Entries[3].Assistant != mixedText+"\n[已发送图片]\n[已发送图片]" {
		t.Fatalf("unexpected image memory: %+v, %v", memory, err)
	}
	for _, entry := range memory.Entries {
		for _, part := range entry.User {
			if part.Type != "text" {
				t.Fatalf("generated image stored as input: %+v", entry.User)
			}
		}
		if entry.Reasoning != nil || entry.Web != nil || entry.LegacySources != "" {
			t.Fatalf("private state stored in memory: %+v", entry)
		}
	}
	for _, private := range []string{"base64", pureB64, firstB64, secondB64, "ig_pure", "ig_first", "ig_second", "output_format", "image_generation_call", `"result"`} {
		if bytes.Contains(raw, []byte(private)) {
			t.Errorf("memory retained %q", private)
		}
	}
}

func TestResponsesImageGenerationPermissionAndProtocol(t *testing.T) {
	_, deniedB64 := imageGenerationPNG(t, 1)
	var calls atomic.Int32
	h := &fakeHost{dir: t.TempDir()}
	p := pluginForTest(t, h, nil, func(r *http.Request) (*http.Response, error) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		calls.Add(1)
		var request struct {
			Tools []struct {
				Type string `json:"type"`
			} `json:"tools"`
		}
		if err := json.Unmarshal(raw, &request); err != nil {
			t.Errorf("request is not JSON: %v", err)
		}
		for _, tool := range request.Tools {
			if tool.Type == "image_generation" {
				t.Errorf("image_generation declared without permission: %s", raw)
			}
		}
		body, err := json.Marshal(map[string]any{
			"status": "completed",
			"output": []any{map[string]any{
				"type": "image_generation_call", "status": "completed", "id": "ig_denied",
				"result": deniedB64, "output_format": "png",
			}},
		})
		if err != nil {
			return nil, err
		}
		return jsonResponse(string(body)), nil
	})
	configureTest(t, p, func(f *configForm) {
		f.Models = append(f.Models, relayProfile())
		f.Groups = []groupSettings{{ID: "103", Profile: "relay"}}
	})
	msg := groupMessage(401, "画一张图")
	deliverTest(t, p, msg)
	run := terminalRun(t, p, "103", stableID("chat:group-103:401"))
	if calls.Load() != 1 || run.ChatFailure != "model:unexpected_image_generation" || run.Memory != "memory_not_requested" {
		t.Fatalf("unauthorized image was not refused: %+v, calls=%d", run, calls.Load())
	}
	sent := h.messages()
	if len(sent) != 1 || len(sent[0]) != 2 || sent[0][0].Kind != sdk.Reply || sent[0][1].Kind != sdk.Text ||
		sent[0][1].Image != nil || bytes.Contains([]byte(sent[0][1].Text), []byte(deniedB64)) {
		t.Fatalf("unauthorized image was delivered: %+v", sent)
	}
	memory, raw, err := p.readMemory(msg.Ref.Target)
	if err != nil || len(memory.Entries) != 1 || memory.Entries[0].Kind != "incoming" || bytes.Contains(raw, []byte(deniedB64)) || bytes.Contains(raw, []byte("ig_denied")) {
		t.Fatalf("unauthorized image entered memory: %+v, %v", memory, err)
	}

	plain := newAssistant()
	if tools := plain.deepSeekTools([]string{imageGenerationToolName}); len(tools) != 0 {
		t.Fatalf("DeepSeek declared hosted image_generation: %+v", tools)
	}

}

func generatedFixture(t *testing.T) ([]byte, string) {
	t.Helper()
	pic, encoded := imageGenerationPNG(t, 3)
	return pic, fmt.Sprintf(`{"type":"image_generation_call","id":"ig_private","action":"edit","status":"completed","result":%q,"output_format":"png"}`, encoded)
}

func TestImageOutputBudgetAndReplay(t *testing.T) {
	pic, item := generatedFixture(t)
	opts := responseOptions{images: true}
	raw := `{"status":"completed","output":[` + item + `,{"type":"function_call","name":"example","call_id":"one","arguments":"{}"}]}`
	u := usage{imageBytes: generatedMediaBytes - len(pic)}
	r, err := parseResponses(strings.NewReader(raw), opts, &u)
	if err != nil || u.imageBytes != generatedMediaBytes || u.Images != 1 {
		t.Fatal(u, err)
	}
	var input responseInput
	input.continueWith(r, []string{"done"})
	want := 8 + len(r.Items[0]) + len(r.Items[1]) - base64.StdEncoding.EncodedLen(len(pic)) + 8 + len("one") + len("done")
	if input.units != want || !input.fits(want) || input.fits(want-1) {
		t.Fatalf("continuation budget = %d, want %d", input.units, want)
	}
	if _, err := parseResponses(strings.NewReader(raw), opts, &u); err == nil || err.Error() != "image_output_too_large" {
		t.Fatal("cumulative budget", err)
	}
	prefix := ":" + strings.Repeat("x", responseEnvelopeLimit) + "\n\n"
	if _, err := parseResponses(io.MultiReader(strings.NewReader(prefix), strings.NewReader(completedEvent)), opts, &usage{}); err != nil {
		t.Fatal("image response limit", err)
	}
}

func TestResponsesEditQuotedImageWithToolContinuation(t *testing.T) {
	pic, item := generatedFixture(t)
	h := &fakeHost{dir: t.TempDir(), media: func(r sdk.Resource) (sdk.MediaHandle, error) {
		return &fakeMedia{data: pic, released: &atomic.Bool{}}, nil
	}}
	var calls atomic.Int32
	p := pluginForTest(t, h, nil, func(r *http.Request) (*http.Response, error) {
		body, _ := io.ReadAll(r.Body)
		if !bytes.Contains(body, []byte(dataURL("image/png", pic))) || !bytes.Contains(body, []byte(`"type":"image_generation"`)) || bytes.Contains(body, []byte(`"tool_choice"`)) {
			t.Error("missing image input or automatic hosted declaration")
		}
		if calls.Add(1) == 1 {
			stream := `data: {"type":"response.image_generation_call.partial_image","partial_image_b64":"ignored"}` + "\n\n" +
				`data: {"type":"response.output_item.done","output_index":0,"item":` + item + "}\n\n" +
				`data: {"type":"response.completed","response":{"status":"completed","output":[` + item + `,{"type":"function_call","name":"get_weather","call_id":"wx","arguments":"{}"}]}}` + "\n\n"
			return jsonResponse(stream), nil
		}
		if !bytes.Contains(body, []byte(item)) || !bytes.Contains(body, []byte(`"type":"function_call_output"`)) {
			t.Error("missing original image item or tool continuation")
		}
		return responseText("[SAY]\n[RENDER]\n改好了"), nil
	})
	configureTest(t, p, func(f *configForm) {
		f.Models = append(f.Models, relayProfile())
		f.Groups = []groupSettings{{ID: "103", Profile: "relay", Tools: "image_generation,get_weather", AllowRender: true}}
	})
	msg := groupMessage(417, "编辑引用的图片")
	msg.Segments = append(msg.Segments, sdk.Segment{Kind: sdk.Reply, QuoteStatus: sdk.QuoteReady,
		Quoted: &sdk.Message{Sender: sdk.Sender{ID: 99}, Segments: []sdk.Segment{{Kind: sdk.Image, Resource: &sdk.Resource{Token: "original"}}}}})
	deliverTest(t, p, msg)
	run := terminalRun(t, p, "103", stableID("chat:group-103:417"))
	sent := h.messages()
	if run.Memory != "memory_committed" || calls.Load() != 2 || run.Usage.Images != 1 || len(sent) != 1 || len(sent[0]) != 3 ||
		sent[0][1].Kind != sdk.Image || !bytes.Equal(sent[0][1].Image.Bytes, pic) || sent[0][2].Text != "改好了" {
		t.Fatal(run, sent)
	}
}

func TestResponsesInvalidImages(t *testing.T) {
	_, item := generatedFixture(t)
	for input, want := range map[string]string{
		strings.Replace(item, "completed", "failed", 1):                        "image_generation_failed",
		strings.Replace(item, "completed", "generating", 1):                    "invalid_image_result",
		strings.Replace(item, "png", "jpeg", 1):                                "invalid_image_result",
		`{"type":"image_generation_call","status":"completed","result":"%%%"}`: "invalid_image_result",
	} {
		raw := `{"status":"completed","output":[` + finalItem + "," + input + "]}"
		if r, err := parseResponses(strings.NewReader(raw), responseOptions{images: true}, &usage{}); err == nil || err.Error() != want || len(r.Content) != 0 {
			t.Error("accepted partial result", r, err)
		}
	}
}
