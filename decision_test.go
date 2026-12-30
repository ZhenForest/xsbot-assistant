package main

import (
	"reflect"
	"strings"
	"testing"
)

func decisionTestFile(name, data string) answerBlock {
	return answerBlock{File: &answerFile{Name: name, Bytes: []byte(data)}}
}

func TestParseDecisionSpeech(t *testing.T) {
	for _, tc := range []struct {
		name    string
		content answerContent
		maxRef  int
		quote   int
		want    answerContent
	}{
		{
			name:    "plain speech",
			content: answerContent{{Text: "[SAY]\n大家好"}},
			maxRef:  5,
			want:    answerContent{{Text: "大家好"}},
		},
		{
			name:    "quoted speech",
			content: answerContent{{Text: "[SAY 17]\n八点，记得在南门集合。"}},
			maxRef:  17,
			quote:   17,
			want:    answerContent{{Text: "八点，记得在南门集合。"}},
		},
		{
			name:    "first and last reference",
			content: answerContent{{Text: "[SAY 1]\n我在"}},
			maxRef:  1,
			quote:   1,
			want:    answerContent{{Text: "我在"}},
		},
		{
			name:    "crlf",
			content: answerContent{{Text: "[SAY 2]\r\n第一行\r\n第二行"}},
			maxRef:  2,
			quote:   2,
			want:    answerContent{{Text: "第一行\r\n第二行"}},
		},
		{
			name: "quoted render markdown and latex",
			content: answerContent{{Text: "[SAY 17]\n[RENDER]\n# 完全平方公式\n\n" +
				"行内公式 $x^2+2x+1=(x+1)^2$，独立公式：\n\n" +
				"$$\na^2+b^2=c^2\n$$\n\n- 第一项\n- 第二项"}},
			maxRef: 17,
			quote:  17,
			want: answerContent{{Text: "[RENDER]\n# 完全平方公式\n\n" +
				"行内公式 $x^2+2x+1=(x+1)^2$，独立公式：\n\n" +
				"$$\na^2+b^2=c^2\n$$\n\n- 第一项\n- 第二项"}},
		},
		{
			name:    "render marked as disabled later",
			content: answerContent{{Text: "[SAY]\r\n[RENDER]\r\n## 标题\r\n**正文**"}},
			maxRef:  3,
			want:    answerContent{{Text: "[RENDER]\r\n## 标题\r\n**正文**"}},
		},
		{
			name:    "preserve body whitespace",
			content: answerContent{{Text: "[SAY]\n  缩进  \n"}},
			maxRef:  1,
			want:    answerContent{{Text: "  缩进  \n"}},
		},
		{
			name:    "marker only with image",
			content: answerContent{{Image: []byte("generated")}, {Text: "[SAY]"}},
			maxRef:  4,
			want:    answerContent{{Image: []byte("generated")}},
		},
		{
			name:    "image first then text",
			content: answerContent{{Image: []byte("first")}, {Image: []byte("second")}, {Text: "[SAY]\n图改好了"}},
			maxRef:  4,
			want:    answerContent{{Image: []byte("first")}, {Image: []byte("second")}, {Text: "图改好了"}},
		},
		{
			name:    "text image and file order",
			content: answerContent{{Text: "[SAY 3]\n图表和文件都在这里。"}, {Image: []byte("chart")}, decisionTestFile("同名.xlsx", "first"), decisionTestFile("同名.xlsx", "second")},
			maxRef:  3,
			quote:   3,
			want:    answerContent{{Text: "图表和文件都在这里。"}, {Image: []byte("chart")}, decisionTestFile("同名.xlsx", "first"), decisionTestFile("同名.xlsx", "second")},
		},
		{
			name:    "file only without body",
			content: answerContent{{Text: "[SAY]"}, decisionTestFile("报告.txt", "data")},
			maxRef:  4,
			want:    answerContent{decisionTestFile("报告.txt", "data")},
		},
		{
			name:    "file first marker last",
			content: answerContent{decisionTestFile("a.txt", "a"), decisionTestFile("b.txt", "b"), {Text: "[SAY]"}},
			maxRef:  2,
			want:    answerContent{decisionTestFile("a.txt", "a"), decisionTestFile("b.txt", "b")},
		},
		{
			name:    "quoted image only",
			content: answerContent{{Image: []byte("pic")}, {Text: "[SAY 2]"}},
			maxRef:  2,
			quote:   2,
			want:    answerContent{{Image: []byte("pic")}},
		},
		{
			name:    "speech mentioning marker inline",
			content: answerContent{{Text: "[SAY]\n标记 [PASS] 表示不发言。"}},
			maxRef:  1,
			want:    answerContent{{Text: "标记 [PASS] 表示不发言。"}},
		},
		{
			name:    "speech with markdown link labels",
			content: answerContent{{Text: "[SAY]\n[PASS](https://example.org) 是文档链接\n[SAY 2](https://example.org/doc)"}},
			maxRef:  2,
			want:    answerContent{{Text: "[PASS](https://example.org) 是文档链接\n[SAY 2](https://example.org/doc)"}},
		},
		{
			name:    "render link label is ordinary markdown",
			content: answerContent{{Text: "[SAY]\n[RENDER](https://example.org) 是文档链接"}},
			maxRef:  1,
			want:    answerContent{{Text: "[RENDER](https://example.org) 是文档链接"}},
		},
		{
			name:    "unnumbered when no references exist",
			content: answerContent{{Text: "[SAY]\n没有可引用消息"}},
			maxRef:  0,
			want:    answerContent{{Text: "没有可引用消息"}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseDecision(tc.content, tc.maxRef)
			if err != nil {
				t.Fatal(err)
			}
			if got.pass || got.quote != tc.quote || got.reason != "" || !reflect.DeepEqual(got.content, tc.want) {
				t.Fatalf("unexpected decision %#v", got)
			}
		})
	}
}

func TestParseDecisionPass(t *testing.T) {
	for _, tc := range []struct {
		name   string
		text   string
		reason string
	}{
		{name: "bare", text: "[PASS]"},
		{name: "reason", text: "[PASS]\n小余已经回答了集合时间。", reason: "小余已经回答了集合时间。"},
		{name: "crlf and trim reason", text: "[PASS]\r\n  没有合适的话  \r\n", reason: "没有合适的话"},
		{name: "blank reason", text: "[PASS]\n \n\t", reason: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseDecision(answerContent{{Text: tc.text}}, 9)
			if err != nil {
				t.Fatal(err)
			}
			if !got.pass || got.reason != tc.reason || got.quote != 0 || got.content != nil {
				t.Fatalf("unexpected decision %#v", got)
			}
		})
	}

	got, err := parseDecision(answerContent{{Text: "[PASS]\n"}, {Text: "补充的内部说明"}}, 9)
	if err != nil || !got.pass || got.reason != "补充的内部说明" || got.content != nil {
		t.Fatalf("unexpected multiline pass reason %#v, %v", got, err)
	}
}

func TestParseDecisionRejectsInvalid(t *testing.T) {
	for _, tc := range []struct {
		name    string
		content answerContent
		maxRef  int
	}{
		{name: "no content", content: nil, maxRef: 3},
		{name: "empty content", content: answerContent{}, maxRef: 3},
		{name: "only empty text", content: answerContent{{Text: "   "}}, maxRef: 3},
		{name: "no marker", content: answerContent{{Text: "直接回答"}}, maxRef: 3},
		{name: "render without decision", content: answerContent{{Text: "[RENDER]\n# 标题"}}, maxRef: 3},
		{name: "inline speech", content: answerContent{{Text: "[SAY] 直接回答"}}, maxRef: 3},
		{name: "inline quoted speech", content: answerContent{{Text: "[SAY 1] 直接回答"}}, maxRef: 3},
		{name: "lowercase", content: answerContent{{Text: "[say]\n直接回答"}}, maxRef: 3},
		{name: "missing space", content: answerContent{{Text: "[SAY1]\n直接回答"}}, maxRef: 3},
		{name: "wrong brackets", content: answerContent{{Text: "[SAY 1）\n直接回答"}}, maxRef: 3},
		{name: "inner trailing space", content: answerContent{{Text: "[SAY 1 ]\n直接回答"}}, maxRef: 3},
		{name: "double space", content: answerContent{{Text: "[SAY  1]\n直接回答"}}, maxRef: 3},
		{name: "zero reference", content: answerContent{{Text: "[SAY 0]\n直接回答"}}, maxRef: 3},
		{name: "leading zero reference", content: answerContent{{Text: "[SAY 01]\n直接回答"}}, maxRef: 3},
		{name: "negative reference", content: answerContent{{Text: "[SAY -1]\n直接回答"}}, maxRef: 3},
		{name: "signed reference", content: answerContent{{Text: "[SAY +1]\n直接回答"}}, maxRef: 3},
		{name: "decimal reference", content: answerContent{{Text: "[SAY 1.0]\n直接回答"}}, maxRef: 3},
		{name: "out of range reference", content: answerContent{{Text: "[SAY 4]\n直接回答"}}, maxRef: 3},
		{name: "huge reference", content: answerContent{{Text: "[SAY 999999999999999999999999999999999999]\n直接回答"}}, maxRef: 3},
		{name: "numbered without references", content: answerContent{{Text: "[SAY 1]\n直接回答"}}, maxRef: 0},
		{name: "numbered with negative max", content: answerContent{{Text: "[SAY 1]\n直接回答"}}, maxRef: -1},
		{name: "plain speech with negative max", content: answerContent{{Text: "[SAY]\n直接回答"}}, maxRef: -1},
		{name: "empty speech", content: answerContent{{Text: "[SAY]"}}, maxRef: 3},
		{name: "whitespace speech", content: answerContent{{Text: "[SAY]\n \r\n\t"}}, maxRef: 3},
		{name: "empty render body", content: answerContent{{Text: "[SAY]\n[RENDER]"}}, maxRef: 3},
		{name: "whitespace render body", content: answerContent{{Text: "[SAY]\n[RENDER]\n   "}}, maxRef: 3},
		{name: "render before decision", content: answerContent{{Text: "[RENDER]\n[SAY]\n正文"}}, maxRef: 3},
		{name: "speech then pass", content: answerContent{{Text: "[SAY]\n正文\n[PASS]"}}, maxRef: 3},
		{name: "speech then numbered speech", content: answerContent{{Text: "[SAY]\n正文\n[SAY 1]\n再来"}}, maxRef: 3},
		{name: "speech then pass line", content: answerContent{{Text: "[SAY]\n正文\n[PASS]\n理由"}}, maxRef: 3},
		{name: "speech then render and pass", content: answerContent{{Text: "[SAY]\n[RENDER]\n# 标题\n[PASS]"}}, maxRef: 3},
		{name: "speech then inline marker line", content: answerContent{{Text: "[SAY]\n正文\n[SAY 1] 再来"}}, maxRef: 3},
		{name: "speech then malformed numbered marker", content: answerContent{{Text: "[SAY]\n正文\n[SAY 1"}}, maxRef: 3},
		{name: "two markers first line", content: answerContent{{Text: "[SAY] [PASS]\n正文"}}, maxRef: 3},
		{name: "two speech markers first line", content: answerContent{{Text: "[SAY 1] [SAY 2]\n正文"}}, maxRef: 3},
		{name: "leading blank line", content: answerContent{{Text: "\n[SAY]\n正文"}}, maxRef: 3},
		{name: "leading text before marker block", content: answerContent{{Text: "说明"}, {Text: "[SAY]\n正文"}}, maxRef: 3},
		{name: "pass with image", content: answerContent{{Text: "[PASS]\n不参与"}, {Image: []byte("pic")}}, maxRef: 3},
		{name: "pass with file", content: answerContent{{Text: "[PASS]"}, decisionTestFile("报告.txt", "data")}, maxRef: 3},
		{name: "pass with inline render line", content: answerContent{{Text: "[PASS]\n不参与\n[RENDER]\n# 标题"}}, maxRef: 3},
		{name: "pass with render", content: answerContent{{Text: "[PASS]\n[RENDER]\n# 标题"}}, maxRef: 3},
		{name: "pass with reason and speech", content: answerContent{{Text: "[PASS]\n已有人回答\n[SAY 1]\n补充"}}, maxRef: 3},
		{name: "pass with second marker line", content: answerContent{{Text: "[PASS]\n理由\n[SAY]"}}, maxRef: 3},
		{name: "pass with numbered reference", content: answerContent{{Text: "[PASS 1]\n理由"}}, maxRef: 3},
		{name: "pass with reference in reason", content: answerContent{{Text: "[PASS]\n理由\n[PASS 1]"}}, maxRef: 3},
		{name: "pass reason same line", content: answerContent{{Text: "[PASS] 理由"}}, maxRef: 3},
		{name: "pure file with reference", content: answerContent{{Text: "[SAY 2]"}, decisionTestFile("报告.txt", "data")}, maxRef: 3},
		{name: "only media without marker", content: answerContent{{Image: []byte("pic")}, decisionTestFile("报告.txt", "data")}, maxRef: 3},
		{name: "refusal with pass marker", content: answerContent{{Text: "[PASS]\n不能回答", plain: true}}, maxRef: 3},
		{name: "refusal with speech marker", content: answerContent{{Text: "[SAY]\n不能回答", plain: true}}, maxRef: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseDecision(tc.content, tc.maxRef)
			if err == nil || err.Error() != "invalid_decision" {
				t.Fatalf("want invalid_decision, got decision=%#v err=%v", got, err)
			}
			if !reflect.DeepEqual(got, decision{}) {
				t.Fatalf("invalid decision exposed partial result %#v", got)
			}
		})
	}
}

func TestParseDecisionDoesNotMutateInput(t *testing.T) {
	original := answerContent{
		{Text: "[SAY 2]\n[RENDER]\n# 标题\n正文"},
		{Image: []byte("image")},
		decisionTestFile("a.txt", "file"),
	}
	before := make(answerContent, len(original))
	copy(before, original)
	got, err := parseDecision(original, 2)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(original, before) {
		t.Fatalf("input mutated: %#v", original)
	}
	if got.content[0].Text != "[RENDER]\n# 标题\n正文" {
		t.Fatalf("marker removed incorrectly: %#v", got.content[0].Text)
	}
	if len(got.content) != len(before) || !reflect.DeepEqual(got.content[1:], before[1:]) {
		t.Fatalf("media or files changed: %#v", got.content)
	}
}

func TestDecisionPromptCoversProtocol(t *testing.T) {
	for _, want := range []string{
		"[SAY]", "[SAY 编号]", "[PASS]", "首行", "下一行",
		"1 到本轮最大编号", "0",
		"群成员看不到", "内部群记忆", "图片、文件",
	} {
		if !strings.Contains(decisionPrompt, want) {
			t.Errorf("decisionPrompt missing %q", want)
		}
	}
}
