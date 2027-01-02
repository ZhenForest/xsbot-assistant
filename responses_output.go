package main

import (
	"cmp"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"
)

const generatedMediaBytes = 20 << 20 // All decoded images and generated files for one task.

// Keep raw items for stateless continuation. Image bytes count against
// the request body limit, not the local text estimate.
type responseReply struct {
	Content    answerContent
	Calls      []functionCall
	Refused    bool
	Items      []json.RawMessage
	imageChars int
}

func (r responseReply) finalText(limit int) string {
	if r.Refused || len(r.Calls) != 0 {
		return ""
	}
	return r.Content.singleText(limit)
}

// Only capabilities declared on this request may produce hosted results.
type responseOptions struct {
	sessionID          string
	web, video, images bool
	code               *responseCode
	progress           func(string)
}

// Stream progress only needs message fields, never a copy of image data.
type responseMessage struct {
	Type    string            `json:"type"`
	Status  string            `json:"status"`
	Role    string            `json:"role"`
	Phase   string            `json:"phase"`
	Content []responseContent `json:"content"`
}

type responseItem struct {
	responseMessage
	functionCall
	Execution    string          `json:"execution"`
	Action       json.RawMessage `json:"action"`
	Result       string          `json:"result"`
	OutputFormat string          `json:"output_format"`
	ContainerID  string          `json:"container_id"`
}

type responseContent struct {
	Type        string             `json:"type"`
	Text        string             `json:"text"`
	Refusal     string             `json:"refusal"`
	Annotations []responseCitation `json:"annotations"`
}

type responseCitation struct {
	Type        string `json:"type"`
	Filename    string `json:"filename"`
	ContainerID string `json:"container_id"`
	FileID      string `json:"file_id"`
	Index       int    `json:"index"`
}

// Progress is a stream-only side effect. Never reconstruct it from a final
// snapshot (including a relay returning JSON despite stream:true).
func streamProgress(send func(string)) func(int, json.RawMessage) {
	if send == nil {
		return nil
	}
	sent := make(map[int]bool)
	return func(index int, raw json.RawMessage) {
		var item responseMessage
		if sent[index] || json.Unmarshal(raw, &item) != nil || item.Type != "message" ||
			item.Role != "assistant" || item.Phase != "commentary" ||
			(item.Status != "" && item.Status != "completed") {
			return
		}
		text, refused, err := item.messageText()
		if err == nil && !refused && text != "" && len(text) <= answerTextLimit && !sandboxLink.MatchString(text) {
			sent[index] = true
			send(text)
		}
	}
}

func parseResponses(raw io.Reader, opts responseOptions, u *usage) (responseReply, error) {
	res, err := completedEnvelope(raw, opts)
	if err != nil {
		return responseReply{}, err
	}
	if res.Usage.Input < 0 || res.Usage.Output < 0 || res.Usage.Input > 1<<32 || res.Usage.Output > 1<<32 {
		return responseReply{}, errors.New("response_invalid")
	}
	u.Input += res.Usage.Input
	u.Output += res.Usage.Output
	// A relay may omit or misreport cache details. Count an explicit zero
	// as a miss, but keep unknown samples out of both sides of the ratio.
	var details struct {
		Cached *int64 `json:"cached_tokens"`
	}
	if res.Usage.Input > 0 && json.Unmarshal(res.Usage.InputDetails, &details) == nil &&
		details.Cached != nil && *details.Cached >= 0 && *details.Cached <= res.Usage.Input {
		u.Cache.Input += res.Usage.Input
		u.Cache.Cached += *details.Cached
	}

	var reply responseReply
	var messages []responseItem
	explicit := false
	for _, rawItem := range res.Output {
		var v responseItem
		if json.Unmarshal(rawItem, &v) != nil {
			return responseReply{}, errors.New("response_invalid")
		}
		switch v.Type {
		case "reasoning", "reasoning_deadline", "current_time_reminder":
			// Opaque, never visible. Preserve original bytes for tool continuation.
		case "video_read_call", "video_read_call_output", "video_metadata_call", "video_metadata_call_output":
			if !opts.video || (v.Execution != "" && v.Execution != "server") {
				return responseReply{}, errors.New("unexpected_video_read")
			}
		case "web_search_call":
			if !opts.web {
				return responseReply{}, errors.New("unexpected_web_search")
			}
			var action struct {
				Type string `json:"type"`
			}
			if len(v.Action) != 0 && json.Unmarshal(v.Action, &action) != nil {
				return responseReply{}, errors.New("response_invalid")
			}
			switch action.Type {
			case "search":
				u.Search++
			case "open_page", "find_in_page":
				u.Fetch++
			}
		case "function_call":
			if v.Status != "" && v.Status != "completed" {
				return responseReply{}, errors.New("invalid_tool_call")
			}
			reply.Calls = append(reply.Calls, v.functionCall)
		case "message":
			if v.Role != "assistant" || (v.Status != "" && v.Status != "completed") {
				return responseReply{}, errors.New("response_invalid")
			}
			switch v.Phase {
			case "commentary":
				continue
			case "final_answer":
				explicit = true
			case "": // Older models and relays omit phase.
			default:
				return responseReply{}, errors.New("unexpected_message_phase")
			}
			messages = append(messages, v)
		case "image_generation_call":
			if !opts.images {
				return responseReply{}, errors.New("unexpected_image_generation")
			}
			u.Images++
			messages = append(messages, v)
		case "code_interpreter_call":
			if opts.code == nil {
				return responseReply{}, errors.New("unexpected_code_interpreter")
			}
			u.CodeCalls++
			if v.Status != "completed" || !containerToken(v.ContainerID) {
				return responseReply{}, errors.New("code_interpreter_failed")
			}
			opts.code.remember(v.ContainerID)
		default:
			return responseReply{}, errors.New("unexpected_output_item")
		}
	}

	// A local call suspends the turn. Only completed images survive as
	// deliverables; all items (including commentary) are replayed verbatim.
	if len(reply.Calls) != 0 {
		reply.Items = res.Output
	}
	var texts []string
	plain := false
	flush := func() {
		if text := strings.TrimSpace(strings.Join(texts, "\n")); text != "" {
			reply.Content = append(reply.Content, answerBlock{Text: text, plain: plain})
		}
		texts = nil
		plain = false
	}
	for _, v := range messages {
		if v.Type == "image_generation_call" {
			image, err := v.image(generatedMediaBytes - u.imageBytes)
			if err != nil {
				return responseReply{}, err
			}
			u.imageBytes += len(image)
			reply.imageChars += len(v.Result)
			flush()
			reply.Content = append(reply.Content, answerBlock{Image: image})
			continue
		}
		if explicit && v.Phase == "" {
			continue
		}
		text, refusal, err := v.messageText()
		if err != nil {
			return responseReply{}, err
		}
		if refusal {
			if len(reply.Calls) != 0 {
				return responseReply{}, errors.New("invalid_tool_call")
			}
			reply.Refused = true
		}
		if len(reply.Calls) == 0 {
			if opts.code != nil && !refusal {
				if err := opts.code.collect(v.Content); err != nil {
					return responseReply{}, err
				}
			}
			texts = append(texts, text)
			plain = plain || refusal
		}
	}
	flush()
	if len(reply.Calls) == 0 {
		hasFiles := !reply.Refused && opts.code != nil && len(opts.code.files) > 0
		reply.Content = cleanFileLinks(reply.Content, hasFiles)
	}
	return reply, nil
}

func (v responseItem) image(remaining int) ([]byte, error) {
	if v.Status == "failed" {
		return nil, errors.New("image_generation_failed")
	}
	if v.Status != "completed" || v.Result == "" {
		return nil, errors.New("invalid_image_result")
	}
	if len(v.Result) > base64.StdEncoding.EncodedLen(remaining) {
		return nil, errors.New("image_output_too_large")
	}
	data, err := base64.StdEncoding.DecodeString(v.Result)
	if err != nil {
		return nil, errors.New("invalid_image_result")
	}
	if len(data) > remaining {
		return nil, errors.New("image_output_too_large")
	}
	format, err := imageFormat(data, 0)
	if err != nil || (v.OutputFormat != "" && v.OutputFormat != format) {
		return nil, errors.New("invalid_image_result")
	}
	return data, nil
}

func (v responseMessage) messageText() (text string, refused bool, err error) {
	var parts []string
	for _, part := range v.Content {
		switch part.Type {
		case "refusal":
			if strings.TrimSpace(part.Refusal) == "" {
				return "", false, errors.New("response_invalid")
			}
			refused = true
			parts = append(parts, part.Refusal)
		case "output_text":
			if len(part.Annotations) > 128 || len(part.Text) > 256<<10 {
				return "", false, errors.New("response_invalid")
			}
			parts = append(parts, part.textWithFileCitations())
		default:
			return "", false, errors.New("unexpected_message_content")
		}
	}
	return strings.TrimSpace(strings.Join(parts, "\n")), refused, nil
}

// Offsets refer to the original content part. Insert in one pass before
// joining parts so Unicode text and equal-position citations stay in order.
func (part responseContent) textWithFileCitations() string {
	if len(part.Annotations) == 0 {
		return part.Text
	}
	type insertion struct {
		at   int
		text string
	}
	var inserts []insertion
	seen := map[string]bool{}
	runes := []rune(part.Text)
	for _, a := range part.Annotations {
		if a.Type != "file_citation" || a.Filename == "" || len(a.Filename) > 512 || strings.ContainsAny(a.Filename, "/\\\r\n\x00") {
			continue
		}
		at := a.Index
		value := "【" + a.Filename + "】"
		if seen[value] || strings.Contains(part.Text, value) {
			continue
		}
		seen[value] = true
		if at < 0 || at > len(runes) {
			at = len(runes)
		}
		inserts = append(inserts, insertion{at, value})
	}
	slices.SortStableFunc(inserts, func(a, b insertion) int { return cmp.Compare(a.at, b.at) })
	var b strings.Builder
	last := 0
	for _, ins := range inserts {
		b.WriteString(string(runes[last:ins.at]))
		b.WriteString(" " + ins.text + " ")
		last = ins.at
	}
	b.WriteString(string(runes[last:]))
	return b.String()
}
