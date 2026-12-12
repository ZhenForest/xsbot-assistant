package main

import (
	"encoding/json"
	"errors"
	"slices"
)

const (
	nativeSearch = "deepseek_web_search"
	nativeRead   = "deepseek_read_url"
)

func nativeWebTool(name string) bool {
	return name == nativeSearch || name == nativeRead
}

func hasNativeWeb(tools []modelTool) bool {
	return slices.ContainsFunc(tools, func(t modelTool) bool { return nativeWebTool(t.Type) })
}

type serverUsage struct {
	Search int64 `json:"tool_search"`
	Fetch  int64 `json:"tool_fetch"`
	Image  int64 `json:"tool_image_search"`
}

func (u *usage) addServerUsage(v serverUsage) error {
	for _, n := range []int64{v.Search, v.Fetch, v.Image} {
		if n < 0 || n > 1<<32 {
			return errors.New("response_invalid")
		}
	}
	u.Server.Search += v.Search
	u.Server.Fetch += v.Fetch
	u.Server.Image += v.Image
	return nil
}

// Inspect only the fields needed locally. Replay the original array so null
// metadata, per-step reasoning, signatures and unknown fields survive.
type serverStep struct {
	Calls []struct {
		Type   string `json:"type"`
		Status string `json:"status"`
		Error  struct {
			Code string `json:"code"`
		} `json:"error"`
	} `json:"calls"`
}

func inspectServerCalls(raw json.RawMessage, allowed []string, u *usage) bool {
	if len(raw) == 0 {
		return true
	}
	var steps []serverStep
	if json.Unmarshal(raw, &steps) != nil || len(steps) == 0 {
		return false
	}
	for _, step := range steps {
		if len(step.Calls) == 0 {
			return false
		}
		for _, call := range step.Calls {
			if !nativeWebTool(call.Type) || !slices.Contains(allowed, call.Type) {
				return false
			}
			if u != nil && call.Status == "failed" {
				code := call.Error.Code
				switch code {
				case "url_not_accessible", "url_not_allowed", "unavailable":
				default:
					code = "unknown"
				}
				if !slices.Contains(u.ServerErrors, code) {
					u.ServerErrors = append(u.ServerErrors, code)
				}
			}
		}
	}
	return true
}

type webCitation struct {
	Start int    `json:"start_index"`
	End   int    `json:"end_index"`
	URL   string `json:"url"`
}

func webCitations(raw json.RawMessage) []webCitation {
	var items []json.RawMessage
	if json.Unmarshal(raw, &items) != nil {
		return nil
	}
	var out []webCitation
	for _, item := range items {
		var a struct {
			Type     string      `json:"type"`
			Citation webCitation `json:"url_citation"`
		}
		a.Citation.Start = -1
		if json.Unmarshal(item, &a) != nil || a.Type != "url_citation" {
			continue
		}
		c := a.Citation
		link, ok := webLink(c.URL)
		if !ok || c.Start < 0 || c.End <= c.Start {
			continue
		}
		c.URL = link
		out = append(out, c)
	}
	return out
}
