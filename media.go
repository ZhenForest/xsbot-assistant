package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"slices"
	"strings"
	"time"
	"github.com/ZhenForest/xsbot-core/sdk"
)

const (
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
	if c.Protocol == "responses" {
		return sha256.Sum256([]byte(c.historyProvider()))
	}
	filesURL, filesKey := c.files()
	return sha256.Sum256([]byte(filesURL + "\x00" + filesKey + "\x00" + c.historyProvider()))
}

func (p *assistant) prepareChatParts(ctx context.Context, t *task, group groupSettings) ([]memoryPart, string, error) {
	if !group.AllowAttachments && slices.ContainsFunc(t.parts, isAttachmentPart) {
		return nil, "attachment", errors.New("attachments_disabled")
	}
	if t.config.Protocol == "responses" {
		return p.prepareResponsesParts(ctx, t)
	}
	return p.prepareDeepSeekParts(ctx, t)
}

// Retain bounded, expiring references for follow-up questions. The current
// request holds its own reference, so another group cannot evict its inputs.
func (p *assistant) cacheImage(key imageKey, upload uploadedImage) {
	p.imagesMu.Lock()
	defer p.imagesMu.Unlock()
	size := len(upload.Value)
	if size > imageCacheBytes {
		return
	}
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

func (p *assistant) imageValue(t *task, part memoryPart, current bool) string {
	if current {
		return part.Payload
	}
	if !t.config.Vision {
		return ""
	}
	p.imagesMu.Lock()
	img, ok := p.images[imageKey{t.run.Group, part.Mark}]
	p.imagesMu.Unlock()
	if ok && img.Provider == imageProvider(t.config.modelProfile) && p.now().Before(img.Expires) {
		return img.Value
	}
	return ""
}

func (p *assistant) modelContent(t *task, parts []memoryPart, current bool) any {
	if t.config.Protocol == "responses" {
		return p.responsesContent(t, parts, current)
	}
	return p.deepSeekContent(t, parts, current)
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

func imageFormat(data []byte, maxSide int) (string, error) {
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
	if w < 1 || h < 1 || maxSide > 0 && (w > maxSide || h > maxSide) {
		return "", errors.New("invalid_image_dimensions")
	}
	return format, nil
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
