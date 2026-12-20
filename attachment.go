package main

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"
	"unicode"
	"unicode/utf8"
	"github.com/ZhenForest/xsbot-core/sdk"
)

type incomingAttachment struct {
	name, token string
	size        int64
}

func attachmentLabel(name string) string { return fmt.Sprintf("\n[文件附件：%q]\n", name) }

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
		case "Index/Document.iwa", "index.xml", "index.apxl", "index.xml.gz", "index.apxl.gz":
			files["iwork"] = true
		case "mimetype":
			if file.UncompressedSize64 > 80 {
				continue
			}
			reader, err := file.Open()
			if err != nil {
				continue
			}
			body, err := io.ReadAll(io.LimitReader(reader, 81))
			_ = reader.Close()
			if err == nil {
				switch string(body) {
				case "application/epub+zip":
					files["epub"] = true
				case "application/vnd.oasis.opendocument.text":
					files["odt"] = true
				}
			}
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
	if files["odt"] {
		return ".odt"
	}
	if files["iwork"] {
		return ".iwork"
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
	case "animated_gif":
		return "模型仅支持静态 GIF。请改发单帧图片。"
	case "invalid_pcm":
		return "PCM 需要单声道 16 位小端音频。请在文件名中标明采样率，例如 voice.16000.pcm，或改发 WAV。"
	case "video_vision_disabled":
		return "读取视频文件需要开启图片理解并选择支持视频的模型。"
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
		return "模型无法使用本轮附件。请检查模型和中转站是否支持相应格式，或尝试减少文件、拆分内容。"
	case "media_reference_missing", string(sdk.Expired), string(sdk.Revoked):
		return "这份附件的引用已不可用。请重新发送文件后再提问。"
	case "invalid_image_format", "invalid_image_dimensions", "image_budget_exhausted":
		return "这张图片无法读取，或本轮的图片数量已达上限。请重新发送后再试。"
	default:
		return "这次无法读取附件。请重新发送文件，或请管理员查看运行详情。"
	}
}
