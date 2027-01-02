package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestLegacyWeatherSourcesRemoved(t *testing.T) {
	ctx := context.Background()
	h := &fakeHost{dir: t.TempDir()}
	legacy := struct {
		config
		Sources string `json:"weather_sources"`
	}{defaultConfig(), "uapi,open-meteo"}
	legacy.WeatherKey = "test-weather-key"
	legacy.Groups = []groupSettings{{ID: "103", Tools: weatherToolName}}
	path := filepath.Join(h.dir, "config.json")
	raw, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	p := pluginForTest(t, h, nil, nil)
	view, err := p.Configuration(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range view.Fields {
		if field.Key == "weather_sources" {
			t.Fatal("obsolete weather source selector")
		}
	}
	if strings.Contains(view.Values, "weather_sources") || strings.Contains(view.Values, legacy.WeatherKey) {
		t.Fatal("obsolete setting or credential in configuration form")
	}
	if err := p.SaveConfiguration(ctx, view.Revision, view.Values); err != nil {
		t.Fatal(err)
	}
	raw, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	saved, err := decodeStoredConfig(raw)
	if err != nil || strings.Contains(string(raw), "weather_sources") || saved.WeatherKey != legacy.WeatherKey ||
		len(saved.Groups) != 1 || saved.Groups[0].Tools != weatherToolName {
		t.Fatalf("weather configuration migration failed: %v", err)
	}
}

func TestGroupToolCheckboxes(t *testing.T) {
	ctx := context.Background()
	h := &fakeHost{dir: t.TempDir()}
	legacy := defaultConfig()
	legacy.Groups = []groupSettings{
		{ID: "103", Persona: "保持原样", Knowledge: "背景", Tools: "get_weather,web_fetch", AllowAttachments: true},
		{ID: "104", Note: "另一群", Tools: "web_search"},
	}
	path := filepath.Join(h.dir, "config.json")
	raw, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	p := pluginForTest(t, h, nil, nil)
	read := func() (string, map[string]any, []any) {
		t.Helper()
		c, err := p.Configuration(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var fields []string
		for _, f := range c.Fields {
			if f.Key != "groups" {
				continue
			}
			for _, item := range f.Fields {
				if item.Key == "tools" {
					t.Fatal("manual tool entry still exposed")
				}
				if item.Kind == "checkbox" && item.Key != "allow_attachments" && item.Key != "allow_render" {
					fields = append(fields, item.Key)
				}
			}
		}
		if !slices.Equal(fields, []string{webSearchToolName, webFetchToolName, weatherToolName, longTermMemoryToolName, scheduleToolName, imageGenerationToolName, codeInterpreterToolName}) {
			t.Fatalf("tool checkboxes: %v", fields)
		}
		var values map[string]any
		if err := json.Unmarshal([]byte(c.Values), &values); err != nil {
			t.Fatal(err)
		}
		return c.Revision, values, values["groups"].([]any)
	}
	save := func(rev string, values map[string]any) error {
		t.Helper()
		b, err := json.Marshal(values)
		if err != nil {
			t.Fatal(err)
		}
		return p.SaveConfiguration(ctx, rev, string(b))
	}
	rev, values, rows := read()
	first := rows[0].(map[string]any)
	second := rows[1].(map[string]any)
	if _, ok := first["tools"]; ok || first[weatherToolName] != true || first[webFetchToolName] != true || first[webSearchToolName] != false ||
		first[scheduleToolName] != false || second[weatherToolName] != false || second[webFetchToolName] != false ||
		second[scheduleToolName] != false || second[webSearchToolName] != true ||
		first[longTermMemoryToolName] != false || second[longTermMemoryToolName] != false ||
		first[imageGenerationToolName] != false || second[imageGenerationToolName] != false ||
		first[codeInterpreterToolName] != false || second[codeInterpreterToolName] != false {
		t.Fatalf("bad preselection: %v", rows)
	}
	if first["allow_render"] != false {
		t.Fatal("image rendering must be opt-in")
	}
	first["allow_render"] = true
	delete(first, longTermMemoryToolName)
	if err := save(rev, values); err == nil || !strings.Contains(err.Error(), "重新读取") {
		t.Fatal("accepted partial pre-upgrade form", err)
	}
	first[longTermMemoryToolName] = true
	first[webSearchToolName] = true
	first[scheduleToolName] = true
	first[webFetchToolName] = false
	first[imageGenerationToolName] = true
	first[codeInterpreterToolName] = true
	if err := save(rev, values); err != nil {
		t.Fatal(err)
	}
	for i := range legacy.Groups {
		legacy.Groups[i].viewSettings = viewSettings{15, 30, 2, 5, 10}
	}
	before := legacy.Groups[0]
	before.AllowRender = true
	before.Tools = "code_interpreter,get_weather,image_generation,long_term_memory,manage_schedule,web_search"
	stored, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	current, err := decodeStoredConfig(stored)
	if err != nil || !slices.Equal(current.Groups, []groupSettings{before, legacy.Groups[1]}) {
		t.Fatalf("unexpected stored groups: %v %v", current.Groups, err)
	}
	closeTestPlugin(t, p)
	p = pluginForTest(t, h, nil, nil)
	rev, values, rows = read()
	first = rows[0].(map[string]any)
	if first[webSearchToolName] != true || first[scheduleToolName] != true || first[webFetchToolName] != false || first["allow_render"] != true ||
		first[imageGenerationToolName] != true || first[codeInterpreterToolName] != true || first[longTermMemoryToolName] != true {
		t.Fatalf("lost selection: %v", first)
	}
	delete(first, webSearchToolName)
	if err := save(rev, values); err == nil {
		t.Fatal("accepted incomplete tool selection")
	}
	first[webSearchToolName] = false
	first[scheduleToolName] = false
	first[weatherToolName] = false
	first[longTermMemoryToolName] = false
	first[imageGenerationToolName] = false
	first[codeInterpreterToolName] = false
	first["tools"] = "web_fetch"
	if err := save(rev, values); err == nil {
		t.Fatal("accepted conflicting forms")
	}
	delete(first, "tools")
	if err := save(rev, values); err != nil {
		t.Fatal(err)
	}
	cfg, err := p.managementConfig(ctx, "")
	if err != nil || cfg.Groups[0].Tools != "" || cfg.Groups[1] != legacy.Groups[1] {
		t.Fatalf("failed to revoke tools: %v", err)
	}
	rev, values, _ = read()
	// A configuration page opened before the plugin upgrade can submit the legacy format.
	values["groups"] = legacy.Groups
	if err := save(rev, values); err != nil {
		t.Fatal(err)
	}
	cfg, err = p.managementConfig(ctx, "")
	if err != nil || !slices.Equal(cfg.Groups, legacy.Groups) {
		t.Fatalf("legacy form: %v", err)
	}
}

func TestToolCheckboxCombinations(t *testing.T) {
	p := newAssistant()
	// Hosted Responses tools have no local registration.
	names := []string{imageGenerationToolName, codeInterpreterToolName}
	for name := range p.tools {
		names = append(names, name)
	}
	slices.Sort(names)
	for mask := 0; mask < 1<<len(names); mask++ {
		var enabled []string
		for i, name := range names {
			if mask&(1<<i) != 0 {
				enabled = append(enabled, name)
			}
		}
		want := groupSettings{viewSettings: viewSettings{15, 30, 2, 5, 10}, ID: "103", Tools: strings.Join(enabled, ",")}
		form := configForm{serviceSettings: defaultConfig().serviceSettings, Schedules: []scheduleForm{}}
		form.Groups = []groupSettings{want}
		b, err := json.Marshal(form)
		if err != nil {
			t.Fatal(err)
		}
		var got configForm
		if err := json.Unmarshal(b, &got); err != nil || !slices.Equal(got.Groups, form.Groups) {
			t.Fatalf("selection %v: %v, %v", enabled, got.Groups, err)
		}
		if !p.validateTools(want.Tools) {
			t.Fatalf("selection %v rejected", enabled)
		}
	}
	if p.validateTools("image_generation,unknown_tool") {
		t.Fatal("accepted unknown tool name")
	}
	if p.validateTools("code_interpreter,unknown_tool") {
		t.Fatal("accepted unknown tool name")
	}
}
