package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"reflect"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"github.com/ZhenForest/xsbot-core/sdk"
)

func memoryModelCalls(gpt bool, calls ...toolCall) *http.Response {
	if !gpt {
		return deepSeekMemoryCalls(calls...)
	}
	var items []map[string]string
	for _, call := range calls {
		items = append(items, map[string]string{"type": "function_call", "call_id": call.ID, "name": call.Function.Name, "arguments": call.Function.Args})
	}
	b, _ := json.Marshal(items)
	return jsonResponse(fmt.Sprintf(`{"status":"completed","output":%s}`, b))
}

func configureMemoryChat(t *testing.T, p *assistant, gpt bool) {
	t.Helper()
	configureTest(t, p, func(f *configForm) {
		f.Models[0].ModelKey = "offline"
		f.Models = append(f.Models, relayProfile())
		f.Groups = []groupSettings{{ID: "103", Tools: longTermMemoryToolName}}
		if gpt {
			f.Groups[0].Profile = "relay"
		}
	})
}

func TestLongTermMemoryOutlineAfterCurrentMessage(t *testing.T) {
	for _, gpt := range []bool{true, false} {
		t.Run(fmt.Sprint("responses=", gpt), func(t *testing.T) {
			packet := func(items []json.RawMessage) []byte { data, _ := json.Marshal(items); return data }
			var requests [][]json.RawMessage
			var tools json.RawMessage
			h := &fakeHost{dir: t.TempDir()}
			tr := func(r *http.Request) (*http.Response, error) {
				var body struct {
					Input    []json.RawMessage
					Messages []json.RawMessage
					Tools    json.RawMessage
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					return nil, err
				}
				if tools == nil {
					tools = body.Tools
				}
				if !bytes.Equal(tools, body.Tools) || !bytes.Contains(tools, []byte(longTermMemoryToolName)) {
					t.Error("tool declaration changed")
				}
				req := body.Messages
				if gpt {
					req = body.Input
				}
				requests = append(requests, req)
				if len(requests) == 1 {
					return memoryModelCalls(gpt, memoryToolCall("lookup", `{"action":"read","section":2}`)), nil
				}
				if gpt {
					return responseText("[SAY]\n收到"), nil
				}
				return modelText("[SAY]\n收到"), nil
			}
			p := pluginForTest(t, h, nil, tr)
			configureMemoryChat(t, p, gpt)
			const original = "# 活动\n## 周末\n隐含正文"
			saveLongTermTest(t, p, original)
			turn := func(id int64, title string) []json.RawMessage {
				t.Helper()
				start := len(requests)
				r := webTurn(t, p, id)
				if r.Memory != "memory_committed" || len(requests) == start {
					t.Fatal(r)
				}
				req := requests[start]
				if len(req) < 2 || !bytes.Contains(req[len(req)-2], []byte("发言者")) ||
					!bytes.Contains(req[len(req)-1], []byte(`"role":"user"`)) || !bytes.Contains(req[len(req)-1], []byte(title)) ||
					bytes.Count(packet(req), []byte("【本群长期记忆目录")) != 1 {
					t.Fatalf("turn %d: expected one outline after the current message: %s", id, req)
				}
				return req
			}
			initial := turn(1, "2 周末")
			if len(initial) != 3 || bytes.Contains(packet(initial), []byte("隐含正文")) || len(requests) != 2 {
				t.Fatal("unexpected first request")
			}
			if !bytes.Contains(initial[0], []byte("默认不查阅")) || !bytes.Contains(tools, []byte("已有信息足够时不要调用 read")) {
				t.Fatal("missing read guidance in system prompt or tool declaration")
			}
			continued := requests[1]
			if len(continued) != len(initial)+2 || !reflect.DeepEqual(initial, continued[:len(initial)]) ||
				!bytes.Contains(continued[len(continued)-1], []byte("隐含正文")) {
				t.Fatalf("expected call and result appended after the outline: %s", continued)
			}
			second := turn(2, "2 周末")
			third := turn(3, "2 周末")
			if !bytes.Contains(packet(second), []byte("隐含正文")) || len(third) != len(second)+2 ||
				!reflect.DeepEqual(second[:len(second)-2], third[:len(second)-2]) ||
				!bytes.Contains(third[len(second)-2], []byte("[消息 3]")) || bytes.Contains(third[len(second)-2], []byte("本次找你的消息")) {
				t.Fatal("prior history changed or the previous request was not numbered")
			}
			saveLongTermTest(t, p, original+"已改")
			body := turn(4, "2 周末")
			if !bytes.Contains(packet(body), []byte("expired")) || bytes.Contains(packet(body), []byte("隐含正文")) {
				t.Fatal("old page survived")
			}
			saveLongTermTest(t, p, "# 新目录\n新正文")
			if bytes.Contains(packet(turn(5, "1 新目录")), []byte("2 周末")) {
				t.Fatal("old outline survived")
			}
			turn(6, "1 新目录")
			closeTestPlugin(t, p)
			p = pluginForTest(t, h, nil, tr)
			turn(7, "1 新目录")
			m := readChatMemoryTest(t, p, "103")
			b, _ := json.Marshal(m)
			if len(m.Entries) != 14 || bytes.Contains(b, []byte("本群长期记忆目录")) || bytes.Contains(b, []byte("隐含正文")) {
				t.Fatal("unexpected stored history")
			}
		})
	}
}

func TestLocalToolCallLimit(t *testing.T) {
	for _, tc := range []struct {
		name     string
		gpt      bool
		batches  []int
		executed int
	}{
		{"sequential", true, []int{1, 1, 1, 1, 1, 1, 1, 1, 1, 1}, 10},
		{"batch", false, []int{10}, 10},
		{"over_total", false, []int{10, 1}, 10},
		{"over_batch", true, []int{11}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := 0
			p := pluginForTest(t, &fakeHost{dir: t.TempDir()}, nil, func(*http.Request) (*http.Response, error) {
				if request < len(tc.batches) {
					calls := make([]toolCall, tc.batches[request])
					for i := range calls {
						calls[i] = memoryToolCall(fmt.Sprintf("read-%d-%d", request, i), `{"action":"read"}`)
					}
					request++
					return memoryModelCalls(tc.gpt, calls...), nil
				}
				if tc.gpt {
					return responseText("[SAY]\n完成"), nil
				}
				return modelText("[SAY]\n完成"), nil
			})
			configureMemoryChat(t, p, tc.gpt)
			saveLongTermTest(t, p, "# 章节\n正文")
			run := webTurn(t, p, 1)
			if run.Usage.Tools != tc.executed {
				t.Fatal(run)
			}
			if strings.HasPrefix(tc.name, "over_") {
				if run.ChatFailure != "tool:tool_budget_exhausted" {
					t.Fatal(run)
				}
				return
			}
			if run.Usage.Model != len(tc.batches)+1 || run.Memory != "memory_committed" {
				t.Fatal(run)
			}
			m := readChatMemoryTest(t, p, "103")
			if len(m.Entries) != 2 || m.Entries[1].Reasoning == nil || len(m.Entries[1].Reasoning.Steps) != len(tc.batches) {
				t.Fatal("incomplete tool history")
			}
		})
	}
}

func TestLongTermMemorySameTurnAndModelSwitch(t *testing.T) {
	const edit = `{ "action":"edit", "section":1, "old_text":"旧正文", "new_text":"新正文" }`
	calls := []toolCall{
		memoryToolCall("read-a", `{"action":"read"}`),
		memoryToolCall("edit-a", edit),
		memoryToolCall("read-b", `{"action":"read","section":1}`),
	}
	for _, gpt := range []bool{false, true} {
		t.Run(fmt.Sprint("responses=", gpt), func(t *testing.T) {
			var packets []string
			p := pluginForTest(t, &fakeHost{dir: t.TempDir()}, nil, func(r *http.Request) (*http.Response, error) {
				data, _ := io.ReadAll(r.Body)
				packets = append(packets, string(data))
				if len(packets) == 1 {
					return memoryModelCalls(gpt, calls...), nil
				}
				if strings.HasSuffix(r.URL.Path, "/responses") {
					return responseText("[SAY]\n好"), nil
				}
				return jsonResponse(`{"choices":[{"finish_reason":"stop","message":{"role":"assistant","reasoning_content":"private-thought","content":"[SAY]\n好"}}]}`), nil
			})
			configureMemoryChat(t, p, gpt)
			saveLongTermTest(t, p, "# 章节\n旧正文\n独有资料")
			if run := webTurn(t, p, 11); run.Usage.Tools != 3 || run.Memory != "memory_committed" {
				t.Fatal(run)
			}
			if !strings.Contains(packets[1], "旧正文") || strings.Count(packets[1], "独有资料") != 2 || strings.Contains(packets[1], "expired") {
				t.Fatal("continuation rewrote reads")
			}
			m := readChatMemoryTest(t, p, "103")
			step := m.Entries[1].Reasoning.Steps[0]
			if !reflect.DeepEqual(step.Calls, calls) || step.Results[0] != expiredToolResult || !strings.Contains(step.Results[1], "已保存") || !strings.Contains(step.Results[2], "新正文") {
				t.Fatal(step)
			}
			configureTest(t, p, func(f *configForm) {
				f.Groups[0].Profile = "relay"
				if gpt {
					f.Groups[0].Profile = ""
				}
			})
			if run := webTurn(t, p, 12); run.Usage.Tools != 0 || run.Memory != "memory_committed" {
				t.Fatal(run)
			}
			if data := packets[2]; !strings.Contains(data, "独有资料") || !strings.Contains(data, "edit-a") || !strings.Contains(data, "expired") || strings.Contains(data, "private-thought") {
				t.Fatal(data)
			}
			configureTest(t, p, func(f *configForm) { f.Groups[0].Tools = weatherToolName })
			webTurn(t, p, 13)
			if data := packets[3]; strings.Contains(data, "独有资料") || strings.Contains(data, "章节") || strings.Contains(data, "edit-a") || strings.Contains(data, longTermMemoryToolName) {
				t.Fatal("replayed after revocation", data)
			}
			saveLongTermTest(t, p, "# 章节\n管理员更新")
			configureTest(t, p, func(f *configForm) { f.Groups[0].Tools = longTermMemoryToolName })
			webTurn(t, p, 14)
			if data := packets[4]; strings.Contains(data, "独有资料") || strings.Count(data, "expired") != 2 || !strings.Contains(data, "edit-a") || strings.Index(data, "1 章节") < strings.Index(data, "edit-a") {
				t.Fatal("bad reauthorization", data)
			}
			if doc := readLongTermTest(t, p, "103"); doc.Content != "# 章节\n管理员更新" {
				t.Fatal("replay wrote file")
			}
		})
	}
}

func TestLongTermMemoryResponsesRetryAndUnknownSend(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := &fakeHost{dir: t.TempDir(), send: func(sdk.Target) (sdk.SendResult, error) { return sdk.SendResult{}, &sdk.Error{Kind: sdk.Timeout} }}
		var continuation []byte
		count := 0
		p := pluginForTest(t, h, nil, func(r *http.Request) (*http.Response, error) {
			data, _ := io.ReadAll(r.Body)
			count++
			switch count {
			case 1:
				return memoryModelCalls(true, memoryToolCall("write", `{"action":"edit","old_text":"","new_text":"# 活动\n周五"}`)), nil
			case 2:
				continuation = data
				return nil, io.ErrUnexpectedEOF
			default:
				if !bytes.Equal(continuation, data) || !bytes.Contains(data, []byte("已保存")) {
					t.Error("changed retry")
				}
				return responseText("[SAY]\n已保存"), nil
			}
		})
		configureMemoryChat(t, p, true)
		run := webTurn(t, p, 50)
		if run.Usage.Model != 3 || run.Usage.Tools != 1 || run.Status != "send_unknown" || len(readChatMemoryTest(t, p, "103").Entries) != 1 || readLongTermTest(t, p, "103").Content != "# 活动\n周五" {
			t.Fatal(run)
		}
	})
}

func TestLongTermMemoryCompressionAndBudget(t *testing.T) {
	var requests []string
	p := pluginForTest(t, &fakeHost{dir: t.TempDir()}, nil, func(r *http.Request) (*http.Response, error) {
		body, _ := io.ReadAll(r.Body)
		requests = append(requests, string(body))
		if strings.Contains(string(body), "请总结以上") {
			return modelText("摘要"), nil
		}
		return modelText("[SAY]\n回答"), nil
	})
	configureMemoryChat(t, p, false)
	saveLongTermTest(t, p, "# 标题\n不要注入")
	cfg := configureTest(t, p, func(f *configForm) { f.MaxRounds, f.KeepRounds = 2, 1 })
	for id := int64(1); id <= 4; id++ {
		if run := webTurn(t, p, id); run.Memory != "memory_committed" {
			t.Fatal(run)
		}
	}
	if len(requests) != 6 {
		t.Fatal(requests)
	}
	for _, i := range []int{2, 4} {
		if strings.Contains(requests[i], "标题") || strings.Contains(requests[i], longTermMemoryToolName) {
			t.Fatal("summary included long-term memory", requests[i])
		}
		if req := requests[i+1]; strings.Count(req, "1 标题") != 1 || strings.Index(req, "1 标题") < strings.LastIndex(req, "[发言者：") {
			t.Fatal("outline misplaced after compression", req)
		}
	}
	job := &task{target: groupMessage(1, "").Ref.Target, run: runRecord{Group: "103"}, config: cfg.forGroup("103")}
	p.prepareLongTerm(job)
	for _, gpt := range []bool{true, false} {
		if gpt {
			job.config.modelProfile = relayProfile()
		} else {
			job.config.modelProfile = cfg.Models[0]
		}
		c := chatConversation(job, cfg.Groups[0], emptyMemory(), []memoryPart{{Type: "text", Text: "问题"}})
		without := c
		without.outline = ""
		budget := sort.Search(4096, func(n int) bool { job.config.InputBudget = n; return p.fitsConversation(job, without) })
		job.config.InputBudget = budget
		if p.fitsConversation(job, c) || !p.fitsConversation(job, without) {
			t.Fatal("outline omitted from input budget")
		}
	}
}

func TestLongTermMemoryUnreadableBeforeBudget(t *testing.T) {
	var request string
	p := pluginForTest(t, &fakeHost{dir: t.TempDir()}, nil, func(r *http.Request) (*http.Response, error) {
		data, _ := io.ReadAll(r.Body)
		request = string(data)
		return modelText("[SAY]\n普通回答"), nil
	})
	configureMemoryChat(t, p, false)
	configureTest(t, p, func(f *configForm) { f.InputBudget = 4096; f.ToolMemory = toolMemorySettings{} })
	target := groupMessage(1, "").Ref.Target
	doc := saveLongTermTest(t, p, strings.Repeat("x", 6000))
	page, _ := longTermPage(doc.Content, doc.Revision, 0)
	step := historyStep(longTermMemoryToolName)
	step.Results[0] = string(page)
	m := emptyMemory()
	m.Revision = newID()
	m.Entries = []memoryEntry{historyEntry(p.now(), step)}
	if err := p.writeMemory(target, m, nil); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p.longTermPath(target), []byte{0xff}, 0600); err != nil {
		t.Fatal(err)
	}
	if run := webTurn(t, p, 22); run.Memory != "memory_committed" || !strings.Contains(request, "暂不可用") || !strings.Contains(request, "expired") || strings.Contains(request, doc.Content) {
		t.Fatal(run, request)
	}
}

func TestLongTermMemoryMixedHistory(t *testing.T) {
	var released atomic.Bool
	h := &fakeHost{dir: t.TempDir(), media: func(sdk.Resource) (sdk.MediaHandle, error) {
		return &fakeMedia{data: []byte("note"), released: &released}, nil
	}}
	count := 0
	p := pluginForTest(t, h, nil, func(r *http.Request) (*http.Response, error) {
		count++
		if count%2 == 0 {
			return responseText("[SAY]\n完成"), nil
		}
		calls := []toolCall{memoryToolCall("read", `{"action":"read"}`)}
		if count != 5 {
			other := toolCall{ID: "extra", Type: "function"}
			other.Function.Name, other.Function.Args = weatherToolName, `{}`
			if count == 3 {
				other.Function.Name, other.Function.Args = scheduleToolName, `{"action":"list"}`
			}
			calls = append(calls, other)
		}
		return memoryModelCalls(true, calls...), nil
	})
	configureMemoryChat(t, p, true)
	configureTest(t, p, func(f *configForm) {
		f.Groups[0].Tools = "get_weather,long_term_memory,manage_schedule"
		f.Groups[0].AllowAttachments = true
	})
	webTurn(t, p, 1)
	webTurn(t, p, 2)
	m := groupMessage(3, "文档")
	name := "note.txt"
	m.Segments = append(m.Segments, sdk.Segment{Kind: sdk.File, Resource: &sdk.Resource{Token: "note"}, Metadata: map[string]sdk.Scalar{"name": {String: &name}}})
	deliverTest(t, p, m)
	if run := terminalRun(t, p, "103", stableID("chat:group-103:3")); run.Memory != "memory_committed" {
		t.Fatal(run)
	}
	entries := readChatMemoryTest(t, p, "103").Entries
	if len(entries) != 6 || entries[1].Reasoning == nil || len(entries[1].Reasoning.Steps[0].Calls) != 2 || entries[3].Reasoning != nil || entries[5].Reasoning != nil || !released.Load() {
		t.Fatal(entries)
	}
}
