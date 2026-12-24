package kiro

import (
	"bufio"
	"bytes"
	"io"
	"strings"

	"github.com/tidwall/gjson"
)

// ParseClassifierResponse requires a single unchanged text block and a clean
// native stop. Keep observed credits even when the verdict cannot be trusted.
func ParseClassifierResponse(raw []byte, model string) (text string, credits float64, ok bool) {
	result, err := ParseNonStreamingEventStreamWithContext(bytes.NewReader(raw), model, KiroRequestContext{})
	if err != nil {
		usage, _, _ := ReadEventStreamMetadata(bytes.NewReader(raw))
		return "", usage.KiroCredits, false
	}
	credits = result.Usage.KiroCredits
	blocks := gjson.GetBytes(result.ResponseBody, "content").Array()
	if !result.ProviderTerminalObserved || result.StopReason != "end_turn" || len(blocks) != 1 || blocks[0].Get("type").Str != "text" {
		return "", credits, false
	}
	text = blocks[0].Get("text").Str
	if !classifierEventsMatch(raw, model, text) {
		return "", credits, false
	}
	return text, credits, true
}

// Translation supplies the requested model and can normalize a bare tool_use
// stop to end_turn. Check the original frames before trusting either value.
func classifierEventsMatch(raw []byte, model, text string) bool {
	reader := bufio.NewReader(bytes.NewReader(raw))
	stopped := false
	for {
		msg, err := readEventStreamMessage(reader)
		if err == io.EOF {
			return stopped && text == ""
		}
		if err != nil {
			return false
		}
		switch msg.EventType {
		case "assistantResponseEvent", "metadataEvent", "messageMetadataEvent", "messageStopEvent", "message_stop", "usageEvent", "contextUsageEvent", "meteringEvent":
		default:
			return false
		}
		root := gjson.ParseBytes(msg.Payload)
		contentSeen, wrapped, valid := false, false, true
		for _, obj := range []gjson.Result{root, root.Get(msg.EventType)} {
			obj.ForEach(func(key, value gjson.Result) bool {
				switch key.Str {
				case msg.EventType:
					valid = !wrapped
					wrapped = true
				case "modelId", "model", "model_id":
					valid = value.Str == model
				case "stopReason", "stop_reason":
					valid = !stopped && strings.EqualFold(value.Str, "end_turn")
					stopped = true
				case "content":
					valid = msg.EventType == "assistantResponseEvent" && !contentSeen && value.Type == gjson.String && strings.HasPrefix(text, value.Str)
					contentSeen = true
					text = strings.TrimPrefix(text, value.Str)
				case "toolUses":
					valid = value.IsArray() && len(value.Array()) == 0
				}
				return valid
			})
			if !valid {
				return false
			}
		}
	}
}
