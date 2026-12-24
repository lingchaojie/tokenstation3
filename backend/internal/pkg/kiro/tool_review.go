package kiro

import (
	"encoding/json"
	"strings"

	"github.com/tidwall/gjson"
)

// ReviewTool describes a tool block exactly as delivered to the client.
type ReviewTool struct {
	ID, Name string
	Input    json.RawMessage
}

// ToolReviewer runs once at the end of a translated response. An incomplete
// batch must never be used to grant permission, even if a tool looks valid.
type ToolReviewer func(tools []ReviewTool, complete bool) (results any, credits float64)

const (
	maxReviewTools = 32
	maxReviewBytes = 200 << 10
)

type toolReview struct {
	reviewer      ToolReviewer
	tools         []ReviewTool
	size          int
	cleanTerminal bool
	incomplete    bool
}

func newToolReview(reviewer ToolReviewer) *toolReview {
	if reviewer == nil {
		return nil
	}
	return &toolReview{reviewer: reviewer}
}

func cleanReviewStop(reason string) bool {
	return reason == "end_turn" || reason == "tool_use"
}

// Inspect both representations before normalization can hide a refusal or
// duplicate field. Ordinary translation keeps its existing compatibility rules.
func cleanNativeReviewStop(msg *eventStreamMessage) bool {
	root := gjson.ParseBytes(msg.Payload)
	var reason string
	count, wrappers := 0, 0
	for _, obj := range []gjson.Result{root, root.Get(msg.EventType)} {
		obj.ForEach(func(key, value gjson.Result) bool {
			switch key.Str {
			case msg.EventType:
				wrappers++
			case "stopReason", "stop_reason":
				count++
				reason = strings.ToLower(strings.TrimSpace(value.Str))
			}
			return true
		})
	}
	return wrappers <= 1 && count == 1 && cleanReviewStop(reason)
}

// The translator can repair malformed JSON for compatibility. Such repairs
// must not make incomplete provider evidence eligible for a safe decision.
func (r *toolReview) checkOriginalInput(tool KiroToolUse) {
	if r != nil && tool.TruncatedRaw != "" && !gjson.Valid(tool.TruncatedRaw) {
		r.incomplete = true
	}
}

func (r *toolReview) addObject(id, name string, input map[string]any) {
	if r == nil || r.incomplete {
		return
	}
	if _, ok := boundedJSONEncodedSize(input, maxReviewBytes-r.size, 0); !ok {
		r.incomplete = true
		return
	}
	raw, err := json.Marshal(input)
	if err != nil {
		r.incomplete = true
		return
	}
	r.add(id, name, string(raw))
}

func (r *toolReview) add(id, name, input string) {
	if r == nil || r.incomplete {
		return
	}
	size := len(id) + len(name) + len(input)
	if len(r.tools) >= maxReviewTools || size > maxReviewBytes-r.size {
		r.incomplete = true
		return
	}
	r.size += size
	r.tools = append(r.tools, ReviewTool{ID: strings.Clone(id), Name: strings.Clone(name), Input: json.RawMessage(input)})
}

func (r *toolReview) finish(target map[string]any, usage *Usage, stopReason string) {
	if r == nil {
		return
	}
	// A translated stop reason can be synthesized at EOF or overridden by
	// structured output. Require a clean native terminal as well.
	results, credits := r.reviewer(r.tools, r.cleanTerminal && !r.incomplete && cleanReviewStop(stopReason))
	if results != nil {
		target["safeguard_results"] = results
	}
	// Invalid auxiliary metering must not discard the main reply or its usage.
	_ = addKiroCreditsChecked(usage, credits)
}
