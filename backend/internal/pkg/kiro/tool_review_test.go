package kiro

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestToolReviewFinalResponse(t *testing.T) {
	tool := buildEventStreamFrame(t, "toolUseEvent", map[string]any{
		"toolUseId": "a", "name": "short", "input": `{"n":9007199254740993}`, "stop": true,
	})
	aggregate := buildEventStreamFrame(t, "assistantResponseEvent", map[string]any{
		"toolUses": []any{
			map[string]any{"toolUseId": "b", "name": "lookup", "input": map[string]any{"query": "book"}},
			map[string]any{"toolUseId": "internal", "name": structuredOutputToolName, "input": map[string]any{"answer": "done"}},
		},
	})
	for _, format := range []string{"json", "sse"} {
		t.Run(format, func(t *testing.T) {
			stream := format == "sse"
			input := bytes.Join([][]byte{tool, aggregate,
				buildEventStreamFrame(t, "messageStopEvent", map[string]any{"stopReason": "tool_use"}),
				buildEventStreamFrame(t, "meteringEvent", map[string]any{"usage": 0.5}),
			}, nil)
			var out bytes.Buffer
			calls := 0
			req := KiroRequestContext{
				StructuredOutputToolName: structuredOutputToolName,
				ToolNameMap:              map[string]string{"short": "restored"},
				ReviewTools: func(tools []ReviewTool, complete bool) (any, float64) {
					calls++
					require.True(t, complete)
					require.Equal(t, []ReviewTool{
						{ID: "a", Name: "restored", Input: json.RawMessage(`{"n":9007199254740993}`)},
						{ID: "b", Name: "lookup", Input: json.RawMessage(`{"query":"book"}`)},
					}, tools)
					if stream {
						require.Equal(t, 3, strings.Count(out.String(), "event: content_block_stop"))
						require.NotContains(t, out.String(), "event: message_delta")
						for _, tool := range tools {
							require.Equal(t, string(tool.Input), extractStreamedToolInputJSON(t, out.String(), tool.ID))
						}
					}
					return json.RawMessage(`[{"status":"available","tool_uses":{"a":{},"b":{}}}]`), 0.25
				},
			}
			var results gjson.Result
			if stream {
				res, err := StreamEventStreamAsAnthropicWithContext(context.Background(), bytes.NewReader(input), &out, "model", 0, req)
				require.NoError(t, err)
				require.Equal(t, 0.75, res.Usage.KiroCredits)
				require.Equal(t, 1, strings.Count(out.String(), `"safeguard_results"`))
				require.Equal(t, 1, strings.Count(out.String(), "event: message_delta"))
				require.Equal(t, 1, strings.Count(out.String(), "event: message_stop"))
				require.Less(t, strings.Index(out.String(), "event: message_delta"), strings.Index(out.String(), "event: message_stop"))
				delta := parseAnthropicSSEEvents(t, out.String())["message_delta"]
				results = gjson.GetBytes(delta, "delta.safeguard_results")
				require.Equal(t, 0.75, gjson.GetBytes(delta, "usage._sub2api_kiro_credits").Float())
			} else {
				res, err := ParseNonStreamingEventStreamWithContext(bytes.NewReader(input), "model", req)
				require.NoError(t, err)
				require.Equal(t, 0.75, res.Usage.KiroCredits)
				require.False(t, gjson.GetBytes(res.ResponseBody, "usage._sub2api_kiro_credits").Exists())
				results = gjson.GetBytes(res.ResponseBody, "safeguard_results")
			}
			require.Equal(t, 1, calls)
			require.JSONEq(t, `[{"status":"available","tool_uses":{"a":{},"b":{}}}]`, results.Raw)
		})
	}
}

func TestToolReviewCompleteness(t *testing.T) {
	tool := func(name, input string, stop bool) []byte {
		return buildEventStreamFrame(t, "toolUseEvent", map[string]any{"toolUseId": "a", "name": name, "input": input, "stop": stop})
	}
	valid := tool("lookup", `{"query":"book"}`, true)
	var many []any
	for i := range 33 {
		many = append(many, map[string]any{"toolUseId": strconv.Itoa(i), "name": "lookup", "input": map[string]any{"index": i}})
	}
	for _, tc := range []struct {
		name       string
		frame      []byte
		terminal   string
		complete   bool
		streamOnly bool
	}{
		{"text", buildEventStreamFrame(t, "assistantResponseEvent", map[string]any{"content": "hello"}), "end_turn", true, false},
		{"structured", tool(structuredOutputToolName, `{"answer":1}`, true), "tool_use", true, false},
		{"clean EOF", valid, "", false, false},
		{"truncated", valid, "max_tokens", false, false},
		{"no reason", bytes.Join([][]byte{valid, buildEventStreamFrame(t, "messageStopEvent", map[string]any{})}, nil), "", false, false},
		{"too many", buildEventStreamFrame(t, "assistantResponseEvent", map[string]any{"toolUses": many}), "tool_use", false, false},
		{"malformed structured", tool(structuredOutputToolName, `{"answer":1,}`, true), "tool_use", false, false},
		{"unknown reason", valid, "unknown", false, false},
		{"refusal", valid, "refusal", false, false},
		{"missing tool stop", tool("lookup", "{}", false), "tool_use", false, true},
		{"repaired JSON", tool("lookup", `{"q":1,}`, true), "tool_use", false, false},
		{"over budget", tool("lookup", `{"q":"`+strings.Repeat("x", 210000)+`"}`, true), "tool_use", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var input bytes.Buffer
			_, _ = input.Write(tc.frame)
			if tc.terminal != "" {
				_, _ = input.Write(buildEventStreamFrame(t, "messageStopEvent", map[string]any{"stopReason": tc.terminal}))
			}
			req := KiroRequestContext{StructuredOutputToolName: structuredOutputToolName, ReviewTools: func(tools []ReviewTool, complete bool) (any, float64) {
				require.Equal(t, tc.complete, complete)
				if complete {
					require.Empty(t, tools)
				}
				require.LessOrEqual(t, len(tools), 32)
				for _, tool := range tools {
					require.LessOrEqual(t, len(tool.Input), 200<<10)
				}
				return []string{"results"}, math.Inf(1)
			}}
			if !tc.streamOnly {
				res, err := ParseNonStreamingEventStreamWithContext(bytes.NewReader(input.Bytes()), "model", req)
				require.NoError(t, err)
				require.Zero(t, res.Usage.KiroCredits)
				require.Equal(t, "results", gjson.GetBytes(res.ResponseBody, "safeguard_results.0").String())
			}
			var out bytes.Buffer
			res, err := StreamEventStreamAsAnthropicWithContext(context.Background(), &input, &out, "model", 0, req)
			require.NoError(t, err)
			require.Zero(t, res.Usage.KiroCredits)
			delta := parseAnthropicSSEEvents(t, out.String())["message_delta"]
			require.Equal(t, "results", gjson.GetBytes(delta, "delta.safeguard_results.0").String())
		})
	}
}

func TestToolReviewAmbiguousProviderEvidence(t *testing.T) {
	for _, tc := range []struct {
		name  string
		input string
		stop  map[string]any
	}{
		{"implicit empty input", "", map[string]any{"stopReason": "tool_use"}},
		{"conflicting stop", "{}", map[string]any{"stop_reason": "tool_use", "stopReason": "content_filtered"}},
		{"wrapped conflicting stop", "{}", map[string]any{"stopReason": "refusal", "messageStopEvent": map[string]any{"stopReason": "tool_use"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			frames := bytes.Join([][]byte{
				buildEventStreamFrame(t, "toolUseEvent", map[string]any{"name": "noop", "toolUseId": "id", "input": tc.input, "stop": true}),
				buildEventStreamFrame(t, "messageStopEvent", tc.stop),
			}, nil)
			calls := 0
			req := KiroRequestContext{ReviewTools: func(_ []ReviewTool, complete bool) (any, float64) {
				calls++
				require.False(t, complete)
				return nil, 0
			}}
			_, err := ParseNonStreamingEventStreamWithContext(bytes.NewReader(frames), "model", req)
			require.NoError(t, err)
			var out bytes.Buffer
			_, err = StreamEventStreamAsAnthropicWithContext(context.Background(), bytes.NewReader(frames), &out, "model", 0, req)
			require.NoError(t, err)
			require.Equal(t, 2, calls)
		})
	}
}
