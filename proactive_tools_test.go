package main

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestProactiveToolPrompt(t *testing.T) {
	for _, protocol := range []string{"deepseek", "responses"} {
		c := defaultConfig()
		c.modelProfile.Protocol = protocol
		allowed := []string{longTermMemoryToolName, scheduleToolName}
		normal := chatToolPrompt(&c, allowed, false)
		if normal != toolPrompt(&c, allowed) {
			t.Fatal("toolPrompt changed passive behavior")
		}
		if !strings.Contains(normal, longTermMemoryPrompt) || !strings.Contains(normal, "管理本群定时任务") ||
			strings.Contains(normal, longTermMemoryReadOnlyPrompt) || strings.Contains(normal, scheduleReadOnlyPrompt) {
			t.Fatalf("%s passive prompt: %s", protocol, normal)
		}
		proactive := chatToolPrompt(&c, allowed, true)
		if !strings.Contains(proactive, "【当前可用能力】") || !strings.Contains(proactive, longTermMemoryReadOnlyPrompt) ||
			!strings.Contains(proactive, scheduleReadOnlyPrompt) {
			t.Fatalf("%s proactive prompt missing read-only guidance: %s", protocol, proactive)
		}
		for _, text := range []string{"可自主记录、更新、删除和整理", "管理本群定时任务", "修改前核对原文"} {
			if strings.Contains(proactive, text) {
				t.Fatalf("%s proactive prompt kept write guidance %q: %s", protocol, text, proactive)
			}
		}
		if empty := chatToolPrompt(&c, nil, true); empty != "" {
			t.Fatalf("%s proactive prompt without tools: %s", protocol, empty)
		}
	}
}

func TestProactiveScheduleToolReadOnly(t *testing.T) {
	p, clock, _ := newScheduleTest(t, &fakeHost{dir: t.TempDir()}, nil, scheduleForm{Remaining: 5})
	ctx := context.Background()
	cfg, err := p.managementConfig(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	passive := &task{run: runRecord{Origin: "chat", Group: "103"}, config: cfg.forGroup("103"), messageAt: clock.now()}
	seed, err := p.invokeTool(ctx, passive, newID(), scheduleToolName, `{"action":"create","name":"proactive-read-only","prompt":"keep","schedule":{"type":"once","after_minutes":30}}`)
	if err != nil || !strings.Contains(seed, `"success":true`) {
		t.Fatalf("seed schedule: %s %v", seed, err)
	}
	before, err := p.managementConfig(ctx, "")
	if err != nil || len(before.Schedules) != 2 {
		t.Fatal(before.Schedules, err)
	}
	planIndex := slices.IndexFunc(before.Schedules, func(s schedule) bool { return s.Name == "proactive-read-only" })
	if planIndex < 0 {
		t.Fatal("seed schedule missing")
	}
	plan := before.Schedules[planIndex]
	beforeSchedules := slices.Clone(before.Schedules)
	proactive := &task{run: runRecord{Origin: "chat", Trigger: "proactive", Group: "103"}, config: before.forGroup("103"), messageAt: clock.now()}
	if !proactive.proactive() {
		t.Fatal("proactive task not recognized")
	}
	call := func(args string) string {
		t.Helper()
		out, err := p.invokeTool(ctx, proactive, newID(), scheduleToolName, args)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	if listed := call(`{"action":"list"}`); !strings.Contains(listed, `"success":true`) || !strings.Contains(listed, plan.ID) {
		t.Fatalf("proactive list: %s", listed)
	}
	if got := call(`{"action":"get","id":"` + plan.ID + `"}`); !strings.Contains(got, `"success":true`) || !strings.Contains(got, `"prompt":"keep"`) {
		t.Fatalf("proactive get: %s", got)
	}
	for _, args := range []string{
		`{"action":"create","name":"new","prompt":"x","schedule":{"type":"once","after_minutes":5}}`,
		`{"action":"update","id":"` + plan.ID + `","remaining_runs":2}`,
		`{"action":"enable","id":"` + plan.ID + `"}`,
		`{"action":"disable","id":"` + plan.ID + `"}`,
		`{"action":"delete","id":"` + plan.ID + `"}`,
	} {
		if got := call(args); !strings.Contains(got, `"success":false`) || !strings.Contains(got, `"not_authorized"`) {
			t.Fatalf("proactive %s = %s", args, got)
		}
	}
	after, err := p.managementConfig(ctx, "")
	if err != nil || !slices.Equal(after.Schedules, beforeSchedules) {
		t.Fatal("schedule list changed", after.Schedules, err)
	}
	if updated := callNormal(t, ctx, p, after, clock.now(), `{"action":"update","id":"`+plan.ID+`","remaining_runs":3}`); !strings.Contains(updated, `"success":true`) {
		t.Fatalf("passive update after proactive denial: %s", updated)
	}
}

func callNormal(t *testing.T, ctx context.Context, p *assistant, cfg *config, at time.Time, args string) string {
	t.Helper()
	passive := &task{run: runRecord{Origin: "chat", Group: "103"}, config: cfg.forGroup("103"), messageAt: at}
	out, err := p.invokeTool(ctx, passive, newID(), scheduleToolName, args)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestProactiveLongTermMemoryToolReadOnly(t *testing.T) {
	h := &fakeHost{dir: t.TempDir()}
	p := pluginForTest(t, h, nil, nil)
	ctx := context.Background()
	cfg := configureTest(t, p, func(f *configForm) {
		f.Groups = []groupSettings{{ID: "103", Tools: longTermMemoryToolName}, {ID: "104"}}
	})
	const original = "# 群约定\n周五集合\n"
	saveLongTermTest(t, p, original)
	proactive := &task{
		target: groupMessage(1, "").Ref.Target,
		run:    runRecord{Origin: "chat", Trigger: "proactive", Group: "103"},
		config: cfg.forGroup("103"),
	}
	if !proactive.proactive() {
		t.Fatal("proactive task not recognized")
	}
	p.prepareLongTerm(proactive)
	call := func(args string) string {
		t.Helper()
		out, err := p.invokeTool(ctx, proactive, newID(), longTermMemoryToolName, args)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	if got := call(`{"action":"read","section":"outline"}`); !strings.Contains(got, `"status":"ok"`) || !strings.Contains(got, "1 群约定") {
		t.Fatalf("proactive outline: %s", got)
	}
	if got := call(`{"action":"read"}`); !strings.Contains(got, `"status":"ok"`) || !strings.Contains(got, "周五集合") {
		t.Fatalf("proactive read: %s", got)
	}
	for _, args := range []string{
		`{"action":"edit","old_text":"周五集合","new_text":"周六集合"}`,
		`{"action":"edit","old_text":"","new_text":"新增"}`,
	} {
		if got := call(args); got != toolError("not_authorized") {
			t.Fatalf("proactive %s = %s", args, got)
		}
	}
	if doc := readLongTermTest(t, p, "103"); doc.Content != original {
		t.Fatalf("proactive edit changed document: %q", doc.Content)
	}
	passive := &task{
		target: groupMessage(1, "").Ref.Target,
		run:    runRecord{Origin: "chat", Group: "103"},
		config: cfg.forGroup("103"),
	}
	p.prepareLongTerm(passive)
	out, err := p.invokeTool(ctx, passive, newID(), longTermMemoryToolName, `{"action":"edit","old_text":"周五集合","new_text":"周六集合"}`)
	if err != nil || !strings.Contains(out, `"status":"ok"`) {
		t.Fatalf("passive edit after proactive denial: %s %v", out, err)
	}
	if doc := readLongTermTest(t, p, "103"); doc.Content != "# 群约定\n周六集合\n" {
		t.Fatalf("passive edit failed: %q", doc.Content)
	}
	revoked := configureTest(t, p, func(f *configForm) {
		f.Groups = []groupSettings{{ID: "103"}}
	})
	proactive.config = revoked.forGroup("103")
	if got := call(`{"action":"read"}`); got != toolError("not_authorized") {
		t.Fatalf("proactive read after revocation: %s", got)
	}
}

func TestProactiveToolsRespectExistingGrants(t *testing.T) {
	h := &fakeHost{dir: t.TempDir()}
	p := pluginForTest(t, h, nil, nil)
	ctx := context.Background()
	cfg := configureTest(t, p, func(f *configForm) {
		f.Groups = []groupSettings{{ID: "103", Tools: weatherToolName}}
	})
	proactive := &task{
		target: groupMessage(1, "").Ref.Target,
		run:    runRecord{Origin: "chat", Trigger: "proactive", Group: "103"},
		config: cfg.forGroup("103"),
	}
	scheduleOut, err := p.invokeTool(ctx, proactive, newID(), scheduleToolName, `{"action":"list"}`)
	if err != nil || scheduleOut != toolError("not_authorized") {
		t.Fatalf("ungranted schedule: %s %v", scheduleOut, err)
	}
	memoryOut, err := p.invokeTool(ctx, proactive, newID(), longTermMemoryToolName, `{"action":"read"}`)
	if err != nil || memoryOut != toolError("not_authorized") {
		t.Fatalf("ungranted memory: %s %v", memoryOut, err)
	}
}

func TestProactiveToolResultsStayValidJSON(t *testing.T) {
	p, clock, _ := newScheduleTest(t, &fakeHost{dir: t.TempDir()}, nil, scheduleForm{Remaining: 5})
	ctx := context.Background()
	cfg, _ := p.managementConfig(ctx, "")
	plan := cfg.Schedules[0]
	proactive := &task{run: runRecord{Origin: "chat", Trigger: "proactive", Group: "103"}, config: cfg.forGroup("103"), messageAt: clock.now()}
	for _, args := range []string{`{"action":"list"}`, `{"action":"get","id":"` + plan.ID + `"}`, `{"action":"delete","id":"` + plan.ID + `"}`} {
		out, err := p.invokeTool(ctx, proactive, newID(), scheduleToolName, args)
		if err != nil || !json.Valid([]byte(out)) {
			t.Fatalf("%s: %q %v", args, out, err)
		}
	}
}
