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
			if payload.Messages[0].Role != "system" || !strings.Contains(system, persona) || strings.Contains(system, weatherToolName) {
				t.Errorf("expected group persona without weather-specific system instructions: %q", system)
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
			dataRequests.Add(1)
			if req.Method != http.MethodGet || req.URL.Path != "/api/v1/misc/weather" ||
				req.URL.Query().Get("adcode") != "320106" || req.URL.Query().Get("forecast") != "true" ||
				req.URL.Query().Has("hourly") || req.Header.Get("Authorization") != "Bearer secret-weather-key" {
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
		wantWeatherRequests := int(61 - i)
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
		t.Fatalf("expected three replies and one upstream lookup: %d, %d", len(sent), dataRequests.Load())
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

func setupWeatherLookup(t *testing.T, transport transportFunc, sources string) (*assistant, *task) {
	t.Helper()
	host := &fakeHost{dir: t.TempDir()}
	p := pluginForTest(t, host, func() time.Time { return forecastTestTime }, transport)
	cfg := configureTest(t, p, func(f *configForm) {
		f.WeatherSources = sources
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

func TestDailyWeatherFallbackChecksPlaceDateAndFreshness(t *testing.T) {
	for _, tc := range []struct {
		name, main, backup string
	}{
		{name: "wrong district", main: strings.Replace(forecastUAPIFixture, "320106", "350102", 1), backup: "ok"},
		{name: "old data", main: strings.Replace(forecastUAPIFixture, "2026-11-24 18:55:00", "2026-11-22 18:55:00", 1), backup: "ok"},
		{name: "relative update time", main: strings.Replace(forecastUAPIFixture, "2026-11-24 18:55:00", "7 分钟前发布", 1), backup: "ok"},
		{name: "wrong date from both", main: strings.Replace(forecastUAPIFixture, "2026-11-25", "2026-11-26", 1), backup: "wrong_date"},
		{name: "stale model metadata", main: `{}`, backup: "stale_metadata"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, task := setupWeatherLookup(t, func(req *http.Request) (*http.Response, error) {
				switch req.URL.Host + req.URL.Path {
				case "uapis.cn/api/v1/misc/weather":
					return jsonResponse(tc.main), nil
				case "api.open-meteo.com/data/ecmwf_ifs/static/meta.json":
					run := forecastTestTime.Add(-12 * time.Hour)
					if tc.backup == "stale_metadata" {
						run = run.Add(-48 * time.Hour)
					}
					return jsonResponse(fmt.Sprintf(`{"last_run_initialisation_time":%d,"last_run_availability_time":%d,"data_end_time":%d}`,
						run.Unix(), run.Add(6*time.Hour).Unix(), forecastTestTime.Add(8*24*time.Hour).Unix())), nil
				case "api.open-meteo.com/v1/forecast":
					q := req.URL.Query()
					if tc.backup == "stale_metadata" || q.Get("timezone") != "Asia/Shanghai" ||
						q.Get("start_date") != "2026-11-25" || q.Get("end_date") != "2026-11-25" ||
						q.Get("models") != "ecmwf_ifs" || q.Has("hourly") || q.Has("run") {
						t.Errorf("unexpected daily model request: %s", req.URL)
					}
					date := "2026-11-25"
					if tc.backup == "wrong_date" {
						date = "2026-11-26"
					}
					return jsonResponse(fmt.Sprintf(`{
						"latitude":32.09139,"longitude":118.69565,"timezone":"Asia/Shanghai","utc_offset_seconds":28800,
						"daily_units":{"temperature_2m_min":"°C","temperature_2m_max":"°C","precipitation_sum":"mm"},
						"daily":{"time":[%q],"weather_code":[3],"temperature_2m_max":[13.4],"temperature_2m_min":[2.9],"precipitation_sum":[0]}
					}`, date)), nil
				default:
					return nil, fmt.Errorf("unexpected request %s", req.URL)
				}
			}, "uapi,open-meteo")
			r := lookupFixture(t, p, task, `{"city":"南京","district":"鼓楼","date":"tomorrow"}`)
			if tc.backup == "ok" {
				if r.Status != "ok" || r.Data.Source != "open-meteo" || !r.Data.Backup || r.Data.Place.Adcode != "320106" {
					t.Fatalf("fallback failed: %#v", r)
				}
			} else if r.Status != "unavailable" || r.Data != nil {
				t.Fatalf("invalid forecast was accepted: %#v", r)
			}
		})
	}
}

func TestDailyWeatherUsesEachDateAndOriginalMessageTime(t *testing.T) {
	host := &fakeHost{dir: t.TempDir()}
	sentAt := time.Date(2026, 11, 23, 23, 59, 0, 0, messageZone)
	now := sentAt.Add(2 * time.Minute)
	var calls atomic.Int32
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
			if req.URL.Query().Get("adcode") != "320106" {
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
	if r.Status != "sent" || r.Usage.Model != 2 || r.Usage.Tools != 2 || r.Usage.Weather != 2 {
		t.Fatalf("independent weather calls: %#v", r)
	}
}

func TestDailyWeatherReturnsSameNameCandidates(t *testing.T) {
	for _, tc := range []struct {
		name, sources string
		wantRequests  int
	}{
		{"UAPI", "uapi,open-meteo", 1},
		{"Open-Meteo", "open-meteo", 1},
		{"Open-Meteo after UAPI lookup fails", "uapi,open-meteo", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, task := setupWeatherLookup(t, func(req *http.Request) (*http.Response, error) {
				switch req.URL.Host + req.URL.Path {
				case "uapis.cn/api/v1/misc/district":
					if req.URL.Query().Get("keywords") != "鼓楼" || req.URL.Query().Get("level") != "district" {
						t.Fatalf("unexpected district lookup: %s", req.URL)
					}
					if tc.wantRequests == 2 {
						response := jsonResponse("{}")
						response.StatusCode = http.StatusBadGateway
						return response, nil
					}
					return jsonResponse(`{"total":2,"results":[
						{"level":"district","country_code":"CN","province":"江苏省","city":"南京市","district":"鼓楼区","adcode":"320106"},
						{"level":"district","country_code":"CN","province":"福建省","city":"福州市","district":"鼓楼区","adcode":"350102"}
					]}`), nil
				case "geocoding-api.open-meteo.com/v1/search":
					return jsonResponse(`{"results":[
						{"id":1,"name":"鼓楼","country_code":"CN","feature_code":"PPLA3","admin1":"江苏省","admin2":"南京市","latitude":32.05,"longitude":118.72},
						{"id":2,"name":"鼓楼","country_code":"CN","feature_code":"ADM3","admin1":"福建省","admin2":"福州市","latitude":26.08,"longitude":119.30},
						{"id":3,"name":"鼓楼","country_code":"CN","feature_code":"PPLA4","admin1":"北京市","admin2":"北京市","latitude":39.91,"longitude":116.40}
					]}`), nil
				default:
					t.Fatalf("ambiguous place triggered a forecast: %s", req.URL)
					return nil, nil
				}
			}, tc.sources)
			r := lookupFixture(t, p, task, `{"district":"鼓楼","date":"tomorrow"}`)
			if r.Status != "ambiguous_location" || len(r.Options) != 2 || r.Data != nil ||
				!strings.Contains(r.Options[0], "南京") || !strings.Contains(r.Options[1], "福州") ||
				task.run.Usage.Weather != tc.wantRequests {
				t.Fatalf("same-name candidates = %#v (%d requests)", r, task.run.Usage.Weather)
			}
		})
	}
}
