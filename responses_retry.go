package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Replay only this serialized request. Uploads, local tools, artifact downloads
// and QQ delivery all live outside the loop. Scheduled runs retry separately.
func (p *assistant) requestResponses(ctx context.Context, t *task, data []byte, opts responseOptions, callLimit int) (responseReply, error) {
	var headers http.Header
	if opts.sessionID != "" {
		headers = http.Header{"Session-Id": {opts.sessionID}, "Thread-Id": {opts.sessionID}}
	}
	progressSent := false
	if send := opts.progress; send != nil {
		opts.progress = func(text string) {
			progressSent = true
			send(text)
		}
	}
	for attempt := 0; ; attempt++ {
		if err := p.checkTask(ctx, t); err != nil {
			return responseReply{}, err
		}
		p.beginDecision(t, callLimit)
		t.run.Usage.Model++
		var reply responseReply
		res, err := postRequest(ctx, p.client, t.config.ModelURL+"/responses", t.config.ModelKey, "application/json", bytes.NewReader(data), headers)
		if err == nil {
			if res.StatusCode == http.StatusOK || res.StatusCode == http.StatusCreated {
				reply, err = parseResponses(res.Body, opts, &t.run.Usage)
			} else {
				err = httpStatus(res.StatusCode)
			}
		}
		var delay time.Duration
		if err != nil && t.run.Origin == "chat" && attempt < 2 && t.run.Usage.Model < callLimit && ctx.Err() == nil {
			delay = responseRetryDelay(res, err, attempt)
		}
		if res != nil {
			res.Body.Close()
		}
		if ctx.Err() != nil {
			return responseReply{}, ctx.Err()
		}
		deadline, limited := ctx.Deadline()
		if delay == 0 || limited && time.Until(deadline) <= delay {
			return reply, err
		}
		if err := waitContext(ctx, delay); err != nil {
			return responseReply{}, err
		}
		if progressSent { // Never repeat progress, even if QQ did not confirm it.
			opts.progress = nil
		}
	}
}

func temporaryRateLimit(res *http.Response) bool {
	var body struct {
		Error struct {
			Code string `json:"code"`
			Type string `json:"type"`
		} `json:"error"`
	}
	// A 429 can also mean exhausted credits. Never log the provider payload.
	_ = json.NewDecoder(io.LimitReader(res.Body, 16<<10)).Decode(&body)
	switch body.Error.Code {
	case "rate_limit_exceeded", "slow_down":
		return true
	case "":
		return body.Error.Type == "rate_limit_error" || body.Error.Type == "" && res.Header.Get("Retry-After") != ""
	}
	return false
}

// Zero means stop. Don't hold a group's queue for a long Retry-After or
// retry sooner than the service permits.
func responseRetryDelay(res *http.Response, err error, attempt int) time.Duration {
	var header http.Header
	if res != nil {
		header = res.Header
	}
	if strings.EqualFold(header.Get("X-Should-Retry"), "false") {
		return 0
	}
	if _, temporary := err.(transientFailure); !temporary {
		if !retryableHTTP(err) || err == httpStatus(501) || err == httpStatus(505) {
			return 0
		}
		if err == httpStatus(429) && !temporaryRateLimit(res) {
			return 0
		}
	}
	delay := time.Second<<attempt + rand.N(250*time.Millisecond)
	value := header.Get("Retry-After")
	if seconds, err := strconv.ParseUint(value, 10, 32); err == nil {
		delay = max(delay, time.Duration(seconds)*time.Second)
	} else if when, err := http.ParseTime(value); err == nil {
		delay = max(delay, time.Until(when))
	}
	if delay > 10*time.Second {
		return 0
	}
	return delay
}
