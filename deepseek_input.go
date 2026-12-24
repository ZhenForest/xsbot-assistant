package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"
)

const (
	deepSeekImageCount = 8
	deepSeekMediaBytes = 20 << 20
	deepSeekImageSide  = 8192
	attachmentTTL      = time.Hour
)

func (p *assistant) prepareDeepSeekParts(ctx context.Context, t *task) ([]memoryPart, string, error) {
	attachments, images := 0, 0
	for _, part := range t.parts {
		if part.attachment != nil {
			attachments++
		}
		if part.image {
			images++
		}
	}
	if images > deepSeekImageCount {
		return nil, "media", errors.New("image_budget_exhausted")
	}
	if attachments > 1 {
		return nil, "attachment", errors.New("too_many_attachments")
	}
	out := make([]memoryPart, 0, len(t.parts))
	for _, part := range t.parts {
		if part.attachment != nil {
			file, err := p.prepareDeepSeekAttachment(ctx, t, *part.attachment, images)
			if err != nil {
				return nil, "attachment", err
			}
			out = append(out, file)
			continue
		}
		if !part.image {
			out = append(out, memoryPart{Type: "text", Text: part.text})
			continue
		}
		if !t.config.Vision || t.config.Model != "deepseek-flash" {
			return nil, "media", errors.New("model_vision_unsupported")
		}
		upload, err := p.uploadDeepSeekImage(ctx, t, part.token)
		if err != nil {
			return nil, "media", err
		}
		mark := newID()
		p.cacheImage(imageKey{t.run.Group, mark}, upload)
		out = append(out, memoryPart{Type: "image", Mark: mark, Payload: upload.Value})
	}
	return out, "", nil
}

func (p *assistant) deepSeekContent(t *task, parts []memoryPart, current bool) any {
	var blocks []deepSeekPart
	var plain strings.Builder
	hasFiles := false
	for _, part := range parts {
		text := part.Text
		if part.Type == "image" {
			if value := p.imageValue(t, part, current); value != "" && t.config.Model == "deepseek-flash" {
				blocks = append(blocks, deepSeekPart{Type: "file", File: value})
				hasFiles = true
				continue
			}
			text = "[历史图片不可用]"
			if current {
				text = "[图片已失效]"
			}
		}
		plain.WriteString(text)
		blocks = append(blocks, deepSeekPart{Type: "text", Text: text})
		if current && (part.Type == "attachment" || part.Type == "attachment_image") {
			blocks = append(blocks, deepSeekPart{Type: "file", File: part.Payload, Document: part.Type == "attachment"})
			hasFiles = true
		}
	}
	if hasFiles {
		return blocks
	}
	return plain.String()
}

func (p *assistant) prepareDeepSeekAttachment(ctx context.Context, t *task, file incomingAttachment, images int) (memoryPart, error) {
	var out memoryPart
	if file.size > deepSeekMediaBytes {
		return out, errors.New("media_too_large")
	}
	// Leave time for a model answer or a diagnostic after the file request.
	timeout := 240 * time.Second
	if deadline, ok := ctx.Deadline(); ok {
		left := time.Until(deadline)
		timeout = min(timeout, left-min(left/4, 15*time.Second))
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := p.checkTask(ctx, t); err != nil {
		return out, err
	}
	data, err := p.mediaData(ctx, file.token, deepSeekMediaBytes)
	if err != nil {
		return out, err
	}
	info, err := inspectDeepSeekAttachment(file.name, data)
	if err != nil {
		return out, err
	}
	partType := "attachment"
	if info.image {
		if !t.config.Vision || t.config.Model != "deepseek-flash" {
			return out, errors.New("attachment_vision_disabled")
		}
		if images >= deepSeekImageCount {
			return out, errors.New("image_budget_exhausted")
		}
		if _, err := imageFormat(data, deepSeekImageSide); err != nil {
			return out, err
		}
		partType = "attachment_image"
	} else if t.config.Model != "deepseek-flash" {
		return out, errors.New("attachment_model_unsupported")
	}
	out = memoryPart{Type: partType, Text: attachmentLabel(file.name)}
	// Files may report a converted size for non-image user_data.
	out.Payload, _, err = p.uploadDeepSeekFile(ctx, t, file.name, info.purpose, data, attachmentTTL, info.image || info.purpose != "user_data")
	return out, err
}

type attachmentInfo struct {
	purpose string
	image   bool
}

// DeepSeek Files routes by parsing purpose.
func inspectDeepSeekAttachment(name string, data []byte) (attachmentInfo, error) {
	const rich = "rich_layout_recognition"
	const plain = "user_data"
	if len(data) == 0 {
		return attachmentInfo{}, errors.New("attachment_empty")
	}
	ext := strings.ToLower(path.Ext(name))
	sniffed := http.DetectContentType(data)
	switch sniffed {
	case "image/jpeg", "image/png", "image/gif", "image/webp":
		return attachmentInfo{purpose: plain, image: true}, nil
	case "application/pdf":
		return attachmentInfo{purpose: rich}, nil
	case "image/bmp":
		if len(data) >= 14 && bytes.Equal(data[6:10], []byte{0, 0, 0, 0}) {
			return attachmentInfo{purpose: rich}, nil
		}
	}
	switch {
	case bytes.HasPrefix(data, []byte("II\x2a\x00")), bytes.HasPrefix(data, []byte("MM\x00\x2a")), bytes.HasPrefix(data, []byte("II\x2b\x00")), bytes.HasPrefix(data, []byte("MM\x00\x2b")):
		return attachmentInfo{purpose: rich}, nil
	case sniffed == "application/zip":
		switch zipAttachmentExtension(data) {
		case ".docx", ".pptx":
			return attachmentInfo{purpose: rich}, nil
		case ".xlsx", ".epub":
			return attachmentInfo{purpose: plain}, nil
		}
	case bytes.HasPrefix(data, []byte("\xd0\xcf\x11\xe0\xa1\xb1\x1a\xe1")):
		switch ext {
		case ".doc", ".ppt", ".docx", ".pptx":
			return attachmentInfo{purpose: rich}, nil
		case ".xls", ".xlsx":
			return attachmentInfo{purpose: plain}, nil
		}
	case len(data) >= 78 && string(data[60:68]) == "BOOKMOBI":
		if ext != ".azw3" {
			return attachmentInfo{purpose: plain}, nil
		}
	case isTextAttachment(data, sniffed):
		return attachmentInfo{purpose: plain}, nil
	}
	return attachmentInfo{}, errors.New("attachment_format_unsupported")
}

func (p *assistant) uploadDeepSeekImage(ctx context.Context, t *task, token string) (uploadedImage, error) {
	var out uploadedImage
	if err := p.checkTask(ctx, t); err != nil {
		return out, err
	}
	data, err := p.mediaData(ctx, token, deepSeekMediaBytes)
	if err != nil {
		return out, err
	}
	ext, err := imageFormat(data, deepSeekImageSide)
	if err != nil {
		return out, err
	}
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	id, expires, err := p.uploadDeepSeekFile(ctx, t, "image."+ext, "user_data", data, imageTTL, true)
	if err != nil {
		return out, err
	}
	return uploadedImage{Value: id, Expires: expires, Provider: imageProvider(t.config.modelProfile)}, nil
}

func (p *assistant) uploadDeepSeekFile(ctx context.Context, t *task, filename, purpose string, data []byte, ttl time.Duration, requireOriginalSize bool) (string, time.Time, error) {
	if err := p.checkTask(ctx, t); err != nil {
		return "", time.Time{}, err
	}
	address, key := t.config.files()
	if key == "" {
		return "", time.Time{}, errors.New("credential_missing")
	}
	started := p.now()
	reader, writer := io.Pipe()
	form := multipart.NewWriter(writer)
	contentType := form.FormDataContentType()
	done := make(chan struct{})
	go func() {
		defer close(done)
		writer.CloseWithError(writeFileForm(form, filename, purpose, data, ttl))
	}()
	defer func() { _ = reader.Close(); <-done }()
	body, err := limitResponse(ctx, p.client, address+"/files", key, contentType, reader, 64<<10)
	if err != nil {
		return "", time.Time{}, err
	}
	var f struct {
		ID      string `json:"id"`
		Object  string `json:"object"`
		Bytes   *int64 `json:"bytes"`
		Created int64  `json:"created_at"`
		Expires int64  `json:"expires_at"`
		Purpose string `json:"purpose"`
	}
	if json.Unmarshal(body, &f) != nil || !strings.HasPrefix(f.ID, "file-api-") ||
		!asciiToken(strings.TrimPrefix(f.ID, "file-api-"), 128) || f.Object != "file" || f.Purpose != "" && f.Purpose != purpose {
		return "", time.Time{}, errors.New("invalid_file_response")
	}
	if f.Bytes == nil || *f.Bytes < 0 || requireOriginalSize && *f.Bytes != int64(len(data)) {
		return "", time.Time{}, errors.New("invalid_file_size")
	}
	if f.Created <= 0 || f.Created > 1<<40 || f.Expires != f.Created+int64(ttl/time.Second) {
		return "", time.Time{}, errors.New("invalid_file_expiration")
	}
	expires := time.Unix(f.Expires, 0)
	if limit := started.Add(ttl); limit.Before(expires) {
		expires = limit
	}
	if !p.now().Before(expires) {
		return "", time.Time{}, errors.New("remote_file_expired")
	}
	return f.ID, expires, nil
}

func writeFileForm(form *multipart.Writer, filename, purpose string, data []byte, ttl time.Duration) error {
	for _, field := range [][2]string{{"purpose", purpose}, {"expires_after[anchor]", "created_at"}, {"expires_after[seconds]", strconv.FormatInt(int64(ttl/time.Second), 10)}} {
		if err := form.WriteField(field[0], field[1]); err != nil {
			return err
		}
	}
	f, err := form.CreateFormFile("file", filename)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		return err
	}
	return form.Close()
}
