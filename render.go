package main

import (
	"context"
	"embed"
	"encoding/json"
	"io/fs"
	"strings"
	"sync"
	"github.com/ZhenForest/xsbot-core/sdk"
)

const renderMarker = "[RENDER]"

//go:embed render/reply.html
var renderPage string

//go:embed render/*.js render/*.css render/fonts/*.woff2
var renderFS embed.FS

// The SDK borrows these read-only bytes only for the duration of a call.
var renderAssets = sync.OnceValues(func() (map[string][]byte, error) {
	assets := make(map[string][]byte)
	err := fs.WalkDir(renderFS, "render", func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		assets[strings.TrimPrefix(name, "render/")], err = renderFS.ReadFile(name)
		return err
	})
	return assets, err
})

func renderRequest(body string) (sdk.RenderRequest, error) {
	assets, err := renderAssets()
	if err != nil {
		return sdk.RenderRequest{}, err
	}
	// JSON escapes '<', '>' and '&', including any closing script tag.
	data, err := json.Marshal(body)
	if err != nil {
		return sdk.RenderRequest{}, err
	}
	return sdk.RenderRequest{HTML: strings.Replace(renderPage, "__BODY_JSON__", string(data), 1), Assets: assets, Width: 540, Scale: 2}, nil
}

// Keep the original markers in history and transform only the outgoing message.
func (p *assistant) answerTextParts(ctx context.Context, t *task, g groupSettings, answer string) []sdk.OutSegment {
	first, body, _ := strings.Cut(answer, "\n")
	if strings.TrimSpace(first) != renderMarker {
		return mentionParts(answer)
	}
	if strings.TrimSpace(body) == "" {
		return []sdk.OutSegment{{Kind: sdk.Text, Text: "渲染失败"}}
	}
	if !g.AllowRender || ctx.Err() != nil {
		return mentionParts(body)
	}
	// A bitmap cannot notify anyone. Keep names in place in the Markdown
	// and send the native mentions immediately before the image.
	var markdown strings.Builder
	var mentions []sdk.OutSegment
	for _, part := range mentionParts(body) {
		if part.Kind == sdk.Mention {
			mentions = append(mentions, part)
			markdown.WriteString("@" + decimal(part.UserID))
		} else {
			markdown.WriteString(part.Text)
		}
	}
	req, err := renderRequest(markdown.String())
	if err == nil {
		var data []byte
		data, err = p.host.RenderHTML(ctx, req)
		if err == nil && len(data) > 0 {
			return append(mentions, sdk.OutSegment{Kind: sdk.Image, Image: &sdk.ImageSource{Bytes: data}})
		}
	}
	if ctx.Err() == nil {
		reason := "invalid_output"
		if e, ok := err.(*sdk.Error); ok {
			reason = string(e.Kind)
		}
		p.host.Log("WARN", "render_failed "+t.run.ID+" "+reason)
	}
	return mentionParts("渲染失败\n" + body)
}
