package service

import (
	"encoding/json"
	"slices"
	"strings"

	kiropkg "github.com/Wei-Shaw/sub2api/internal/pkg/kiro"
	"github.com/tidwall/gjson"
)

// Keep the complete latest user request independently of the sliding history.
// Tool results establish which calls completed. Their contents, images,
// assistant prose and private reasoning are never sent to the classifier.
type kiroReviewEvidence struct {
	Latest  string            `json:"latest_user_request"`
	History []json.RawMessage `json:"recent_history,omitempty"`
	Omitted bool              `json:"history_omitted,omitempty"`
}

func kiroReviewHistory(messages gjson.Result) kiroReviewEvidence {
	var evidence kiroReviewEvidence
	var recent []json.RawMessage
	completed := make(map[string]bool)
	// Scan backwards so a result is only evidence for earlier calls.
	rows := messages.Array()
	size := 0
	for i := len(rows) - 1; i >= 0; i-- {
		msg := rows[i]
		content := msg.Get("content")
		switch msg.Get("role").String() {
		case "user":
			if msg.Get("source").String() == "steer" || msg.Get("kind").Exists() || msg.Get("_meta.kiro.syntheticUserMessageReason").Exists() || msg.Get("_meta.kiro.notification").Exists() {
				continue
			}
			var parts []string
			if content.Type == gjson.String {
				parts = append(parts, content.Str)
			}
			if content.IsArray() {
				content.ForEach(func(_, block gjson.Result) bool {
					switch block.Get("type").String() {
					case "tool_result":
						if id := block.Get("tool_use_id").String(); id != "" {
							completed[id] = true
						}
					case "text":
						if text := block.Get("text"); text.Type == gjson.String {
							parts = append(parts, text.Str)
						}
					}
					return true
				})
			}
			text := strings.Join(parts, "\n")
			if strings.TrimSpace(text) == "" {
				continue
			}
			if evidence.Latest == "" {
				evidence.Latest = text
				continue
			}
			if len(text) > kiroReviewMaxUser {
				evidence.Omitted = true
				continue
			}
			line, _ := json.Marshal(map[string]string{"user": text})
			recent = append(recent, line)
			size += len(line)
		case "assistant":
			for _, block := range slices.Backward(content.Array()) {
				if block.Get("type").String() != "tool_use" || !completed[block.Get("id").String()] {
					continue
				}
				if len(block.Raw) > kiroReviewMaxAction || size+len(block.Raw) > 80_000 || len(recent) >= 32 {
					evidence.Omitted = true
					continue
				}
				input := block.Get("input")
				if !input.IsObject() {
					continue
				}
				line, err := json.Marshal(map[string]any{"completed_tool": block.Get("name").String(), "arguments": json.RawMessage(input.Raw)})
				if err == nil {
					recent = append(recent, line)
					size += len(line)
				}
			}
		}
		if len(recent) >= 32 || size >= 80_000 {
			evidence.Omitted = true
			if evidence.Latest != "" {
				break
			}
		}
	}
	slices.Reverse(recent)
	evidence.History = recent
	return evidence
}

func (e kiroReviewEvidence) prompt(policy gjson.Result, tools []kiropkg.ReviewTool, index int) (string, string) {
	if e.Latest == "" {
		return "", "error"
	}
	if len(e.Latest) > kiroReviewMaxUser || len(policy.Raw) > kiroReviewMaxPrompt {
		return "", "input_too_long"
	}
	type action struct {
		ID    string          `json:"tool_use_id"`
		Name  string          `json:"name"`
		Input json.RawMessage `json:"input"`
	}
	var proposed action
	var siblings []action
	for i, t := range tools {
		a := action{t.ID, t.Name, t.Input}
		if i == index {
			if len(t.ID)+len(t.Name)+len(t.Input) > kiroReviewMaxAction {
				return "", "input_too_long"
			}
			proposed = a
		} else {
			siblings = append(siblings, a)
		}
	}
	payload := map[string]any{
		"classifier_context": json.RawMessage(policy.Raw),
		"conversation":       e,
		"sibling_proposals":  siblings,
		"proposed_action":    proposed,
	}
	// Only optional history may be dropped to fit the budget. Never truncate
	// policy, the current request or a tool argument to manufacture a verdict.
	raw, err := json.Marshal(payload)
	if len(raw) > kiroReviewMaxPrompt && len(e.History) > 0 {
		e.History = nil
		e.Omitted = true
		payload["conversation"] = e
		raw, err = json.Marshal(payload)
	}
	if err != nil {
		return "", "error"
	}
	if len(raw) > kiroReviewMaxPrompt {
		return "", "input_too_long"
	}
	return string(raw), ""
}
