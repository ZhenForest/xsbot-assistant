package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"github.com/ZhenForest/xsbot-core/sdk"
)

var forecastTestTime = time.Date(2026, 11, 24, 19, 20, 0, 0, messageZone)

const forecastUAPIFixture = `{
  "province":"江苏省","city":"南京市","district":"鼓楼区","adcode":"320106",
  "report_time":"2026-11-24 18:55:00",
  "forecast":[{"date":"2026-11-25","temp_max":15,"temp_min":4,"weather_day":"多云","weather_night":"多云"}]
}`

const districtUAPIFixture = `{"total":1,"results":[` +
	`{"level":"district","country_code":"CN","province":"江苏省","city":"南京市","district":"鼓楼区","adcode":"320106"}]}`

func TestDailyWeatherUsesSharedToolLoopAndShortCache(t *testing.T) {
	host := &fakeHost{dir: t.TempDir()}
	var dataRequests atomic.Int32
	const forecastReply = "模型组织的天气回复：南京鼓楼明天多云，4 到 15°C。"
	const noLookupReply = "我可以使用逐日天气工具。"
	const persona = "像群友一样随口聊一句。"
	p := pluginForTest(t, host, func() time.Time { return forecastTestTime }, func(req *http.Request) (*http.Response, error) {
		switch req.URL.Host {
		case "api.deepseek.com":
			body, _ := io.ReadAll(req.Body)
			if strings.Contains(string(body), `"tool_choice"`) ||
				!strings.Contains(string(body), `"name":"get_weather"`) ||
				!strings.Contains(string(body), `"name":"web_search"`) ||
				strings.Contains(string(body), "secret-weather-key") {
				t.Errorf("wrong tool declarations or leaked credentials: %s", body)
			}
			var payload struct {
				Messages []deepSeekMessage `json:"messages"`
			}
			if err := json.Unmarshal(body, &payload); err != nil || len(payload.Messages) == 0 {
				return nil, fmt.Errorf("invalid model request: %s", body)
			}
			system, _ := payload.Messages[0].Content.(string)
			if payload.Messages[0].Role != "system" || !strings.Contains(system, persona) || !strings.Contains(system, weatherToolName) || !strings.Contains(system, "仅使用 UAPI") {
				t.Errorf("expected group persona with UAPI weather system instructions: %q", system)
			}
			last := payload.Messages[len(payload.Messages)-1]
			text, _ := last.Content.(string)
			if last.Role == "tool" {
				if len(payload.Messages) < 2 {
					return nil, fmt.Errorf("missing weather tool call: %s", body)
				}
				previous := payload.Messages[len(payload.Messages)-2]
				if last.CallID != "call-weather" || previous.Role != "assistant" ||
					len(previous.Calls) != 1 || previous.Calls[0].ID != last.CallID ||
					previous.Calls[0].Function.Name != weatherToolName {
					t.Errorf("mismatched weather tool exchange: %s", body)
				}
				var result forecastResult
				if err := json.Unmarshal([]byte(text), &result); err != nil || result.Status != "ok" ||
					result.Data == nil || result.Data.Date != "2026-11-25" || result.Data.Place.Adcode != "320106" ||
					result.Data.Min != 4 || result.Data.Max != 15 || result.Data.Source != "uapi" ||
					result.Data.Precip != nil || !strings.HasPrefix(result.Data.Link, uapiForecastURL) ||
					!result.Data.SourceTime.Equal(time.Date(2026, 11, 24, 18, 55, 0, 0, messageZone)) {
					t.Errorf("wrong forecast passed back to LLM: %s", text)
				}
				return modelText("[SAY]\n" + forecastReply), nil
			}
			if strings.Contains(text, "先别查") {
				return modelText("[SAY]\n" + noLookupReply), nil
			}
			if strings.Contains(text, "那明天的天气呢") && !strings.Contains(string(body), "我要南京鼓楼") {
				t.Errorf("follow-up request lost the earlier location: %s", body)
			}
			return jsonResponse(`{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","content":null,"tool_calls":[{"id":"call-weather","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"南京市\",\"district\":\"鼓楼区\",\"date\":\"tomorrow\"}"}}]}}]}`), nil
		case "uapis.cn":
			if req.URL.Path != "/api/v1/misc/weather" {
				return nil, fmt.Errorf("unexpected UAPI path: %s", req.URL.Path)
			}
			dataRequests.Add(1)
			if req.Method != http.MethodGet || req.URL.Query().Get("city") != "南京市鼓楼区" || req.URL.Query().Has("adcode") ||
				req.URL.Query().Get("forecast") != "true" || req.URL.Query().Get("lang") != "zh" ||
				req.Header.Get("Authorization") != "Bearer secret-weather-key" {
				t.Errorf("wrong weather request: %s %s", req.Method, req.URL)
			}
			return jsonResponse(forecastUAPIFixture), nil
		default:
			return nil, fmt.Errorf("unexpected weather host %s", req.URL.Host)
		}
	})
	configureTest(t, p, func(f *configForm) {
		f.Models[0].ModelKey, f.WeatherKey = "simulated-model", "secret-weather-key"
		f.Groups = []groupSettings{{ID: "103", Persona: persona, Tools: "web_search,get_weather"}}
	})
	cfg, err := p.Configuration(context.Background())
	if err != nil || strings.Contains(cfg.Values, "secret-weather-key") {
		t.Fatalf("weather key appeared in configuration view: %v", err)
	}
	key := "103"
	for index, question := range []string{"我要南京鼓楼明天的天气情况。", "那明天的天气呢？"} {
		i := int64(60 + index)
		deliverTest(t, p, groupMessage(i, question))
		r := terminalRun(t, p, key, stableID(fmt.Sprintf("chat:group-103:%d", i)))
		wantWeatherRequests := []int{1, 0}[index]
		if r.Status != "sent" || r.Usage.Model != 2 || r.Usage.Tools != 1 || r.Usage.Weather != wantWeatherRequests {
			t.Fatalf("unexpected weather run: %#v", r)
		}
	}
	deliverTest(t, p, groupMessage(62, "先别查，南京鼓楼明天的天气该用哪个工具？"))
	r := terminalRun(t, p, key, stableID("chat:group-103:62"))
	if r.Status != "sent" || r.Usage.Model != 1 || r.Usage.Tools != 0 || r.Usage.Weather != 0 {
		t.Fatalf("weather question without a model tool call: %#v", r)
	}
	sent := host.messages()
	if len(sent) != 3 || dataRequests.Load() != 1 {
		t.Fatalf("expected three replies, one forecast lookup: %d, %d",
			len(sent), dataRequests.Load())
	}
	for i, want := range []string{forecastReply, forecastReply, noLookupReply} {
		if len(sent[i]) != 2 || sent[i][1].Text != want {
			t.Fatalf("reply %d should be model output: %#v", i, sent[i])
		}
	}
	target, _ := groupTarget(key)
	p.stateMu.Lock()
	memory, raw, err := p.readMemory(target)
	p.stateMu.Unlock()
	if err != nil || len(memory.Entries) != 6 {
		t.Fatalf("weather memory: %#v, %v", memory, err)
	}
	if strings.Contains(string(raw), `"sources"`) {
		t.Fatal("weather links stored separately")
	}
	for i := range 2 {
		entry := memory.Entries[2*i+1]
		if entry.Assistant != forecastReply || entry.Reasoning == nil || len(entry.Reasoning.Steps) != 1 ||
			!strings.Contains(entry.Reasoning.Steps[0].Results[0], uapiForecastURL) {
			t.Fatalf("unexpected forecast history %d: %#v", i, entry)
		}
	}
}

func setupWeatherLookup(t *testing.T, transport transportFunc) (*assistant, *task) {
	t.Helper()
	host := &fakeHost{dir: t.TempDir()}
	p := pluginForTest(t, host, func() time.Time { return forecastTestTime }, transport)
	cfg := configureTest(t, p, func(f *configForm) {
		f.Groups = []groupSettings{{ID: "103", Tools: "get_weather"}}
	})
	return p, &task{config: cfg, run: runRecord{Origin: "chat", Group: "103", Created: forecastTestTime}}
}

func lookupFixture(t *testing.T, p *assistant, task *task, input string) forecastResult {
	t.Helper()
	raw, err := p.getWeather(context.Background(), task, toolIdentity{}, json.RawMessage(input))
	var result forecastResult
	if err != nil || json.Unmarshal(raw, &result) != nil {
		t.Fatalf("weather lookup: %s, %v", raw, err)
	}
	return result
}

func TestDailyWeatherResolvesOnlyUnconfirmedNames(t *testing.T) {
	const input = `{"province":"江苏","city":"南京","district":"鼓楼","date":"tomorrow"}`
	for _, tc := range []struct {
		name, first, district, byCode, status string
		wantRequests                          int
	}{
		{name: "wrong province", first: strings.Replace(forecastUAPIFixture, "江苏省", "福建省", 1), status: "ok", wantRequests: 3},
		{name: "wrong city", first: strings.Replace(forecastUAPIFixture, "南京市", "徐州市", 1), status: "ok", wantRequests: 3},
		{name: "wrong district", first: strings.Replace(forecastUAPIFixture, "鼓楼区", "玄武区", 1), status: "ok", wantRequests: 3},
		{name: "missing district", first: strings.Replace(forecastUAPIFixture, "鼓楼区", "", 1), status: "ok", wantRequests: 3},
		{name: "name not found", first: "404", status: "ok", wantRequests: 3},
		{name: "wrong code after lookup", first: "404", byCode: strings.Replace(forecastUAPIFixture, "320106", "350102", 1), status: "unavailable", wantRequests: 3},
		{name: "district lookup failed", first: "404", district: `{}`, status: "unavailable", wantRequests: 2},
		{name: "no candidates", first: "404", district: `{"total":0,"results":[]}`, status: "location_not_found", wantRequests: 2},
		{name: "old data", first: strings.Replace(forecastUAPIFixture, "2026-11-24 18:55:00", "2026-11-22 18:55:00", 1), status: "unavailable", wantRequests: 1},
		{name: "relative update", first: strings.Replace(forecastUAPIFixture, "2026-11-24 18:55:00", "7 分钟前发布", 1), status: "unavailable", wantRequests: 1},
		{name: "wrong date", first: strings.Replace(forecastUAPIFixture, "2026-11-25", "2026-11-26", 1), status: "unavailable", wantRequests: 1},
		{name: "service failure", first: "503", status: "unavailable", wantRequests: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			p, task := setupWeatherLookup(t, func(req *http.Request) (*http.Response, error) {
				calls++
				q := req.URL.Query()
				switch {
				case calls == 1 && req.URL.Path == "/api/v1/misc/weather" && q.Get("city") == "江苏南京鼓楼" && !q.Has("adcode"):
					res := jsonResponse(tc.first)
					if tc.first == "404" {
						res.StatusCode = 404
					}
					if tc.first == "503" {
						res.StatusCode = 503
					}
					return res, nil
				case calls == 2 && req.URL.Path == "/api/v1/misc/district" && q.Get("keywords") == "鼓楼" && q.Get("level") == "district":
					return jsonResponse(firstNonempty(tc.district, districtUAPIFixture)), nil
				case calls == 3 && req.URL.Path == "/api/v1/misc/weather" && q.Get("adcode") == "320106" && !q.Has("city"):
					return jsonResponse(firstNonempty(tc.byCode, forecastUAPIFixture)), nil
				default:
					t.Fatalf("unexpected request %d: %s", calls, req.URL)
					return nil, nil
				}
			})
			r := lookupFixture(t, p, task, input)
			if r.Status != tc.status || calls != tc.wantRequests || (r.Data != nil) != (tc.status == "ok") {
				t.Fatalf("result=%#v requests=%d", r, calls)
			}
			if r.Data != nil && (!strings.Contains(r.Data.Link, "adcode=320106") || r.Data.Place.label() != "江苏省南京市鼓楼区") {
				t.Fatalf("wrong source: %#v", r.Data)
			}
		})
	}
}

func TestDailyWeatherDirectCityAndMunicipality(t *testing.T) {
	for _, tc := range []struct{ query, name, province, city, district string }{
		{`{"city":"南京","date":"tomorrow"}`, "南京", "江苏省", "南京市", ""},
		{`{"province":"北京市","city":"北京","district":"海淀区","date":"tomorrow"}`, "北京海淀区", "北京市", "北京城区", "海淀区"},
		{`{"province":"重庆市","district":"巫山县","date":"tomorrow"}`, "重庆市巫山县", "重庆市", "重庆郊县", "巫山县"},
	} {
		p, task := setupWeatherLookup(t, func(req *http.Request) (*http.Response, error) {
			if req.URL.Query().Get("city") != tc.name {
				t.Fatalf("unexpected request: %s", req.URL)
			}
			return jsonResponse(fmt.Sprintf(`{"province":%q,"city":%q,"district":%q,"report_time":"2026-11-24 18:55:00","forecast":[{"date":"2026-11-25","temp_max":15,"temp_min":4,"weather_day":"晴","weather_night":"晴"}]}`, tc.province, tc.city, tc.district)), nil
		})
		r := lookupFixture(t, p, task, tc.query)
		if r.Status != "ok" || r.Data == nil || r.Data.Place.District != tc.district || task.run.Usage.Weather != 1 {
			t.Fatalf("%s: %#v", tc.name, r)
		}
	}
}

func TestDailyWeatherRateLimit(t *testing.T) {
	for _, tc := range []struct {
		name      string
		status    int
		after     string
		recover   bool
		wantCalls int
	}{
		{"short wait", 429, "1", true, 2},
		{"still limited", 429, "1", false, 2},
		{"missing", 429, "", false, 1},
		{"invalid", 429, "soon", false, 1},
		{"too long", 429, "4", false, 1},
		{"different status", 503, "1", false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			calls := 0
			p, task := setupWeatherLookup(t, func(req *http.Request) (*http.Response, error) {
				calls++
				deadline, ok := req.Context().Deadline()
				if left := time.Until(deadline); !ok || left < 9*time.Second || left > 10*time.Second {
					t.Fatalf("request timeout: %v", left)
				}
				res := jsonResponse(districtUAPIFixture)
				if !tc.recover || calls == 1 {
					res.StatusCode = tc.status
					res.Header = http.Header{"Retry-After": {tc.after}}
				}
				return res, nil
			})
			if p.tools[weatherToolName].timeout != 20*time.Second {
				t.Fatal("wrong tool timeout")
			}
			start := time.Now()
			_, status, _ := p.resolveUAPI(context.Background(), task, forecastQuery{City: "南京", District: "鼓楼"})
			if (status == "ok") != tc.recover || calls != tc.wantCalls || task.run.Usage.Weather != calls || calls > 1 && time.Since(start) < time.Second {
				t.Fatalf("status=%s calls=%d usage=%d", status, calls, task.run.Usage.Weather)
			}
		})
	}
}

func TestDailyWeatherUsesEachDateAndOriginalMessageTime(t *testing.T) {
	host := &fakeHost{dir: t.TempDir()}
	sentAt := time.Date(2026, 11, 23, 23, 59, 0, 0, messageZone)
	now := sentAt.Add(2 * time.Minute)
	var calls, dataRequests atomic.Int32
	p := pluginForTest(t, host, func() time.Time { return now }, func(req *http.Request) (*http.Response, error) {
		switch req.URL.Host {
		case "api.deepseek.com":
			var payload struct {
				Messages []deepSeekMessage `json:"messages"`
			}
			if err := json.NewDecoder(req.Body).Decode(&payload); err != nil || len(payload.Messages) < 2 {
				return nil, fmt.Errorf("invalid model request: %v", err)
			}
			if calls.Add(1) == 1 {
				if !strings.Contains(fmt.Sprint(payload.Messages[len(payload.Messages)-1].Content), sentAt.Format(time.RFC3339)) {
					t.Error("model did not get the original message timestamp")
				}
				return jsonResponse(`{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","tool_calls":[
					{"id":"weather-tomorrow","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"南京\",\"district\":\"鼓楼\",\"date\":\"tomorrow\"}"}},
					{"id":"weather-next","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"南京\",\"district\":\"鼓楼\",\"date\":\"day_after_tomorrow\"}"}}
				]}}]}`), nil
			}
			toolMessages := payload.Messages[len(payload.Messages)-2:]
			for i, want := range []struct{ id, date string }{
				{"weather-tomorrow", "2026-11-24"}, {"weather-next", "2026-11-25"},
			} {
				message := toolMessages[i]
				var result forecastResult
				if message.Role != "tool" || message.CallID != want.id ||
					json.Unmarshal([]byte(fmt.Sprint(message.Content)), &result) != nil ||
					result.Status != "ok" || result.Data == nil || result.Data.Date != want.date {
					t.Errorf("wrong result for %s: %#v", want.id, message)
				}
			}
			return modelText("[SAY]\n" + "两天的逐日预报。"), nil
		case "uapis.cn":
			if req.URL.Path != "/api/v1/misc/weather" {
				return nil, fmt.Errorf("unexpected UAPI path: %s", req.URL.Path)
			}
			dataRequests.Add(1)
			if req.URL.Query().Get("city") != "南京鼓楼" || req.URL.Query().Has("adcode") {
				t.Errorf("wrong forecast place: %s", req.URL)
			}
			return jsonResponse(`{
				"province":"江苏省","city":"南京市","district":"鼓楼区","adcode":"320106",
				"report_time":"2026-11-23 23:55:00",
				"forecast":[
					{"date":"2026-11-24","temp_max":15,"temp_min":4,"weather_day":"晴","weather_night":"晴"},
					{"date":"2026-11-25","temp_max":16,"temp_min":5,"weather_day":"多云","weather_night":"阴"}
				]
			}`), nil
		default:
			return nil, fmt.Errorf("unexpected host %s", req.URL.Host)
		}
	})
	configureTest(t, p, func(f *configForm) {
		f.Models[0].ModelKey = "simulated"
		f.Groups = []groupSettings{{ID: "103", Tools: "get_weather"}}
	})
	message := groupMessage(63, "南京鼓楼明天和后天的天气分别怎么样？")
	message.MessageTime = sdk.Optional[time.Time]{State: sdk.Present, Value: sentAt}
	deliverTest(t, p, message)
	r := terminalRun(t, p, "103", stableID("chat:group-103:63"))
	if r.Status != "sent" || r.Usage.Model != 2 || r.Usage.Tools != 2 || r.Usage.Weather != 2 || dataRequests.Load() != 2 {
		t.Fatalf("independent weather calls: %#v", r)
	}
}

func TestDailyWeatherReturnsSameNameCandidates(t *testing.T) {
	p, task := setupWeatherLookup(t, func(req *http.Request) (*http.Response, error) {
		switch req.URL.Host + req.URL.Path {
		case "uapis.cn/api/v1/misc/district":
			if req.URL.Query().Get("keywords") != "鼓楼" || req.URL.Query().Get("level") != "district" {
				t.Fatalf("unexpected district lookup: %s", req.URL)
			}
			return jsonResponse(`{"total":2,"results":[
				{"level":"district","country_code":"CN","province":"江苏省","city":"南京市","district":"鼓楼区","adcode":"320106"},
				{"level":"district","country_code":"CN","province":"福建省","city":"福州市","district":"鼓楼区","adcode":"350102"}
			]}`), nil
		default:
			t.Fatalf("ambiguous place triggered a forecast: %s", req.URL)
			return nil, nil
		}
	})
	r := lookupFixture(t, p, task, `{"district":"鼓楼","date":"tomorrow"}`)
	if r.Status != "ambiguous_location" || len(r.Options) != 2 || r.Data != nil ||
		!strings.Contains(r.Options[0], "南京") || !strings.Contains(r.Options[1], "福州") ||
		task.run.Usage.Weather != 1 {
		t.Fatalf("same-name candidates = %#v (%d requests)", r, task.run.Usage.Weather)
	}
	if r := lookupFixture(t, p, task, `{"date":"tomorrow"}`); r.Status != "location_required" || task.run.Usage.Weather != 1 {
		t.Fatalf("missing location: %#v", r)
	}
}
