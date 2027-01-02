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
		want    answerContent
	}{
		{
			name:    "plain speech",
			content: answerContent{{Text: "[SAY]\n大家好"}},
			want:    answerContent{{Text: "大家好"}},
		},
		{
			name:    "crlf",
			content: answerContent{{Text: "[SAY]\r\n第一行\r\n第二行"}},
			want:    answerContent{{Text: "第一行\r\n第二行"}},
		},
		{
			name: "render markdown and latex",
			content: answerContent{{Text: "[SAY]\n[RENDER]\n# 完全平方公式\n\n" +
				"行内公式 $x^2+2x+1=(x+1)^2$，独立公式：\n\n" +
				"$$\na^2+b^2=c^2\n$$\n\n- 第一项\n- 第二项"}},
			want: answerContent{{Text: "[RENDER]\n# 完全平方公式\n\n" +
				"行内公式 $x^2+2x+1=(x+1)^2$，独立公式：\n\n" +
				"$$\na^2+b^2=c^2\n$$\n\n- 第一项\n- 第二项"}},
		},
		{
			name:    "preserve body whitespace",
			content: answerContent{{Text: "[SAY]\n  缩进  \n"}},
			want:    answerContent{{Text: "  缩进  \n"}},
		},
		{
			name:    "marker only with image",
			content: answerContent{{Image: []byte("generated")}, {Text: "[SAY]"}},
			want:    answerContent{{Image: []byte("generated")}},
		},
		{
			name:    "image first then text",
			content: answerContent{{Image: []byte("first")}, {Image: []byte("second")}, {Text: "[SAY]\n图改好了"}},
			want:    answerContent{{Image: []byte("first")}, {Image: []byte("second")}, {Text: "图改好了"}},
		},
		{
			name:    "text image and file order",
			content: answerContent{{Text: "[SAY]\n图表和文件都在这里。"}, {Image: []byte("chart")}, decisionTestFile("同名.xlsx", "first"), decisionTestFile("同名.xlsx", "second")},
			want:    answerContent{{Text: "图表和文件都在这里。"}, {Image: []byte("chart")}, decisionTestFile("同名.xlsx", "first"), decisionTestFile("同名.xlsx", "second")},
		},
		{
			name:    "file only without body",
			content: answerContent{{Text: "[SAY]"}, decisionTestFile("报告.txt", "data")},
			want:    answerContent{decisionTestFile("报告.txt", "data")},
		},
		{
			name:    "file first marker last",
			content: answerContent{decisionTestFile("a.txt", "a"), decisionTestFile("b.txt", "b"), {Text: "[SAY]"}},
			want:    answerContent{decisionTestFile("a.txt", "a"), decisionTestFile("b.txt", "b")},
		},
		{
			name:    "speech mentioning marker inline",
			content: answerContent{{Text: "[SAY]\n标记 [PASS] 表示不发言。"}},
			want:    answerContent{{Text: "标记 [PASS] 表示不发言。"}},
		},
		{
			name:    "speech with markdown link labels",
			content: answerContent{{Text: "[SAY]\n[PASS](https://example.org) 是文档链接\n[SAY 2](https://example.org/doc)"}},
			want:    answerContent{{Text: "[PASS](https://example.org) 是文档链接\n[SAY 2](https://example.org/doc)"}},
		},
		{
			name:    "render link label is ordinary markdown",
			content: answerContent{{Text: "[SAY]\n[RENDER](https://example.org) 是文档链接"}},
			want:    answerContent{{Text: "[RENDER](https://example.org) 是文档链接"}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseDecision(tc.content)
			if err != nil {
				t.Fatal(err)
			}
			if got.pass || got.reason != "" || !reflect.DeepEqual(got.content, tc.want) {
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
			got, err := parseDecision(answerContent{{Text: tc.text}})
			if err != nil {
				t.Fatal(err)
			}
			if !got.pass || got.reason != tc.reason || got.content != nil {
				t.Fatalf("unexpected decision %#v", got)
			}
		})
	}

	got, err := parseDecision(answerContent{{Text: "[PASS]\n"}, {Text: "补充的内部说明"}})
	if err != nil || !got.pass || got.reason != "补充的内部说明" || got.content != nil {
		t.Fatalf("unexpected multiline pass reason %#v, %v", got, err)
	}
}

func TestParseDecisionRejectsInvalid(t *testing.T) {
	for _, tc := range []struct {
		name    string
		content answerContent
	}{
		{name: "no content", content: nil},
		{name: "empty content", content: answerContent{}},
		{name: "only empty text", content: answerContent{{Text: "   "}}},
		{name: "no marker", content: answerContent{{Text: "直接回答"}}},
		{name: "render without decision", content: answerContent{{Text: "[RENDER]\n# 标题"}}},
		{name: "inline speech", content: answerContent{{Text: "[SAY] 直接回答"}}},
		{name: "numbered speech", content: answerContent{{Text: "[SAY 1]\n直接回答"}}},
		{name: "inline numbered speech", content: answerContent{{Text: "[SAY 1] 直接回答"}}},
		{name: "zero numbered speech", content: answerContent{{Text: "[SAY 0]\n直接回答"}}},
		{name: "leading zero numbered speech", content: answerContent{{Text: "[SAY 01]\n直接回答"}}},
		{name: "negative numbered speech", content: answerContent{{Text: "[SAY -1]\n直接回答"}}},
		{name: "signed numbered speech", content: answerContent{{Text: "[SAY +1]\n直接回答"}}},
		{name: "decimal numbered speech", content: answerContent{{Text: "[SAY 1.0]\n直接回答"}}},
		{name: "huge numbered speech", content: answerContent{{Text: "[SAY 999999999999999999999999999999999999]\n直接回答"}}},
		{name: "malformed numbered speech", content: answerContent{{Text: "[SAY 1 ]\n直接回答"}}},
		{name: "lowercase", content: answerContent{{Text: "[say]\n直接回答"}}},
		{name: "missing space", content: answerContent{{Text: "[SAY1]\n直接回答"}}},
		{name: "wrong brackets", content: answerContent{{Text: "[SAY 1）\n直接回答"}}},
		{name: "empty speech", content: answerContent{{Text: "[SAY]"}}},
		{name: "whitespace speech", content: answerContent{{Text: "[SAY]\n \r\n\t"}}},
		{name: "empty render body", content: answerContent{{Text: "[SAY]\n[RENDER]"}}},
		{name: "whitespace render body", content: answerContent{{Text: "[SAY]\n[RENDER]\n   "}}},
		{name: "render before decision", content: answerContent{{Text: "[RENDER]\n[SAY]\n正文"}}},
		{name: "speech then pass", content: answerContent{{Text: "[SAY]\n正文\n[PASS]"}}},
		{name: "speech then pass line", content: answerContent{{Text: "[SAY]\n正文\n[PASS]\n理由"}}},
		{name: "speech then render and pass", content: answerContent{{Text: "[SAY]\n[RENDER]\n# 标题\n[PASS]"}}},
		{name: "speech then numbered speech", content: answerContent{{Text: "[SAY]\n正文\n[SAY 1]\n再来"}}},
		{name: "speech then inline numbered speech", content: answerContent{{Text: "[SAY]\n正文\n[SAY 1] 再来"}}},
		{name: "speech then second marker line", content: answerContent{{Text: "[SAY]\n正文\n[SAY]"}}},
		{name: "two markers first line", content: answerContent{{Text: "[SAY] [PASS]\n正文"}}},
		{name: "two speech markers first line", content: answerContent{{Text: "[SAY] [SAY]\n正文"}}},
		{name: "leading blank line", content: answerContent{{Text: "\n[SAY]\n正文"}}},
		{name: "leading text before marker block", content: answerContent{{Text: "说明"}, {Text: "[SAY]\n正文"}}},
		{name: "pass with image", content: answerContent{{Text: "[PASS]\n不参与"}, {Image: []byte("pic")}}},
		{name: "pass with file", content: answerContent{{Text: "[PASS]"}, decisionTestFile("报告.txt", "data")}},
		{name: "pass with inline render line", content: answerContent{{Text: "[PASS]\n不参与\n[RENDER]\n# 标题"}}},
		{name: "pass with render", content: answerContent{{Text: "[PASS]\n[RENDER]\n# 标题"}}},
		{name: "pass with reason and speech", content: answerContent{{Text: "[PASS]\n已有人回答\n[SAY]\n补充"}}},
		{name: "pass with second marker line", content: answerContent{{Text: "[PASS]\n理由\n[SAY]"}}},
		{name: "pass reason same line", content: answerContent{{Text: "[PASS] 理由"}}},
		{name: "only media without marker", content: answerContent{{Image: []byte("pic")}, decisionTestFile("报告.txt", "data")}},
		{name: "refusal with pass marker", content: answerContent{{Text: "[PASS]\n不能回答", plain: true}}},
		{name: "refusal with speech marker", content: answerContent{{Text: "[SAY]\n不能回答", plain: true}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseDecision(tc.content)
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
		{Text: "[SAY]\n[RENDER]\n# 标题\n正文"},
		{Image: []byte("image")},
		decisionTestFile("a.txt", "file"),
	}
	before := make(answerContent, len(original))
	copy(before, original)
	got, err := parseDecision(original)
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
		"[SAY]", "[PASS]", "首行", "下一行",
		"群成员看不到", "内部群记忆", "图片、文件",
	} {
		if !strings.Contains(decisionPrompt, want) {
			t.Errorf("decisionPrompt missing %q", want)
		}
	}
}
