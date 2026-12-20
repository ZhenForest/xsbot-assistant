package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"path"
	"strings"
	"time"
)

// QQ voice and video segments never enter this path. WebM and MP4 containers
// can carry either modality. Use the audio track header or M4A designation.
func responsesAVType(name string, data []byte, detected string) string {
	ext := strings.ToLower(path.Ext(name))
	switch {
	case detected == "audio/wave":
		return "audio/wav"
	case detected == "audio/mpeg", ext == ".mp3" && len(data) > 2 && data[0] == 0xff && data[1]&0xe0 == 0xe0:
		return "audio/mpeg"
	case detected == "application/ogg":
		return "audio/ogg"
	case len(data) >= 12 && string(data[4:8]) == "ftyp":
		switch {
		case ext == ".m4a" || string(data[8:12]) == "M4A ":
			return "audio/mp4"
		case ext == ".mov":
			return "video/quicktime"
		case ext == ".mp4" || ext == ".m4v" || detected == "video/mp4":
			return "video/mp4"
		}
	case bytes.HasPrefix(data, []byte("\x1a\x45\xdf\xa3")):
		if ext == ".mkv" {
			return "video/x-matroska"
		}
		if ext == ".webm" {
			head := data[:min(len(data), 1<<20)]
			if bytes.Contains(head, []byte("V_VP")) || bytes.Contains(head, []byte("V_AV1")) {
				return "video/webm"
			}
			return "audio/webm"
		}
	case detected == "video/avi" || detected == "video/x-msvideo":
		return "video/x-msvideo"
	case ext == ".pcm":
		return "audio/pcm"
	}
	return ""
}

// Only hosted video and audio too large to inline need a remote object.
// Its lifetime covers tool continuations, with a one-hour expiry as a backstop.
func (p *assistant) uploadResponseMedia(ctx context.Context, t *task, name, mediaType string, data []byte) (string, error) {
	if err := p.checkTask(ctx, t); err != nil {
		return "", err
	}
	var buf bytes.Buffer
	form := multipart.NewWriter(&buf)
	for _, field := range [][2]string{{"purpose", "user_data"}, {"expires_after[anchor]", "created_at"}, {"expires_after[seconds]", "3600"}} {
		if err := form.WriteField(field[0], field[1]); err != nil {
			return "", err
		}
	}
	header := textproto.MIMEHeader{}
	header.Set("Content-Disposition", mime.FormatMediaType("form-data", map[string]string{"name": "file", "filename": name}))
	header.Set("Content-Type", mediaType)
	if _, err := form.CreatePart(header); err != nil {
		return "", err
	}
	split := buf.Len()
	if err := form.Close(); err != nil {
		return "", err
	}
	body := io.MultiReader(bytes.NewReader(buf.Bytes()[:split]), bytes.NewReader(data), bytes.NewReader(buf.Bytes()[split:]))
	raw, err := limitResponse(ctx, p.client, t.config.ModelURL+"/files", t.config.ModelKey, form.FormDataContentType(), body, 64<<10)
	if err != nil {
		return "", err
	}
	var file struct {
		ID      string `json:"id"`
		Object  string `json:"object"`
		Purpose string `json:"purpose"`
		Bytes   int    `json:"bytes"`
	}
	if json.Unmarshal(raw, &file) != nil || file.Object != "file" || !strings.HasPrefix(file.ID, "file-") || !asciiToken(file.ID, 160) {
		return "", errors.New("invalid_file_response")
	}
	t.responseUploads = append(t.responseUploads, file.ID)
	if file.Purpose != "user_data" || file.Bytes != len(data) {
		return "", errors.New("invalid_file_response")
	}
	return file.ID, nil
}

func (p *assistant) releaseResponseMedia(t *task) {
	if len(t.responseUploads) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, id := range t.responseUploads {
		req, err := http.NewRequestWithContext(ctx, http.MethodDelete, t.config.ModelURL+"/files/"+id, nil)
		if err != nil {
			continue
		}
		req.Header.Set("Authorization", "Bearer "+t.config.ModelKey)
		res, err := p.client.Do(req)
		if err == nil {
			res.Body.Close()
			if res.StatusCode == http.StatusOK || res.StatusCode == http.StatusNoContent || res.StatusCode == http.StatusNotFound {
				continue
			}
		}
		p.host.Log("WARN", "response_file_cleanup_failed")
	}
}
