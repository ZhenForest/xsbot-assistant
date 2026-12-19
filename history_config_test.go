package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestHistoryConfigurationUpgradeAndLimits(t *testing.T) {
	h := &fakeHost{dir: t.TempDir()}
	previous := defaultConfig()
	previous.InputBudget = 49152
	previous.MaxTokens = 1024
	data, err := encode(previous, configLimit)
	if err != nil {
		t.Fatal(err)
	}
	var legacy map[string]json.RawMessage
	if err := json.Unmarshal(data, &legacy); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"max_rounds", "keep_rounds", "summary_tokens", "tool_memory"} {
		delete(legacy, key)
	}
	data, err = encode(legacy, configLimit)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeFile(filepath.Join(h.dir, "config.json"), data); err != nil {
		t.Fatal(err)
	}
	p := pluginForTest(t, h, nil, nil)
	ctx := context.Background()
	prior, err := p.managementConfig(ctx, previous.Revision)
	if err != nil || prior.MaxRounds != 40 || prior.KeepRounds != 4 || prior.SummaryTokens != 1024 || prior.InputBudget != 49152 {
		t.Fatalf("legacy settings = %#v, %v", prior, err)
	}
	if prior.ToolMemory != defaultToolMemory() {
		t.Fatalf("legacy tool memory = %+v", prior.ToolMemory)
	}
	saved := configureTest(t, p, func(f *configForm) {
		f.InputBudget = maxInputBudget
		f.MaxTokens = 65536
		f.MaxRounds, f.KeepRounds, f.SummaryTokens = 1000, 100, 32768
	})
	closeTestPlugin(t, p)
	p = pluginForTest(t, h, nil, nil)
	got, err := p.managementConfig(ctx, saved.Revision)
	if err != nil || got.InputBudget != 524288 || got.MaxTokens != 65536 || got.MaxRounds != 1000 ||
		got.KeepRounds != 100 || got.SummaryTokens != 32768 {
		t.Fatalf("saved settings = %#v, %v", got, err)
	}
	for _, invalid := range []func(*config){
		func(c *config) { c.InputBudget++ },
		func(c *config) { c.MaxTokens++ },
		func(c *config) { c.MaxRounds++ },
		func(c *config) { c.KeepRounds = c.MaxRounds },
		func(c *config) { c.SummaryTokens++ },
	} {
		candidate := *got
		invalid(&candidate)
		if p.validateConfig(&candidate) == nil {
			t.Fatalf("accepted invalid settings: %#v", candidate.serviceSettings)
		}
	}
}

func TestChatUsesConfiguredHistoryAndSummaryBudgets(t *testing.T) {
	h := &fakeHost{dir: t.TempDir()}
	summary := strings.Repeat("摘要", 8500)
	var requests atomic.Int64
	p := pluginForTest(t, h, nil, func(r *http.Request) (*http.Response, error) {
		var body struct {
			Messages  json.RawMessage `json:"messages"`
			MaxTokens int             `json:"max_tokens"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			return nil, err
		}
		messages := string(body.Messages)
		switch requests.Add(1) {
		case 1:
			if body.MaxTokens != 32768 || !strings.Contains(messages, "history-0899") || strings.Contains(messages, "history-0900") ||
				strings.Contains(messages, "reasoning_content") {
				t.Errorf("unexpected summarization request: max_tokens=%d, prefix boundary incorrect", body.MaxTokens)
			}
			return modelText(summary), nil
		case 2:
			if body.MaxTokens != 4096 || !strings.Contains(messages, summary) || !strings.Contains(messages, "history-0900") ||
				strings.Contains(messages, "history-0899") || strings.Contains(messages, "thinking to summarize") ||
				!strings.Contains(messages, "thinking to keep") {
				t.Errorf("unexpected chat request: max_tokens=%d, history or summary incorrect", body.MaxTokens)
			}
			return modelText("done"), nil
		default:
			return nil, fmt.Errorf("unexpected extra model request")
		}
	})
	cfg := configureTest(t, p, func(f *configForm) {
		f.Models[0].ModelKey = "simulated"
		f.Groups = []groupSettings{{ID: "103", Tools: "web_search"}}
		f.InputBudget, f.MaxTokens = 393216, 4096
		f.MaxRounds, f.KeepRounds, f.SummaryTokens = 1000, 100, 32768
	})
	m := emptyMemory()
	m.Revision = newID()
	for i := range 1000 {
		label := fmt.Sprintf("history-%04d", i)
		m.Entries = append(m.Entries, memoryEntry{ID: stableID(label), Kind: "chat",
			User: []memoryPart{{Type: "text", Text: label}}, Assistant: "previous reply"})
	}
	for i, reasoning := range []string{"thinking to summarize", "thinking to keep"} {
		m.Entries[899+i].Reasoning = &rememberedReasoning{Provider: cfg.reasoningProvider(), Final: &reasoning}
	}
	message := groupMessage(31, "current question")
	if err := p.writeMemory(message.Ref.Target, m, nil); err != nil {
		t.Fatal(err)
	}
	deliverTest(t, p, message)
	r := terminalRun(t, p, "103", stableID("chat:group-103:31"))
	if r.Status != "sent" || r.Memory != "memory_committed" || requests.Load() != 2 {
		t.Fatalf("unexpected chat result: %#v, model requests=%d", r, requests.Load())
	}
	saved, _, err := p.readMemory(message.Ref.Target)
	if err != nil || len(saved.Entries) != 101 || saved.Entries[0].ID != stableID("history-0900") || saved.Summary != summary {
		t.Fatalf("unexpected stored history: entries=%d, summary bytes=%d, err=%v", len(saved.Entries), len(saved.Summary), err)
	}
}
