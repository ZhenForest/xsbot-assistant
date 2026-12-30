package main

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"path"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Limits apply to different things: original document bytes, encoded audio
// URLs, and the complete request on the wire. Keep those budgets separate.
const (
	responsesFileBytes        = 50_000_000
	responsesRequestBytes     = 512_000_000
	responsesImageCount       = 1500
	responsesAudioURLBytes    = 50 << 20
	responsesAudioUploadBytes = 100 << 20
	responsesUploadBytes      = 512_000_000
)

type responsePart struct {
	Type      string     `json:"type"`
	Text      string     `json:"text,omitempty"`
	Filename  string     `json:"filename,omitempty"`
	FileData  string     `json:"file_data,omitempty"`
	ImageURL  string     `json:"image_url,omitempty"`
	AudioURL  string     `json:"audio_url,omitempty"`
	Format    *pcmFormat `json:"format,omitempty"`
	FileID    string     `json:"file_id,omitempty"`
	Execution string     `json:"execution,omitempty"`
	Detail    string     `json:"detail,omitempty"`
}

type pcmFormat struct {
	Type       string `json:"type"`
	SampleRate int    `json:"sample_rate"`
}

type responsesBudget struct {
	documents, images, inline int
}

func (b *responsesBudget) document(size int) error {
	if size >= responsesFileBytes || size > responsesFileBytes-b.documents {
		return errors.New("media_too_large")
	}
	b.documents += size
	return nil
}

func (b *responsesBudget) encode(mime string, data []byte) (string, error) {
	size := len(mime) + 13 + base64.StdEncoding.EncodedLen(len(data))
	if size > responsesRequestBytes-b.inline {
		return "", errors.New("media_too_large")
	}
	b.inline += size
	return dataURL(mime, data), nil
}

func (b *responsesBudget) image(data []byte) (responsePart, error) {
	if b.images >= responsesImageCount {
		return responsePart{}, errors.New("image_budget_exhausted")
	}
	ext, err := imageFormat(data, 0)
	if err != nil {
		return responsePart{}, err
	}
	if ext == "gif" {
		if err := checkStaticGIF(data); err != nil {
			return responsePart{}, err
		}
	}
	b.images++
	url, err := b.encode("image/"+ext, data)
	return responsePart{Type: "input_image", ImageURL: url, Detail: "auto"}, err
}

func (p *assistant) prepareResponsesParts(ctx context.Context, t *task) ([]memoryPart, string, error) {
	var budget responsesBudget
	out := make([]memoryPart, 0, len(t.parts))
	for _, part := range t.parts {
		if part.attachment == nil && !part.image {
			out = append(out, memoryPart{Type: "text", Text: part.text})
			continue
		}
		phase, token := "media", part.token
		if file := part.attachment; file != nil {
			phase, token = "attachment", file.token
		} else if !t.config.Vision {
			return nil, phase, errors.New("model_vision_unsupported")
		}
		if err := p.checkTask(ctx, t); err != nil {
			return nil, phase, err
		}
		limit := base64.StdEncoding.DecodedLen(responsesRequestBytes - budget.inline)
		if file := part.attachment; file != nil {
			switch strings.ToLower(path.Ext(file.name)) {
			case ".mp4", ".mov", ".m4v", ".webm", ".mkv", ".avi":
				limit = responsesUploadBytes
			case ".mp3", ".wav", ".ogg", ".m4a":
				limit = responsesAudioUploadBytes
			case ".pcm":
				limit = base64.StdEncoding.DecodedLen(responsesAudioURLBytes)
			case ".jpg", ".jpeg", ".png", ".gif", ".webp":
				// The full request size applies to inline images.
			default:
				limit = min(limit, responsesFileBytes-1, responsesFileBytes-budget.documents)
			}
			if file.size > int64(limit) {
				return nil, phase, errors.New("media_too_large")
			}
		}
		data, err := p.mediaData(ctx, token, int64(limit))
		if err != nil {
			return nil, phase, err
		}
		if file := part.attachment; file != nil {
			input, err := p.responsesAttachment(ctx, t, &budget, file.name, data)
			if err != nil {
				return nil, phase, err
			}
			out = append(out, memoryPart{Type: "attachment", Text: attachmentLabel(file.name), Input: &input})
			continue
		}
		img, err := budget.image(data)
		if err != nil {
			return nil, phase, err
		}
		mark := newID()
		p.cacheImage(imageKey{t.run.Group, mark}, uploadedImage{Value: img.ImageURL, Expires: p.now().Add(imageTTL), Provider: imageProvider(t.config.modelProfile)})
		out = append(out, memoryPart{Type: "image", Mark: mark, Payload: img.ImageURL})
	}
	return out, "", nil
}

func (p *assistant) responsesAttachment(ctx context.Context, t *task, b *responsesBudget, name string, data []byte) (responsePart, error) {
	if len(data) == 0 {
		return responsePart{}, errors.New("attachment_empty")
	}
	detected := http.DetectContentType(data)
	switch detected {
	case "image/jpeg", "image/png", "image/webp", "image/gif":
		if !t.config.Vision {
			return responsePart{}, errors.New("attachment_vision_disabled")
		}
		return b.image(data)
	}
	if mime := responsesAVType(name, data, detected); mime != "" {
		if strings.HasPrefix(mime, "video/") {
			if !t.config.Vision {
				return responsePart{}, errors.New("video_vision_disabled")
			}
			id, err := p.uploadResponseMedia(ctx, t, name, mime, data)
			return responsePart{Type: "input_video_reference", Execution: "server", FileID: id}, err
		}
		audio := responsePart{Type: "input_audio"}
		if mime == "audio/pcm" {
			// Raw PCM carries no rate metadata. Do not silently assume a clock.
			rate, err := strconv.Atoi(strings.TrimPrefix(path.Ext(strings.TrimSuffix(name, path.Ext(name))), "."))
			if err != nil || rate < 8000 || rate > 48000 || len(data)%2 != 0 {
				return responsePart{}, errors.New("invalid_pcm")
			}
			if len(data) > rate*2*20*60 {
				return responsePart{}, errors.New("media_too_large")
			}
			audio.Format = &pcmFormat{Type: mime, SampleRate: rate}
		}
		if len(mime)+13+base64.StdEncoding.EncodedLen(len(data)) > responsesAudioURLBytes {
			if audio.Format != nil || len(data) > responsesAudioUploadBytes {
				return responsePart{}, errors.New("media_too_large")
			}
			id, err := p.uploadResponseMedia(ctx, t, name, mime, data)
			audio.FileID = id
			return audio, err
		}
		url, err := b.encode(mime, data)
		audio.AudioURL = url
		return audio, err
	}
	filename, mime := responseDocument(name, data)
	if mime == "" {
		return responsePart{}, errors.New("attachment_format_unsupported")
	}
	if err := b.document(len(data)); err != nil {
		return responsePart{}, err
	}
	url, err := b.encode(mime, data)
	return responsePart{Type: "input_file", Filename: filename, FileData: url}, err
}

func (p *assistant) responsesContent(t *task, parts []memoryPart, current bool) []responsePart {
	out := make([]responsePart, 0, len(parts))
	for _, part := range parts {
		text := part.Text
		if part.Type == "image" {
			if url := p.imageValue(t, part, current); url != "" {
				out = append(out, responsePart{Type: "input_image", ImageURL: url, Detail: "auto"})
				continue
			}
			text = "[历史图片不可用]"
		}
		out = append(out, responsePart{Type: "input_text", Text: text})
		if current && part.Input != nil {
			out = append(out, *part.Input)
		}
	}
	return out
}

// Items are built directly from group history. Only user messages can
// carry media. Tool continuations append the original output items in order.
type responseInput struct {
	items         []any
	units, images int
	video         bool
}

type responseUserMessage struct {
	Role    string         `json:"role"`
	Content []responsePart `json:"content"`
}

func (in responseInput) fits(budget int) bool {
	return in.units <= budget && in.images <= responsesImageCount
}

func (in *responseInput) text(role, text string) {
	in.items = append(in.items, map[string]string{"role": role, "content": text})
	in.units += 8 + utf8.RuneCountInString(text)
}

func (in *responseInput) result(id, result string) {
	in.items = append(in.items, map[string]string{"type": "function_call_output", "call_id": id, "output": result})
	in.units += 8 + len(id) + utf8.RuneCountInString(result)
}

func (in *responseInput) pastCall(f functionCall, result string) {
	in.items = append(in.items, map[string]string{"type": "function_call", "call_id": f.CallID, "name": f.Name, "arguments": f.Arguments})
	in.units += 8 + len(f.CallID) + len(f.Name) + utf8.RuneCountInString(f.Arguments)
	in.result(f.CallID, result)
}

func (in *responseInput) continueWith(reply responseReply, results []string) {
	// Each function_call is already in Items. Never charge its arguments twice.
	for _, raw := range reply.Items {
		in.items = append(in.items, raw)
		in.units += utf8.RuneCount(raw)
	}
	in.units += 8 - reply.imageChars
	for i, call := range reply.Calls {
		in.result(call.CallID, results[i])
	}
}

func (p *assistant) responsesInput(t *task, c conversation) responseInput {
	var in responseInput
	if c.system != "" {
		in.text("system", c.system)
	}
	if c.history.Summary != "" {
		in.text("assistant", c.history.summaryText())
	}
	for _, e := range c.history.Entries {
		if e.Kind == "notice" {
			in.text("assistant", e.noticeText())
			continue
		}
		if len(e.User) != 0 {
			in.items = append(in.items, responseUserMessage{"user", p.responsesContent(t, e.User, false)})
		}
		if e.Kind == "incoming" {
			continue
		}
		if e.Reasoning != nil && len(c.tools) > 0 && len(c.current) > 0 {
			for _, step := range e.Reasoning.Steps {
				for i := range step.Calls {
					f := step.function(i)
					if p.replayable(t.config, c.tools, f.Name) {
						in.pastCall(f, step.Results[i])
					}
				}
			}
		}
		in.text("assistant", e.Assistant)
	}
	if len(c.current) > 0 {
		in.items = append(in.items, responseUserMessage{"user", p.responsesContent(t, c.current, true)})
	}
	// boundMedia expects the current message last, before any reference text.
	in.boundMedia(len(c.current) > 0)
	if len(c.current) > 0 && c.outline != "" {
		in.text("user", c.outline)
	}
	if c.tail != "" {
		in.text("user", c.tail)
	}
	return in
}

// Reserve current media first, then keep the newest reusable pictures.
func (in *responseInput) boundMedia(current bool) {
	remaining := responsesRequestBytes
	for i := len(in.items) - 1; i >= 0; i-- {
		user, ok := in.items[i].(responseUserMessage)
		if !ok {
			continue
		}
		in.units += 8
		for j := len(user.Content) - 1; j >= 0; j-- {
			part := &user.Content[j]
			switch part.Type {
			case "input_video_reference":
				in.video = true
			case "input_image":
				if (!current || i != len(in.items)-1) && (in.images >= responsesImageCount || len(part.ImageURL) > remaining) {
					*part = responsePart{Type: "input_text", Text: "[历史图片超出本轮预算]"}
				} else {
					in.images++
				}
			}
			in.units += 8 + utf8.RuneCountInString(part.Text) + len(part.Filename)
			remaining -= len(part.ImageURL) + len(part.FileData) + len(part.AudioURL)
		}
	}
}
