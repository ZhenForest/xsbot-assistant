package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"
	"github.com/ZhenForest/xsbot-core/sdk"
)

const (
	longTermMemoryLimit  = 64 << 10
	longTermOutlineLimit = 1024
)

type outlinePosition struct {
	digest, before string
}

type longTermContext struct {
	revision, outline, before string
	// A model must see a refreshed snapshot before acting on it. Calls in
	// the same response were all generated against the previous revision.
	usableFrom int
}

// Called under stateMu. nil skips version checks while unauthorized. An
// unreadable document has no valid revision and invalidates every snapshot.
func (p *assistant) taskDocument(t *task) *sdk.Document {
	if !p.toolGranted(t, longTermMemoryToolName) {
		return nil
	}
	doc, _, _ := p.readLongTerm(t.target)
	return &doc
}

func (p *assistant) prepareLongTerm(t *task) *sdk.Document {
	p.stateMu.Lock()
	defer p.stateMu.Unlock()
	doc := p.taskDocument(t)
	if doc == nil {
		return nil
	}
	t.longTerm.revision = doc.Revision
	if doc.Revision == "" {
		t.longTerm.outline = "【本群长期记忆暂不可用，请勿依赖旧资料】"
	} else {
		t.longTerm.outline = memoryReference(doc.Content)
	}
	pos := p.outlines[t.run.Group]
	if pos.digest == stableID(t.longTerm.outline) {
		t.longTerm.before = pos.before
	}
	return doc
}

// Only the final history after compression determines the actual position.
func (p *assistant) pinOutline(t *task, c conversation) {
	if c.outline == "" || c.outlineAt != len(c.history.Entries) {
		return
	}
	p.stateMu.Lock()
	defer p.stateMu.Unlock()
	if p.toolGranted(t, longTermMemoryToolName) {
		p.outlines[t.run.Group] = outlinePosition{stableID(c.outline), t.run.ID}
	}
}

func (p *assistant) longTermPath(target sdk.Target) string {
	return filepath.Join(p.dir, "long_term_memory", conversationKey(target)+".md")
}

func longTermDocument(target sdk.Target, content string) sdk.Document {
	return sdk.Document{Key: conversationKey(target), Revision: stableID(content), Content: content}
}

// As for chat memory, a nil byte slice denotes a missing file, not an empty one.
func (p *assistant) readLongTerm(target sdk.Target) (sdk.Document, []byte, error) {
	b, err := readFile(p.longTermPath(target), longTermMemoryLimit)
	if errors.Is(err, os.ErrNotExist) {
		return longTermDocument(target, ""), nil, nil
	}
	if err != nil || !utf8.Valid(b) {
		return sdk.Document{}, nil, errors.New("长期记忆不可读、超过 64 KiB 或不是 UTF-8，请检查原文件")
	}
	return longTermDocument(target, string(b)), b, nil
}

// Both editors hold stateMu from authorization through the final replacement.
// The bool reports an actual replacement, including uncertain durability.
func (p *assistant) updateLongTerm(target sdk.Target, revision string, edit func(string) (string, error)) (sdk.Document, bool, error) {
	doc, old, err := p.readLongTerm(target)
	if err != nil {
		return sdk.Document{}, false, err
	}
	if doc.Revision != revision {
		return sdk.Document{}, false, sdk.ErrDocumentConflict
	}
	content, err := edit(doc.Content)
	if err != nil {
		return sdk.Document{}, false, err
	}
	if len(content) > longTermMemoryLimit || !utf8.ValidString(content) {
		return sdk.Document{}, false, errors.New("长期记忆须为不超过 64 KiB 的 UTF-8 文本")
	}
	if content == doc.Content {
		return doc, false, nil
	}
	path := p.longTermPath(target)
	if old != nil {
		if err := writeFile(path+".bak", old); err != nil {
			return sdk.Document{}, false, errors.New("长期记忆备份失败，未写入")
		}
	}
	if err := writeFile(path, []byte(content)); err != nil {
		if errors.Is(err, errUncertainWrite) {
			return sdk.Document{}, true, errors.New("长期记忆保存结果不确定，请先重新读取核对，勿重复追加")
		}
		return sdk.Document{}, false, errors.New("长期记忆写入失败")
	}
	return longTermDocument(target, content), true, nil
}

type memoryHeading struct {
	start, level int // byte position in the original Markdown, including indentation
	title        string
}

func memoryHeadings(markdown string) []memoryHeading {
	var headings []memoryHeading
	var fence string
	pos := 0
	for line := range strings.SplitAfterSeq(markdown, "\n") {
		start := pos
		pos += len(line)
		line = strings.TrimRight(line, "\r\n \t")
		s := strings.TrimLeft(line, " ")
		if s == "" || len(line)-len(s) > 3 {
			continue
		}
		if fence != "" {
			if strings.HasPrefix(s, fence) && strings.Trim(s, fence[:1]) == "" {
				fence = ""
			}
			continue
		}
		ch := s[0]
		if ch != '#' && ch != '~' && ch != '`' {
			continue
		}
		n := 1
		for n < len(s) && s[n] == ch {
			n++
		}
		if ch != '#' {
			if n >= 3 && (ch == '~' || !strings.Contains(s[n:], s[:1])) {
				fence = s[:n]
			}
			continue
		}
		if n > 6 || n == len(s) || s[n] != ' ' && s[n] != '\t' {
			continue
		}
		title := s[n:]
		if tail := strings.TrimRight(title, "#"); strings.HasSuffix(tail, " ") || strings.HasSuffix(tail, "\t") {
			title = tail
		}
		if title = strings.TrimSpace(title); title != "" {
			headings = append(headings, memoryHeading{start, n, title})
		}
	}
	return headings
}

func memoryOutline(markdown string) string {
	var out strings.Builder
	for i, h := range memoryHeadings(markdown) {
		fmt.Fprintf(&out, "%s%d %s\n", strings.Repeat("  ", h.level-1), i+1, h.title)
	}
	return strings.TrimSuffix(out.String(), "\n")
}

func memoryReference(markdown string) string {
	const header = "【本群长期记忆目录，仅供查阅】\n"
	outline := memoryOutline(markdown)
	if outline == "" {
		if markdown == "" {
			return header + "（空文档）"
		}
		return header + "（无标题，可读取全文）"
	}
	text := []rune(header + outline)
	if len(text) <= longTermOutlineLimit {
		return string(text)
	}
	const suffix = "\n（目录已截短，可用 section=\"outline\" 读取完整目录）"
	return string(text[:longTermOutlineLimit-utf8.RuneCountInString(suffix)]) + suffix
}

func memoryRange(markdown string, section int) (int, int, error) {
	if section == 0 {
		return 0, len(markdown), nil
	}
	headings := memoryHeadings(markdown)
	if section < 1 || section > len(headings) {
		return 0, 0, errors.New("章节不存在，请重新读取目录")
	}
	h := headings[section-1]
	for _, next := range headings[section:] {
		if next.level <= h.level {
			return h.start, next.start, nil
		}
	}
	return h.start, len(markdown), nil
}
