package main

import (
	"encoding/json"
	"testing"
	"time"
)

func TestCadenceSeparateOrigins(t *testing.T) {
	g := groupSettings{viewSettings: viewSettings{20, 20, 4, 4, 10}}
	start := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	at := func(n int) time.Time { return start.Add(time.Minute * time.Duration(n)) }
	var v cadence
	v.reset(start, g)
	v.speak(start, g)
	if v.due(at(3), g) || !v.due(at(4), g) {
		t.Fatal(v)
	}
	v.reset(at(4), g)
	v.reset(at(8), g)
	if v.due(at(10), g) || v.active || !v.deadline.Equal(at(28)) {
		t.Fatal(v)
	}
	v.reset(at(15), g)
	if v.due(at(34), g) || !v.due(at(35), g) {
		t.Fatal(v)
	}
	v.reset(at(35), g)
	v.speak(at(36), g)
	if !v.deadline.Equal(at(39)) {
		t.Fatal(v)
	}
	v.reset(at(39), g)
	v.speak(at(41), g)
	if !v.deadline.Equal(at(43)) {
		t.Fatal("response moved origin", v)
	}
	v.due(at(46), g)
	if !v.active {
		t.Fatal("speech did not renew activity")
	}
	v.due(at(51), g)
	if v.active || !v.deadline.Equal(at(59)) {
		t.Fatal(v)
	}
}

func TestCadenceUpgradeAndValidation(t *testing.T) {
	c := defaultConfig()
	c.Groups = []groupSettings{{ID: "103"}, {ID: "104", viewSettings: viewSettings{1, 1, 2, 3, 5}}}
	raw, _ := json.Marshal(c)
	var legacy map[string]any
	json.Unmarshal(raw, &legacy)
	legacy["groups"].([]any)[0] = map[string]any{"id": "103"}
	raw, _ = json.Marshal(legacy)
	got, err := decodeStoredConfig(raw)
	if err != nil || got.Groups[0].viewSettings != (viewSettings{15, 30, 2, 5, 10}) || got.Groups[1].viewSettings != c.Groups[1].viewSettings {
		t.Fatal(err, got.Groups)
	}
	p := newAssistant()
	if err := p.validateConfig(&got); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []viewSettings{{30, 15, 1, 2, 3}, {1, 2, 2, 1, 3}, {1, 1, 1, 1, -1}, {0, 1, 1, 1, 1}} {
		got.Groups[1].viewSettings = bad
		if err := p.validateConfig(&got); err == nil {
			t.Fatal("accepted", bad)
		}
	}
}
