package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"github.com/ZhenForest/xsbot-core/sdk"
)

const generatedFileCount = 5

// A task can span multiple Responses requests. Only completed calls in this
// task establish a container. Never reconstruct these IDs from history.
type responseCode struct {
	containers map[string]bool
	files      []responseCitation
}

func containerToken(id string) bool {
	return asciiToken(id, 160) && !strings.Contains(id, ".")
}

func (c *responseCode) remember(id string) {
	if c.containers == nil {
		c.containers = make(map[string]bool)
	}
	c.containers[id] = true
}

func (c *responseCode) collect(parts []responseContent) error {
	for _, part := range parts {
		for _, a := range part.Annotations {
			if a.Type != "container_file_citation" {
				continue
			}
			if !c.containers[a.ContainerID] || !containerToken(a.FileID) || len(a.Filename) > 512 || !sdk.ValidFileName(a.Filename) {
				return errors.New("invalid_container_file")
			}
			if slices.ContainsFunc(c.files, func(old responseCitation) bool {
				return old.ContainerID == a.ContainerID && old.FileID == a.FileID
			}) {
				continue
			}
			if len(c.files) >= generatedFileCount {
				return errors.New("too_many_generated_files")
			}
			c.files = append(c.files, a)
		}
	}
	return nil
}

// Presentation only. Neither a Markdown destination nor a bare path can
// authorize a download.
var sandboxLink = regexp.MustCompile(`(?i)!?\[[^\]\r\n]*\]\(\s*<?(?:sandbox:/|/mnt/data/)[^)\r\n]*\)|(?:<?sandbox:/|(^|[\s（(：:])<?/mnt/data/)[^\s<>()，。；！？]+>?`)

func cleanFileLinks(content answerContent, hasFiles bool) answerContent {
	replacement := "$1"
	if !hasFiles {
		replacement += "[未取得可发送的文件]"
	}
	out := content[:0]
	for _, b := range content {
		if b.Text != "" && sandboxLink.MatchString(b.Text) {
			b.Text = strings.TrimSpace(sandboxLink.ReplaceAllString(b.Text, replacement))
			if b.Text == "" || hasFiles && b.Text == renderMarker {
				continue
			}
		}
		out = append(out, b)
	}
	return out
}

// The container API shares the selected Responses origin and credential.
// The assistant's HTTP client rejects redirects. No signed URLs go to Core.
func (p *assistant) containerGet(ctx context.Context, t *task, endpoint string, limit int) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if t.config.Protocol != "responses" || !p.toolGranted(t, codeInterpreterToolName) {
		return nil, context.Canceled
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, t.config.ModelURL+endpoint, nil)
	if err != nil {
		return nil, errors.New("invalid_container_request")
	}
	req.Header.Set("Authorization", "Bearer "+t.config.ModelKey)
	res, err := p.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("container_download_failed")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, errors.New("container_download_failed")
	}
	if res.ContentLength > int64(limit) {
		return nil, errors.New("invalid_container_file_size")
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, int64(limit)+1))
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil || len(data) == 0 || len(data) > limit {
		return nil, errors.New("invalid_container_file_size")
	}
	return data, nil
}

func (p *assistant) downloadResponseFiles(ctx context.Context, t *task) (answerContent, error) {
	remaining := generatedMediaBytes - t.run.Usage.imageBytes
	var files answerContent
	for _, a := range t.code.files {
		endpoint := "/containers/" + a.ContainerID + "/files/" + a.FileID
		raw, err := p.containerGet(ctx, t, endpoint, 64<<10)
		if err != nil {
			return nil, err
		}
		var metadata struct {
			ID          string `json:"id"`
			Object      string `json:"object"`
			ContainerID string `json:"container_id"`
			Source      string `json:"source"`
			Bytes       int    `json:"bytes"`
		}
		if json.Unmarshal(raw, &metadata) != nil || metadata.Object != "container.file" ||
			metadata.ID != a.FileID || metadata.ContainerID != a.ContainerID || metadata.Source != "assistant" || metadata.Bytes <= 0 {
			return nil, errors.New("invalid_container_file")
		}
		if metadata.Bytes > remaining {
			return nil, errors.New("file_output_too_large")
		}
		data, err := p.containerGet(ctx, t, endpoint+"/content", metadata.Bytes)
		if err != nil {
			return nil, err
		}
		if len(data) != metadata.Bytes {
			return nil, errors.New("invalid_container_file_size")
		}
		remaining -= len(data)
		files = append(files, answerBlock{File: &answerFile{Name: a.Filename, Bytes: data}})
	}
	t.run.Usage.Files = len(files)
	return files, nil
}
