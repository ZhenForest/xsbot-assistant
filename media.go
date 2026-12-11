package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"mime/multipart"
	"strconv"
	"strings"
	"time"

	"github.com/ZhenForest/xsbot-core/sdk"
)

const (
	imageLimit = 20 << 20
	imageTTL   = 2 * time.Hour
)

type imageKey struct{ group, mark string }

type uploadedImage struct {
	ID       string
	Expires  time.Time
	Provider [32]byte
}

func imageProvider(c serviceSettings) [32]byte {
	filesURL, filesKey := c.files()
	return sha256.Sum256([]byte(filesURL + "\x00" + filesKey + "\x00" + c.ModelURL + "\x00" + c.ModelKey))
}

func imageEnabled(c *config) bool {
	return c.Vision && (c.Protocol != "deepseek" || c.Model == "deepseek-flash")
}

func (p *assistant) prepareChatParts(ctx context.Context, t *task, group groupSettings) ([]memoryPart, string, error) {
	attachments, images := 0, 0
	for _, part := range t.parts {
		if part.attachment != nil {
			attachments++
		}
		if part.image {
			images++
		}
	}
	if attachments > 0 && !group.AllowAttachments {
		return nil, "attachment", errors.New("attachments_disabled")
	}
	if attachments > 1 {
		return nil, "attachment", errors.New("too_many_attachments")
	}
	out := make([]memoryPart, 0, len(t.parts))
	for _, part := range t.parts {
		if part.attachment != nil {
			file, err := p.prepareAttachment(ctx, t, *part.attachment, images)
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
		if !imageEnabled(t.config) {
			return nil, "media", errors.New("model_vision_unsupported")
		}
		upload, err := p.uploadImage(ctx, t, part.token)
		if err != nil {
			return nil, "media", err
		}
		mark := newID()
		p.imagesMu.Lock()
		for k, value := range p.images {
			if !p.now().Before(value.Expires) {
				delete(p.images, k)
			}
		}
		if len(p.images) >= 4096 {
			p.imagesMu.Unlock()
			return nil, "media", errors.New("image_index_full")
		}
		p.images[imageKey{t.run.Group, mark}] = upload
		p.imagesMu.Unlock()
		out = append(out, memoryPart{Type: "image", Mark: mark})
	}
	return out, "", nil
}

func (p *assistant) modelContent(t *task, parts []memoryPart, current bool) any {
	var blocks []modelPart
	var plain strings.Builder
	hasFiles := false
	provider := imageProvider(t.config.serviceSettings)
	for _, part := range parts {
		text := part.Text
		if part.Type == "image" {
			p.imagesMu.Lock()
			img, ok := p.images[imageKey{t.run.Group, part.Mark}]
			p.imagesMu.Unlock()
			if ok && img.Provider == provider && p.now().Before(img.Expires) && imageEnabled(t.config) {
				blocks = append(blocks, modelPart{Type: "file", File: img.ID})
				hasFiles = true
				continue
			}
			text = "[历史图片不可用]"
			if current {
				text = "[图片已失效]"
			}
		}
		plain.WriteString(text)
		blocks = append(blocks, modelPart{Type: "text", Text: text})
		if current && (part.Type == "attachment" || part.Type == "attachment_image") {
			blocks = append(blocks, modelPart{Type: "file", File: part.Mark, Document: part.Type == "attachment"})
			hasFiles = true
		}
	}
	if hasFiles {
		return blocks
	}
	return plain.String()
}

func (p *assistant) mediaData(ctx context.Context, token string, limit int64) ([]byte, error) {
	if token == "" {
		return nil, errors.New("media_reference_missing")
	}
	h, err := p.host.AcquireMedia(ctx, sdk.Resource{Token: token})
	if err != nil {
		for _, k := range []sdk.ErrorKind{sdk.MediaDisabled, sdk.Busy, sdk.NoSpace, sdk.TooLarge, sdk.Expired, sdk.Timeout, sdk.Revoked} {
			if sdk.HasKind(err, k) {
				return nil, errors.New(string(k))
			}
		}
		return nil, errors.New("media_acquire_failed")
	}
	defer h.Release()
	r, err := h.Reader()
	if err != nil {
		return nil, errors.New("media_reader_failed")
	}
	defer r.Close()
	stop := context.AfterFunc(ctx, func() { _ = r.Close() })
	defer stop()
	b, err := io.ReadAll(io.LimitReader(r, limit+1))
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, errors.New("media_read_failed")
	}
	if int64(len(b)) > limit {
		return nil, errors.New("media_too_large")
	}
	return b, nil
}

func imageFormat(data []byte) (string, error) {
	var w, h int
	invalid := errors.New("invalid_image_format")
	var format string
	if len(data) >= 20 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP" {
		if int64(binary.LittleEndian.Uint32(data[4:8]))+8 != int64(len(data)) {
			return "", invalid
		}
		size := int64(binary.LittleEndian.Uint32(data[16:20]))
		if size+20 > int64(len(data)) {
			return "", invalid
		}
		format = "webp"
		switch string(data[12:16]) {
		case "VP8X":
			if size != 10 {
				return "", invalid
			}
			w = 1 + int(data[24]) + int(data[25])<<8 + int(data[26])<<16
			h = 1 + int(data[27]) + int(data[28])<<8 + int(data[29])<<16
		case "VP8 ":
			if size < 10 || !bytes.Equal(data[23:26], []byte{0x9d, 0x01, 0x2a}) {
				return "", invalid
			}
			w, h = int(binary.LittleEndian.Uint16(data[26:28])&0x3fff), int(binary.LittleEndian.Uint16(data[28:30])&0x3fff)
		case "VP8L":
			if size < 5 || data[20] != 0x2f {
				return "", invalid
			}
			bits := binary.LittleEndian.Uint32(data[21:25])
			w, h = int(bits&0x3fff)+1, int((bits>>14)&0x3fff)+1
		default:
			return "", invalid
		}
	} else {
		cfg, f, err := image.DecodeConfig(bytes.NewReader(data))
		if err != nil {
			return "", invalid
		}
		w, h, format = cfg.Width, cfg.Height, f
	}
	if w < 1 || h < 1 || w > 8192 || h > 8192 {
		return "", errors.New("invalid_image_dimensions")
	}
	return format, nil
}

func (p *assistant) uploadImage(ctx context.Context, t *task, token string) (uploadedImage, error) {
	var out uploadedImage
	if err := p.checkTask(ctx, t); err != nil {
		return out, err
	}
	data, err := p.mediaData(ctx, token, imageLimit)
	if err != nil {
		return out, err
	}
	ext, err := imageFormat(data)
	if err != nil {
		return out, err
	}
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	id, expires, err := p.uploadFile(ctx, t, "image."+ext, "user_data", data, imageTTL, true)
	if err != nil {
		return out, err
	}
	return uploadedImage{ID: id, Expires: expires, Provider: imageProvider(t.config.serviceSettings)}, nil
}

func (p *assistant) uploadFile(ctx context.Context, t *task, filename, purpose string, data []byte, ttl time.Duration, requireOriginalSize bool) (string, time.Time, error) {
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
