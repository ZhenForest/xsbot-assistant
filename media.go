package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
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
	imageLimit      = 20 << 20
	maxInlineBytes  = 40 << 20
	imageCacheBytes = 64 << 20
	imageTTL        = 2 * time.Hour
)

type imageKey struct{ group, mark string }

type uploadedImage struct {
	Value    string
	Expires  time.Time
	Provider [32]byte
}

func imageProvider(c modelProfile) [32]byte {
	filesURL, filesKey := c.files()
	return sha256.Sum256([]byte(filesURL + "\x00" + filesKey + "\x00" + c.historyProvider()))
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
		p.cacheImage(imageKey{t.run.Group, mark}, upload)
		out = append(out, memoryPart{Type: "image", Mark: mark, Payload: upload.Value})
	}
	return out, "", nil
}

// Retain bounded, expiring references for follow-up questions. The current
// request holds its own reference, so another group cannot evict its inputs.
func (p *assistant) cacheImage(key imageKey, upload uploadedImage) {
	p.imagesMu.Lock()
	defer p.imagesMu.Unlock()
	size := len(upload.Value)
	now := p.now()
	for k, img := range p.images {
		if !now.Before(img.Expires) {
			delete(p.images, k)
		} else {
			size += len(img.Value)
		}
	}
	for size > imageCacheBytes || len(p.images) >= 4096 {
		var oldest imageKey
		var until time.Time
		for k, img := range p.images {
			if until.IsZero() || img.Expires.Before(until) {
				oldest, until = k, img.Expires
			}
		}
		if until.IsZero() {
			return
		}
		size -= len(p.images[oldest].Value)
		delete(p.images, oldest)
	}
	p.images[key] = upload
}

func (p *assistant) modelContent(t *task, parts []memoryPart, current bool) any {
	var blocks []modelPart
	var plain strings.Builder
	hasFiles := false
	provider := imageProvider(t.config.modelProfile)
	for _, part := range parts {
		text := part.Text
		if part.Type == "image" {
			if current && part.Payload != "" {
				blocks = append(blocks, modelPart{Type: "file", File: part.Payload})
				hasFiles = true
				continue
			}
			p.imagesMu.Lock()
			img, ok := p.images[imageKey{t.run.Group, part.Mark}]
			p.imagesMu.Unlock()
			if ok && img.Provider == provider && p.now().Before(img.Expires) && imageEnabled(t.config) {
				blocks = append(blocks, modelPart{Type: "file", File: img.Value})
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
			blocks = append(blocks, modelPart{Type: "file", File: part.Payload, Filename: part.Filename, Document: part.Type == "attachment"})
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
	if t.config.Protocol == "responses" {
		return uploadedImage{Value: dataURL("image/"+ext, data), Expires: p.now().Add(imageTTL), Provider: imageProvider(t.config.modelProfile)}, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	id, expires, err := p.uploadFile(ctx, t, "image."+ext, "user_data", data, imageTTL, true)
	if err != nil {
		return out, err
	}
	return uploadedImage{Value: id, Expires: expires, Provider: imageProvider(t.config.modelProfile)}, nil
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

func dataURL(mime string, data []byte) string {
	var b strings.Builder
	b.Grow(len(mime) + 13 + base64.StdEncoding.EncodedLen(len(data)))
	b.WriteString("data:" + mime + ";base64,")
	enc := base64.NewEncoder(base64.StdEncoding, &b)
	_, _ = enc.Write(data)
	_ = enc.Close()
	return b.String()
}

// Prefer current inputs and the newest pictures. Old large pictures must not
// make even subsequent text-only messages fail for the entire cache TTL.
func boundHistoryMedia(messages []modelMessage, hasCurrent bool) {
	bytesLeft, imagesLeft := maxInlineBytes, 8
	for i := len(messages) - 1; i >= 0; i-- {
		blocks, ok := messages[i].Content.([]modelPart)
		if !ok {
			continue
		}
		for j := len(blocks) - 1; j >= 0; j-- {
			b := &blocks[j]
			if b.Type != "file" {
				continue
			}
			if (!hasCurrent || i != len(messages)-1) && (len(b.File) > bytesLeft || imagesLeft <= 0) {
				*b = modelPart{Type: "text", Text: "[历史图片超出本轮预算]"}
				continue
			}
			bytesLeft -= len(b.File)
			if !b.Document {
				imagesLeft--
			}
		}
	}
}
