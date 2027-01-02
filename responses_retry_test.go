package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestResponsesRetryContinuation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := &fakeHost{dir: t.TempDir()}
		var continuation []byte
		var session string
		calls := 0
		p := pluginForTest(t, h, nil, func(r *http.Request) (*http.Response, error) {
			data, _ := io.ReadAll(r.Body)
			calls++
			session = checkResponseSession(t, r, data, session)
			if calls == 1 {
				return jsonResponse(`{"status":"completed","output":[{"type":"function_call","call_id":"weather-one","name":"get_weather","arguments":"{}"}],"usage":{"input_tokens":100,"input_tokens_details":{"cached_tokens":0}}}`), nil
			}
			if calls == 2 {
				continuation = data
				return jsonResponse(progressEvent), nil
			}
			if !bytes.Equal(continuation, data) || !bytes.Contains(data, []byte("function_call_output")) {
				t.Error("retry lost the tool result")
			}
			if calls == 3 {
				return nil, io.ErrUnexpectedEOF
			}
			final := strings.Replace(chatCompletedEvent, `"output":`, `"usage":{"input_tokens":300,"input_tokens_details":{"cached_tokens":240}},"output":`, 1)
			return jsonResponse(progressEvent + final), nil
		})
		configureTest(t, p, func(f *configForm) {
			f.Models = append(f.Models, relayProfile())
			f.Groups = []groupSettings{{ID: "103", Profile: "relay", Tools: "get_weather"}}
		})
		run := webTurn(t, p, 8001)
		if run.Usage.Cache != (promptCacheUsage{Input: 400, Cached: 240}) || run.cacheHitRate() != "60.00%" {
			t.Fatal("retry changed cache accounting", run.Usage)
		}
		sent := h.messages()
		if run.Usage.Model != 4 || run.Usage.Tools != 1 || run.ChatFailure != "" || run.Memory != "memory_committed" ||
			len(sent) != 1 || sent[0][1].Text != "最终回答" {
			t.Fatal(run, sent)
		}
	})
}

func TestResponsesRetryExhausted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := &fakeHost{dir: t.TempDir()}
		p := pluginForTest(t, h, nil, func(*http.Request) (*http.Response, error) {
			res := jsonResponse("gateway unavailable")
			res.StatusCode = 502
			return res, nil
		})
		configureTest(t, p, func(f *configForm) {
			f.Models = append(f.Models, relayProfile())
			f.Groups = []groupSettings{{ID: "103", Profile: "relay"}}
		})
		start := time.Now()
		run := webTurn(t, p, 8002)
		if run.Usage.Model != 3 || run.ChatFailure != "model:http_502" || run.Memory != "memory_not_requested" ||
			time.Since(start) < 3*time.Second || len(h.messages()) != 1 {
			t.Fatal(run, h.messages())
		}
	})
}

func TestResponsesRetryUnclassifiedGeneration(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := &fakeHost{dir: t.TempDir()}
		calls := 0
		p := pluginForTest(t, h, nil, func(*http.Request) (*http.Response, error) {
			calls++
			switch calls {
			case 1:
				return jsonResponse(`data: {"type":"response.failed","response":{"status":"failed","error":{"message":"Internal server error"}}}`), nil
			case 2:
				return jsonResponse(`{"status":"failed","error":{"code":"relay_specific"}}`), nil
			default:
				return responseText("[SAY]\n恢复成功"), nil
			}
		})
		configureTest(t, p, func(f *configForm) {
			f.Models = append(f.Models, relayProfile())
			f.Groups = []groupSettings{{ID: "103", Profile: "relay"}}
		})
		run := webTurn(t, p, 8003)
		sent := h.messages()
		if run.Usage.Model != 3 || run.ChatFailure != "" || run.Memory != "memory_committed" ||
			len(sent) != 1 || sent[0][1].Text != "恢复成功" {
			t.Fatal(run, sent)
		}
	})
}

func TestResponsesRetryPolicy(t *testing.T) {
	for _, tc := range []struct {
		name        string
		status      int
		body, after string
		retry       bool
	}{
		{"timeout", 408, "", "", true},
		{"throttle", 429, `{"error":{"code":"rate_limit_exceeded"}}`, "4", true},
		{"quota", 429, `{"error":{"code":"insufficient_quota"}}`, "4", false},
		{"unknown limit", 429, "", "", false},
		{"unavailable", 503, "", "12", false},
		{"invalid input", 400, "", "", false},
		{"credentials", 401, "", "", false},
		{"relay error", 200, `{"error":{"code":"server_error"}}`, "", true},
		{"stream failed", 200, `data: {"type":"response.failed","response":{"error":{"code":"server_error"}}}`, "", true},
		{"stream error", 200, `data: {"type":"error","code":"server_error"}`, "", true},
		{"missing code", 200, `{"status":"failed"}`, "", true},
		{"unknown code", 200, `data: {"type":"error","code":"relay_failure"}`, "", true},
		{"empty failure", 200, `data: {"type":"response.failed"}`, "", true},
		{"quota in stream", 200, `data: {"type":"error","code":"insufficient_quota"}`, "", false},
		{"invalid request type", 200, `{"error":{"code":"private","type":"invalid_request_error"}}`, "", false},
		{"auth in stream", 200, `data: {"type":"response.failed","response":{"error":{"code":"invalid_api_key"}}}`, "", false},
		{"policy", 200, `{"status":"failed","error":{"code":"content_policy_violation"}}`, "", false},
		{"context", 200, `{"status":"failed","error":{"code":"context_length_exceeded"}}`, "", false},
		{"canceled", 200, `{"status":"cancelled"}`, "", false},
		{"partial output", 200, `{"status":"failed","output":[{"type":"web_search_call"}]}`, "", false},
		{"filter", 200, `{"status":"incomplete","incomplete_details":{"reason":"content_filter"}}`, "", false},
		{"invalid output", 200, `{"status":"completed","output":[{"type":"unexpected"}]}`, "", false},
		{"hosted tool", 200, `data: {"type":"response.output_item.added","item":{"type":"image_generation_call"}}`, "", false},
		{"hosted failure", 200, "data: {\"type\":\"response.code_interpreter_call.in_progress\"}\n\n" +
			`data: {"type":"error"}`, "", false},
		{"hosted terminal error", 200, "data: {\"type\":\"response.web_search_call.in_progress\"}\n\n" +
			`data: {"type":"response.completed","response":{"status":"failed"}}`, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := jsonResponse(tc.body)
			res.StatusCode = tc.status
			res.Header.Set("Retry-After", tc.after)
			var err error = httpStatus(tc.status)
			if tc.status == 200 {
				_, err = parseResponses(res.Body, responseOptions{}, &usage{})
			}
			delay := responseRetryDelay(res, err, 0)
			if err == nil || (delay > 0) != tc.retry || tc.retry && tc.after == "4" && delay != 4*time.Second {
				t.Fatal(err, delay)
			}
		})
	}
}

func TestResponsesRetryBoundaries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := defaultConfig()
		cfg.Groups = []groupSettings{{ID: "103", Profile: "relay"}}
		cfg.Models = []modelProfile{relayProfile()}
		p := newAssistant()
		p.open, p.config = true, &cfg
		p.client.Transport = transportFunc(func(*http.Request) (*http.Response, error) {
			res := jsonResponse("")
			res.StatusCode = 503
			res.Header.Set("Retry-After", time.Now().Add(5*time.Second).UTC().Format(http.TimeFormat))
			return res, nil
		})
		for _, origin := range []string{"chat", "connection", "scheduled"} {
			job := &task{config: cfg.forGroup("103"), run: runRecord{Group: "103", Origin: origin}}
			timeout := time.Minute
			if origin == "chat" {
				timeout = 2 * time.Second // Too short for the Retry-After date.
			}
			ctx, cancel := context.WithTimeout(t.Context(), timeout)
			start := time.Now()
			_, err := p.requestResponses(ctx, job, nil, responseOptions{}, modelCallLimit)
			cancel()
			if !errors.Is(err, httpStatus(503)) || job.run.Usage.Model != 1 || time.Since(start) != 0 {
				t.Fatal(origin, err, job.run.Usage.Model)
			}
			if origin != "chat" {
				continue
			}
			ctx, cancel = context.WithCancel(t.Context())
			time.AfterFunc(time.Second, cancel)
			_, err = p.requestResponses(ctx, job, nil, responseOptions{}, modelCallLimit)
			if !errors.Is(err, context.Canceled) || job.run.Usage.Model != 2 {
				t.Fatal(err, job.run.Usage.Model)
			}
			_, err = p.requestResponses(t.Context(), job, nil, responseOptions{}, summaryCallLimit)
			if !errors.Is(err, httpStatus(503)) || job.run.Usage.Model != 3 {
				t.Fatal(err, job.run.Usage.Model)
			}
		}
	})
}
