package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"testing"
)

func TestResponsesSessionScope(t *testing.T) {
	cfg := defaultConfig()
	cfg.modelProfile = relayProfile()
	target, _ := groupTarget("103")
	job := task{config: &cfg, target: target}
	id := job.responsesSessionID()
	if !regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-8[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`).MatchString(id) {
		t.Fatalf("invalid UUIDv8: %q", id)
	}
	for _, trigger := range []string{"mention", "reply", "proactive", "scheduled"} {
		job.run = runRecord{ID: newID(), Trigger: trigger}
		if trigger == "scheduled" {
			job.run.Trigger, job.run.ScheduleID = "", newID()
		}
		cfg.Revision = newID()
		job.senderID++
		if job.responsesSessionID() != id {
			t.Fatalf("session changed for %s", trigger)
		}
	}
	job.target, _ = groupTarget("104")
	if job.responsesSessionID() == id {
		t.Fatal("shared session across groups")
	}
	job.target = target
	for _, field := range []*string{&cfg.Name, &cfg.ModelURL, &cfg.Model, &cfg.ModelKey, &cfg.Protocol} {
		old := *field
		*field += "-other"
		if job.responsesSessionID() == id {
			t.Fatal("shared session across providers")
		}
		*field = old
	}
}

func TestResponsesCacheAfterMemoryClearAndRestart(t *testing.T) {
	h := &fakeHost{dir: t.TempDir()}
	var sessions []string
	tr := func(r *http.Request) (*http.Response, error) {
		sessions = append(sessions, r.Header.Get("Session-Id"))
		return jsonResponse(`{"status":"completed","output":[` + strings.Replace(finalItem, "最终回答", `[SAY]\n好`, 1) +
			`],"usage":{"input_tokens":200,"input_tokens_details":{"cached_tokens":128}}}`), nil
	}
	p := pluginForTest(t, h, nil, tr)
	cfg := configureTest(t, p, func(f *configForm) {
		f.Models = append(f.Models, relayProfile())
		f.Groups = []groupSettings{{ID: "103", Profile: "relay"}}
	})
	first := webTurn(t, p, 101)
	if _, err := p.clearMemory(t.Context(), cfg.Revision, "103"); err != nil {
		t.Fatal(err)
	}
	closeTestPlugin(t, p)
	p = pluginForTest(t, h, nil, tr)
	webTurn(t, p, 102)
	if len(sessions) != 2 || sessions[0] == "" || sessions[1] != sessions[0] {
		t.Fatalf("sessions after memory clear and restart: %v", sessions)
	}
	detail, err := p.queryRuns(t.Context(), cfg, runSelector{Group: "103", ID: first.ID}, true)
	var result struct {
		Usage usage
		Rate  string `json:"prompt_cache_hit_rate"`
	}
	if err != nil || json.Unmarshal([]byte(detail), &result) != nil || result.Rate != "64.00%" ||
		result.Usage.Cache != (promptCacheUsage{Input: 200, Cached: 128}) || strings.Contains(detail, sessions[0]) {
		t.Fatal("invalid cache detail after restart", err, detail)
	}
}

func TestResponsesCacheAccounting(t *testing.T) {
	var run runRecord
	add := func(input int, details string, stream bool) {
		t.Helper()
		raw := fmt.Sprintf(`{"status":"completed","output":[%s],"usage":{"input_tokens":%d%s}}`, finalItem, input, details)
		if stream {
			raw = `data: {"type":"response.completed","response":` + raw + "}\n\n"
		}
		if _, err := parseResponses(strings.NewReader(raw), responseOptions{}, &run.Usage); err != nil {
			t.Fatal(err)
		}
	}
	add(100, "", false)
	for _, v := range []string{"null", "-1", "101", `"100"`} {
		add(100, `,"input_tokens_details":{"cached_tokens":`+v+`}`, true)
	}
	if run.Usage.Input != 500 || run.cacheHitRate() != "" {
		t.Fatal("unknown statistics counted as misses", run.Usage)
	}
	add(100, `,"input_tokens_details":{"cached_tokens":0}`, false)
	if run.cacheHitRate() != "0.00%" {
		t.Fatal("explicit miss not counted")
	}
	add(300, `,"input_tokens_details":{"cached_tokens":240}`, true)
	if run.Usage.Input != 900 || run.cacheHitRate() != "60.00%" {
		t.Fatal("wrong token-weighted rate", run.Usage)
	}
	run.PreviousUsage = []usage{run.Usage}
	run.Usage = usage{}
	add(600, `,"input_tokens_details":{"cached_tokens":600}`, false)
	if run.cacheHitRate() != "84.00%" {
		t.Fatal("missing prior attempt", run.cacheHitRate())
	}
}
