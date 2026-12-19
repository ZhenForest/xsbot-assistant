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
	info, err := inspectAttachment(file.name, data)
	if err != nil {
		return out, err
	}
	partType := "attachment"
	if info.image {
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
	} else if t.config.Protocol == "deepseek" && t.config.Model != "deepseek-flash" {
		return out, errors.New("attachment_model_unsupported")
	}
	out = memoryPart{Type: partType, Text: fmt.Sprintf("\n[文件附件：%q]\n", file.name)}
	if t.config.Protocol == "responses" {
		if info.mime == "" {
			return memoryPart{}, errors.New("attachment_format_unsupported")
		}
		out.Filename = firstNonempty(strings.TrimSuffix(file.name, path.Ext(file.name)), "document") + info.ext
		out.Payload = dataURL(info.mime, data)
		return out, nil
	}
	// Files may report a converted size for non-image user_data.
	out.Payload, _, err = p.uploadFile(ctx, t, file.name, info.purpose, data, attachmentTTL, info.image || info.purpose != "user_data")
	return out, err
}

type attachmentInfo struct {
	purpose, ext, mime string
	image              bool
}

// Recognize the bytes once. A missing MIME here means the type is only
// supported by the Files service. Never reinterpret binary content as text.
func inspectAttachment(name string, data []byte) (attachmentInfo, error) {
	const rich = "rich_layout_recognition"
	const plain = "user_data"
	if len(data) == 0 {
		return attachmentInfo{}, errors.New("attachment_empty")
	}
	ext := strings.ToLower(path.Ext(name))
	sniffed := http.DetectContentType(data)
	switch sniffed {
	case "image/jpeg", "image/png", "image/gif", "image/webp":
		return attachmentInfo{purpose: plain, mime: sniffed, image: true}, nil
	case "application/pdf":
		return attachmentInfo{rich, ".pdf", sniffed, false}, nil
	case "image/bmp":
		if len(data) >= 14 && bytes.Equal(data[6:10], []byte{0, 0, 0, 0}) {
			return attachmentInfo{purpose: rich}, nil
		}
	}
	switch {
	case bytes.HasPrefix(data, []byte("II\x2a\x00")), bytes.HasPrefix(data, []byte("MM\x00\x2a")), bytes.HasPrefix(data, []byte("II\x2b\x00")), bytes.HasPrefix(data, []byte("MM\x00\x2b")):
		return attachmentInfo{purpose: rich}, nil
	case sniffed == "application/zip":
		const office = "application/vnd.openxmlformats-officedocument."
		switch zipAttachmentExtension(data) {
		case ".docx":
			return attachmentInfo{rich, ".docx", office + "wordprocessingml.document", false}, nil
		case ".pptx":
			return attachmentInfo{rich, ".pptx", office + "presentationml.presentation", false}, nil
		case ".xlsx":
			return attachmentInfo{plain, ".xlsx", office + "spreadsheetml.sheet", false}, nil
		case ".epub":
			return attachmentInfo{purpose: plain}, nil
		}
	case bytes.HasPrefix(data, []byte("\xd0\xcf\x11\xe0\xa1\xb1\x1a\xe1")):
		switch ext {
		case ".doc":
			return attachmentInfo{rich, ext, "application/msword", false}, nil
		case ".ppt":
			return attachmentInfo{rich, ext, "application/vnd.ms-powerpoint", false}, nil
		case ".xls":
			return attachmentInfo{plain, ext, "application/vnd.ms-excel", false}, nil
		case ".docx", ".pptx":
			return attachmentInfo{purpose: rich}, nil
		case ".xlsx":
			return attachmentInfo{purpose: plain}, nil
		}
	case len(data) >= 78 && string(data[60:68]) == "BOOKMOBI":
		if ext != ".azw3" {
			return attachmentInfo{purpose: plain}, nil
		}
	case isTextAttachment(data, sniffed):
		mime := map[string]string{".csv": "text/csv", ".tsv": "text/tsv", ".json": "application/json", ".md": "text/markdown", ".html": "text/html", ".xml": "text/xml"}[ext]
		if mime == "" {
			ext, mime = ".txt", "text/plain"
		}
		return attachmentInfo{plain, ext, mime, false}, nil
	}
	return attachmentInfo{}, errors.New("attachment_format_unsupported")
}

func zipAttachmentExtension(data []byte) string {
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
	if files["[Content_Types].xml"] {
		switch {
		case files["word/document.xml"]:
			return ".docx"
		case files["ppt/presentation.xml"]:
			return ".pptx"
		case files["xl/workbook.xml"]:
			return ".xlsx"
		}
	}
	if files["epub"] && files["META-INF/container.xml"] {
		return ".epub"
	}
	return ""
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
		return "这份附件是图片。请管理员开启「图片理解」并选择支持图片的模型。"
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
