package main

import (
	"context"
	"errors"
	"slices"
	"strings"
	"github.com/ZhenForest/xsbot-core/sdk"
)

const answerTextLimit = 64 << 10

// Files are resolved by the provider before delivery. Never interpret a model
// string as a path, URL or file identifier here.
type answerFile struct {
	Name  string `json:"name"`
	Bytes []byte `json:"bytes"`
}

type answerBlock struct {
	Text  string      `json:"text,omitempty"`
	Image []byte      `json:"image,omitempty"`
	File  *answerFile `json:"file,omitempty"`
	plain bool        // Refusal text must stay readable as text.
}
type answerContent []answerBlock

func (a answerContent) historyText() string {
	var parts []string
	for _, block := range a {
		switch {
		case block.File != nil:
			parts = append(parts, "[已发送文件："+block.File.Name+"]")
		case block.Image != nil:
			parts = append(parts, "[已发送图片]")
		default:
			parts = append(parts, block.Text)
		}
	}
	return strings.Join(parts, "\n")
}

func (r *pendingReply) setAnswer(content answerContent) error {
	// Keep the relative order within the rich message and within the files.
	// Two distinct files may have the same display name.
	var files answerContent
	body := content[:0]
	for _, part := range content {
		if f := part.File; f != nil {
			if part.Text != "" || part.Image != nil || len(f.Bytes) == 0 || !sdk.ValidFileName(f.Name) {
				return errors.New("invalid_file_output")
			}
			files = append(files, part)
		} else if part.Image != nil || strings.TrimSpace(part.Text) != "" {
			body = append(body, part)
		}
	}
	// Mixed output is already laid out. Keep each text block readable even
	// when the first text follows an image from a previous tool step.
	out := body[:0]
	for _, part := range body {
		if part.Image == nil && (len(body) > 1 || part.plain) {
			if first, rest, _ := strings.Cut(part.Text, "\n"); strings.TrimSpace(first) == renderMarker {
				part.Text = strings.TrimSpace(rest)
			}
			if part.Text == "" {
				continue
			}
		}
		out = append(out, part)
	}
	content = append(out, files...)
	if len(content) == 0 {
		return errors.New("invalid_output")
	}
	if len(files) > 0 || len(content) > 1 || content[0].Image != nil {
		r.media = content
	}
	text := content.historyText()
	if text == "" || len(text) > answerTextLimit {
		return errors.New("invalid_output")
	}
	r.Entry.Assistant = text
	return nil
}

type deliveryPlan [][]sdk.OutSegment

func (p *assistant) answerParts(ctx context.Context, t *task, g groupSettings, r *pendingReply) deliveryPlan {
	content := r.media
	if len(content) == 0 {
		content = answerContent{{Text: r.Entry.Assistant}}
	}
	n := slices.IndexFunc(content, func(b answerBlock) bool { return b.File != nil })
	if n < 0 {
		n = len(content)
	}
	var plan deliveryPlan
	var parts []sdk.OutSegment
	for _, block := range content[:n] {
		if block.Image != nil {
			parts = append(parts, sdk.OutSegment{Kind: sdk.Image, Image: &sdk.ImageSource{Bytes: block.Image}})
		} else if n == 1 && t.run.confirmedCount() == 0 {
			parts = append(parts, p.answerPart(ctx, t, g, block.Text))
		} else {
			parts = append(parts, sdk.OutSegment{Kind: sdk.Text, Text: block.Text})
		}
	}
	if len(parts) != 0 {
		plan = append(plan, replyParts(t.ref, parts...))
	}
	for _, block := range content[n:] {
		f := block.File
		plan = append(plan, []sdk.OutSegment{{Kind: sdk.File, File: &sdk.FileSource{Name: f.Name, Bytes: f.Bytes}}})
	}
	return plan
}

func replyParts(ref sdk.MessageRef, parts ...sdk.OutSegment) []sdk.OutSegment {
	if ref.ID == 0 {
		return parts
	}
	return append([]sdk.OutSegment{{Kind: sdk.Reply, Ref: &ref}}, parts...)
}
