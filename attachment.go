package main

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/ZhenForest/xsbot-core/sdk"
)

const (
	attachmentLimit = 20 << 20
	attachmentTTL   = time.Hour
)

type incomingAttachment struct {
	name, token string
	size        int64
}

func isAttachmentPart(part chatPart) bool { return part.attachment != nil }

func captureAttachment(segment sdk.Segment) incomingAttachment {
	file := incomingAttachment{name: "附件"}
	for _, key := range []string{"name", "file"} {
		if s := segment.Metadata[key].String; s != nil && *s != "" {
			name := path.Base(strings.ReplaceAll(*s, "\\", "/"))
			name = strings.TrimSpace(strings.Map(func(r rune) rune {
				if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
					return -1
				}
				return r
			}, name))
			if name != "" && name != "." && name != ".." && name != "/" {
				// Keep the end of a long name so the filename extension survives.
				for len(name) > 240 {
					_, size := utf8.DecodeRuneInString(name)
					name = name[size:]
				}
				file.name = strings.Clone(name)
				break
			}
		}
	}
	if size := segment.Metadata["file_size"].Integer; size != nil {
		file.size = *size
	}
	if segment.Resource != nil {
		file.token = strings.Clone(segment.Resource.Token)
	}
	return file
}

func (p *assistant) prepareAttachment(ctx context.Context, t *task, file incomingAttachment, images int) (memoryPart, error) {
	var out memoryPart
	if file.size > attachmentLimit {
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
	data, err := p.mediaData(ctx, file.token, attachmentLimit)
	if err != nil {
		return out, err
	}
	purpose, image, err := attachmentPurpose(file.name, data)
	if err != nil {
		return out, err
	}
	partType := "attachment"
	if image {
		if !imageEnabled(t.config) {
			return out, errors.New("attachment_vision_disabled")
		}
		if images >= 8 {
			return out, errors.New("image_budget_exhausted")
		}
		if _, err := imageFormat(data); err != nil {
			return out, err
		}
		partType = "attachment_image"
	} else if t.config.Protocol != "deepseek" || t.config.Model != "deepseek-flash" {
		return out, errors.New("attachment_model_unsupported")
	}
	// For non-image user_data, Files may report the size of the converted content.
	requireOriginalSize := image || purpose != "user_data"
	id, _, err := p.uploadFile(ctx, t, file.name, purpose, data, attachmentTTL, requireOriginalSize)
	if err != nil {
		return out, err
	}
	return memoryPart{Type: partType, Text: fmt.Sprintf("\n[文件附件：%q]\n", file.name), Mark: id}, nil
}

func attachmentPurpose(name string, data []byte) (purpose string, image bool, err error) {
	unsupported := errors.New("attachment_format_unsupported")
	const rich = "rich_layout_recognition"
	const userData = "user_data"
	if len(data) == 0 {
		return "", false, errors.New("attachment_empty")
	}
	sniffed := http.DetectContentType(data)
	switch sniffed {
	case "image/jpeg", "image/png", "image/gif", "image/webp":
		return userData, true, nil
	case "application/pdf":
		return rich, false, nil
	case "image/bmp":
		if len(data) >= 14 && bytes.Equal(data[6:10], []byte{0, 0, 0, 0}) {
			return rich, false, nil
		}
	}
	switch {
	case bytes.HasPrefix(data, []byte("II\x2a\x00")),
		bytes.HasPrefix(data, []byte("MM\x00\x2a")),
		bytes.HasPrefix(data, []byte("II\x2b\x00")),
		bytes.HasPrefix(data, []byte("MM\x00\x2b")):
		return rich, false, nil
	case sniffed == "application/zip":
		if purpose := zipAttachmentPurpose(data); purpose != "" {
			return purpose, false, nil
		}
	case bytes.HasPrefix(data, []byte("\xd0\xcf\x11\xe0\xa1\xb1\x1a\xe1")):
		// Older Office formats and encrypted OOXML share the compound-file signature.
		switch strings.ToLower(path.Ext(name)) {
		case ".doc", ".docx", ".ppt", ".pptx":
			return rich, false, nil
		case ".xls", ".xlsx":
			return userData, false, nil
		}
	case len(data) >= 78 && string(data[60:68]) == "BOOKMOBI":
		if !strings.EqualFold(path.Ext(name), ".azw3") {
			return userData, false, nil
		}
	default:
		if isTextAttachment(data, sniffed) {
			return userData, false, nil
		}
	}
	return "", false, unsupported
}

func zipAttachmentPurpose(data []byte) string {
	archive, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return ""
	}
	files := map[string]bool{}
	for _, file := range archive.File {
		switch file.Name {
		case "[Content_Types].xml", "word/document.xml", "ppt/presentation.xml", "xl/workbook.xml", "META-INF/container.xml":
			files[file.Name] = true
		case "mimetype":
			const epub = "application/epub+zip"
			if file.UncompressedSize64 != uint64(len(epub)) {
				continue
			}
			reader, err := file.Open()
			if err != nil {
				continue
			}
			body, err := io.ReadAll(io.LimitReader(reader, int64(len(epub)+1)))
			_ = reader.Close()
			files["epub"] = err == nil && string(body) == epub
		}
	}
	switch {
	case files["[Content_Types].xml"] && (files["word/document.xml"] || files["ppt/presentation.xml"]):
		return "rich_layout_recognition"
	case files["[Content_Types].xml"] && files["xl/workbook.xml"], files["epub"] && files["META-INF/container.xml"]:
		return "user_data"
	default:
		return ""
	}
}

func isTextAttachment(data []byte, sniffed string) bool {
	if strings.HasPrefix(sniffed, "text/plain; charset=utf-16") {
		return len(data) > 2 && len(data)%2 == 0
	}
	if !strings.HasPrefix(sniffed, "text/") {
		return false
	}
	// Keep the original encoding. Reject control bytes that indicate binary
	// content, including when the sniffed prefix is entirely text.
	for _, b := range data {
		if b < 32 && b != '\t' && b != '\r' && b != '\n' && b != '\f' {
			return false
		}
	}
	return len(bytes.TrimSpace(data)) > 0
}

func attachmentFailureText(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return "读取或解析附件超时。请尝试发送较小的文件。"
	}
	switch err.Error() {
	case "attachments_disabled":
		return "本群尚未开启「允许解析文件附件」。"
	case "too_many_attachments":
		return "一次只能读取一份文件。请单独回复想提问的那份附件。"
	case "attachment_vision_disabled":
		return "这份附件是图片。请管理员开启「按 Files 协议理解图片」并选择支持图片的模型。"
	case "attachment_model_unsupported":
		return "读取这类附件需要使用 DeepSeek 协议的 deepseek-flash 模型。"
	case "attachment_format_unsupported":
		return "这份附件的文件格式暂不支持。"
	case "attachment_empty":
		return "这份附件是空文件。请确认文件后重新发送。"
	case "media_too_large", string(sdk.TooLarge), "http_413":
		return "这份附件超过文件大小上限。请拆成更小的文件后重发。"
	case "http_400":
		return "文件服务无法解析这份附件。请检查文件是否损坏、设有打开密码，或超过解析限制。"
	case "http_408", "http_504", string(sdk.Timeout):
		return "读取或解析附件超时。请尝试发送较小的文件。"
	case "http_429", "http_503", string(sdk.Busy):
		return "文件服务暂时繁忙，请稍后再试。"
	case "attachment_model_rejected":
		return "模型无法使用这份附件。文件展开后可能超出对话容量，请尝试拆分文件或缩小提问范围。"
	case "media_reference_missing", string(sdk.Expired), string(sdk.Revoked):
		return "这份附件的引用已不可用。请重新发送文件后再提问。"
	case "invalid_image_format", "invalid_image_dimensions", "image_budget_exhausted":
		return "这张图片无法读取，或本轮的图片数量已达上限。请重新发送后再试。"
	default:
		return "这次无法读取附件。请重新发送文件，或请管理员查看运行详情。"
	}
}
