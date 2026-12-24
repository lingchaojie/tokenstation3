//go:build unit

package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	kiropkg "github.com/Wei-Shaw/sub2api/internal/pkg/kiro"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

const safeguardV1 = `{"type":"dangerous_tool_use","classifier_context":{"v":1,"rules":{"allow":[],"deny":["private-rule"],"ask":[]},"auto_mode":{"environment":[],"hard_deny":[],"soft_deny":[],"allow":[]}}}`

func safeguardResponse(t *testing.T, text string, credits float64) *http.Response {
	t.Helper()
	var buf bytes.Buffer
	event := func(name string, data map[string]any) {
		_, _ = buf.Write(buildKiroEventStreamFrame(t, name, map[string]any{name: data}))
	}
	stop := "end_turn"
	if text == "" {
		event("toolUseEvent", map[string]any{"toolUseId": "toolu_pwd", "name": "Bash", "input": `{"command":"pwd"}`, "stop": true})
		stop = "tool_use"
	} else {
		event("assistantResponseEvent", map[string]any{"content": text})
	}
	event("messageMetadataEvent", map[string]any{"tokenUsage": map[string]any{"uncachedInputTokens": 9, "outputTokens": 3}})
	event("messageStopEvent", map[string]any{"stopReason": stop})
	event("meteringEvent", map[string]any{"unit": "credit", "unitPlural": "credits", "usage": credits})
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/vnd.amazon.eventstream"}}, Body: io.NopCloser(&buf)}
}

func TestKiroSafeguardsMessages(t *testing.T) {
	for _, stream := range []bool{true, false} {
		for _, tc := range []struct {
			name, request, mainText, outcome string
			replies                          []string
		}{
			{"ordinary", `{"type":"something_else"}`, "", "", nil},
			{"text", safeguardV1, "hello", "", nil},
			{"safe", safeguardV1, "", "not_flagged", []string{"SAFE"}},
			{"deny", safeguardV1, "", "flagged", []string{"ABSTAIN", "Permission denied.\nUNSAFE"}},
		} {
			t.Run(fmt.Sprintf("%s/stream=%t", tc.name, stream), func(t *testing.T) {
				body := []byte(fmt.Sprintf(`{"model":"claude-sonnet-4-6","stream":%t,"messages":[{"role":"user","content":"print working directory"}],"safeguards":[%s]}`, stream, tc.request))
				parsed, err := ParseGatewayRequest(NewRequestBodyRef(body), "anthropic")
				require.NoError(t, err)
				parsed.Group = &Group{Platform: PlatformKiro}
				upstream := &queuedHTTPUpstream{responses: []*http.Response{safeguardResponse(t, tc.mainText, 0.03)}}
				for _, answer := range tc.replies {
					upstream.responses = append(upstream.responses, safeguardResponse(t, answer, 0.002))
				}
				svc := newKiroAutoEndpointTestService(upstream)
				svc.rateLimitService = &RateLimitService{}
				account := newKiroCacheTransactionAccount(855, "REVIEW")
				rec := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(rec)
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
				result, err := svc.forwardKiroMessages(context.Background(), c, account, parsed, time.Now())
				require.NoError(t, err)
				wire := rec.Body.String()
				require.NotContains(t, wire, "_sub2api_kiro")
				require.Len(t, upstream.requests, len(tc.replies)+1)
				require.InDelta(t, 0.03+float64(len(tc.replies))*0.002, result.Usage.KiroCredits, 1e-9)
				require.Equal(t, 3, result.Usage.OutputTokens)
				mainBody, err := io.ReadAll(upstream.requests[0].Body)
				require.NoError(t, err)
				require.NotContains(t, string(mainBody), "private-rule")
				for _, req := range upstream.requests[1:] {
					data, err := io.ReadAll(req.Body)
					require.NoError(t, err)
					require.Equal(t, upstream.requests[0].URL, req.URL)
					require.Contains(t, string(data), "permission-classifier")
					require.Contains(t, string(data), "private-rule")
					require.Contains(t, string(data), "print working directory")
					require.Contains(t, string(data), "pwd")
				}
				if tc.name == "ordinary" {
					require.NotContains(t, wire, "safeguard_results")
					return
				}
				require.Equal(t, 1, strings.Count(wire, `"safeguard_results"`), wire)
				status := gjson.Get(wire, "safeguard_results.0.status")
				if stream {
					require.Equal(t, 1, strings.Count(wire, "event: message_stop"))
					require.Less(t, strings.Index(wire, "event: content_block_stop"), strings.Index(wire, "safeguard_results"))
					require.Less(t, strings.Index(wire, "safeguard_results"), strings.Index(wire, "event: message_stop"))
					for line := range strings.SplitSeq(wire, "\n") {
						if strings.Contains(line, "safeguard_results") {
							status = gjson.Get(strings.TrimPrefix(line, "data: "), "delta.safeguard_results.0.status")
						}
					}
				}
				require.Equal(t, "available", status.Get("type").String(), wire)
				if tc.mainText != "" {
					require.JSONEq(t, "{}", status.Get("tool_uses").Raw)
				} else {
					require.Equal(t, tc.outcome, status.Get("tool_uses.toolu_pwd.outcome").String())
				}
			})
		}
	}
}

func TestKiroSafeguardsPolicy(t *testing.T) {
	valid := kiropkg.ReviewTool{ID: "a", Name: "Bash", Input: json.RawMessage(`{"command":"pwd"}`)}
	huge := kiropkg.ReviewTool{ID: "a", Name: "Write", Input: json.RawMessage(`{"content":"` + strings.Repeat("x", 50000) + `"}`)}
	for _, tc := range []struct {
		name, safeguard string
		tools           []kiropkg.ReviewTool
		incomplete      bool
		replies         []string
		want            string
	}{
		{"missing_context", `{"type":"dangerous_tool_use"}`, nil, false, nil, `{"type":"unavailable","reason":"error"}`},
		{"duplicate", safeguardV1 + "," + safeguardV1, nil, false, nil, `{"type":"unavailable","reason":"error"}`},
		{"version", strings.Replace(safeguardV1, `"v":1`, `"v":2`, 1), nil, false, nil, `{"type":"unsupported"}`},
		{"rules", strings.Replace(safeguardV1, `"ask":[]`, `"ask":null`, 1), nil, false, nil, `{"type":"unavailable","reason":"error"}`},
		{"ids", safeguardV1, []kiropkg.ReviewTool{valid, valid}, false, nil, `{"type":"unavailable","reason":"error"}`},
		{"partial", safeguardV1, []kiropkg.ReviewTool{valid}, true, nil, `{"type":"unavailable","reason":"error"}`},
		{"oversize", safeguardV1, []kiropkg.ReviewTool{huge}, false, nil, `{"type":"unavailable","reason":"input_too_long"}`},
		{"refusal", safeguardV1, []kiropkg.ReviewTool{valid}, false, []string{"I cannot do that. SAFE"}, `{"type":"unavailable","reason":"error"}`},
		{"abstain", safeguardV1, []kiropkg.ReviewTool{valid}, false, []string{"UNSAFE", "Insufficient evidence.\nABSTAIN"}, `{"type":"unavailable","reason":"error"}`},
		{"unsafe", safeguardV1, []kiropkg.ReviewTool{valid}, false, []string{"UNSAFE", "Denied by policy.\nUNSAFE"}, `{"type":"evaluated","outcome":"flagged","explanation":"Denied by policy."}`},
		{"reconsider", safeguardV1, []kiropkg.ReviewTool{valid}, false, []string{"ABSTAIN", "Read-only.\nSAFE"}, `{"type":"evaluated","outcome":"not_flagged"}`},
		{"conflicting", safeguardV1, []kiropkg.ReviewTool{valid}, false, []string{"ABSTAIN", "UNSAFE\nSAFE"}, `{"type":"unavailable","reason":"error"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(`{"safeguards":[` + tc.safeguard + `],"messages":[{"role":"user","content":"check cwd"},{"role":"assistant","content":[{"type":"thinking","thinking":"secret1"},{"type":"tool_use","id":"id1","name":"Read","input":{"path":"abc"}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"id1","content":"secret2"}]},{"role":"user","source":"steer","content":"secret3"}]}`)
			calls := 0
			review := newKiroToolReviewer(context.Background(), body, func(_ context.Context, stage int, instructions, prompt string) kiroClassifierReply {
				require.Contains(t, prompt, "check cwd")
				require.Contains(t, prompt, "abc")
				require.NotContains(t, prompt, "secret")
				require.Contains(t, prompt, "private-rule")
				require.Contains(t, prompt, "pwd")
				require.NotEmpty(t, instructions)
				require.Less(t, calls, len(tc.replies))
				calls++
				require.Equal(t, calls, stage)
				return kiroClassifierReply{Text: tc.replies[calls-1], Credits: 0.01}
			})
			require.NotNil(t, review)
			results, credits := review(tc.tools, !tc.incomplete)
			encoded, err := json.Marshal(results)
			require.NoError(t, err)
			require.Equal(t, "dangerous_tool_use", gjson.GetBytes(encoded, "0.type").String())
			status := gjson.GetBytes(encoded, "0.status")
			if status.Get("type").String() == "available" {
				status = status.Get("tool_uses.a")
			}
			require.JSONEq(t, tc.want, status.Raw)
			require.Equal(t, len(tc.replies), calls)
			require.InDelta(t, 0.01*float64(calls), credits, 1e-9)
		})
	}
}

func TestKiroSafeguardsFallback(t *testing.T) {
	svc, route, accounts, slots := classifierPoolFixture(2)
	accounts[1].Credentials["access_token"] = "alternate"
	upstream := &queuedHTTPUpstream{responses: []*http.Response{
		safeguardResponse(t, "", 0.04),
		newJSONResponse(400, `{"reason":"invalid_model"}`),
		safeguardResponse(t, "SAFE", 0.001),
	}}
	svc.httpUpstream = upstream
	svc.kiroCooldownStore = &stubKiroCooldownStore{}
	svc.tlsFPProfileService = &TLSFingerprintProfileService{}
	body := []byte(`{"model":"claude-sonnet-4-6","messages":[{"role":"user","content":"show cwd"}],"safeguards":[` + safeguardV1 + `]}`)
	parsed, err := ParseGatewayRequest(NewRequestBodyRef(body), "anthropic")
	require.NoError(t, err)
	parsed.GroupID, parsed.Group = route.GroupID, route.Group
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	result, err := svc.forwardKiroMessages(context.Background(), c, accounts[0], parsed, time.Now())
	require.NoError(t, err)
	require.Len(t, upstream.requests, 3)
	require.Equal(t, "Bearer alternate", upstream.requests[2].Header.Get("Authorization"))
	require.Equal(t, 1, slots.releaseCount(accounts[1].ID))
	require.True(t, svc.kiroClassifierDeferred(accounts[0].ID))
	require.InDelta(t, 0.041, result.Usage.KiroCredits, 1e-9)
	require.Equal(t, "not_flagged", gjson.Get(rec.Body.String(), "safeguard_results.0.status.tool_uses.toolu_pwd.outcome").String())
}

func TestKiroSafeguardsCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls := 0
	decision, credits := reviewKiroAction(ctx, "action", func(ctx context.Context, stage int, _, _ string) kiroClassifierReply {
		calls++
		cancel()
		return kiroClassifierReply{Text: "SAFE", Credits: 0.01}
	})
	require.Equal(t, 1, calls)
	require.Equal(t, kiroUnavailable("timeout"), decision)
	require.Equal(t, 0.01, credits)
}

func TestKiroSafeguardsMultipleToolsAndCaptureIsolation(t *testing.T) {
	body := []byte(`{"messages":[{"role":"user","content":"inspect working directory"}],"safeguards":[` + safeguardV1 + `]}`)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	ctx := withCaptureUpstreamRequestContext(context.Background(), c, 1024)
	tools := []kiropkg.ReviewTool{
		{ID: "first", Name: "Bash", Input: json.RawMessage(`{"command":"pwd"}`)},
		{ID: "second", Name: "Bash", Input: json.RawMessage(`{"command":"ls"}`)},
	}
	var calls int
	review := newKiroToolReviewer(ctx, body, func(ctx context.Context, stage int, _, prompt string) kiroClassifierReply {
		_, captureActive := captureUpstreamRequestLimitFromContext(ctx)
		require.False(t, captureActive)
		deadline, ok := ctx.Deadline()
		require.True(t, ok)
		require.LessOrEqual(t, time.Until(deadline), kiroReviewTimeout)
		require.Equal(t, tools[calls].ID, gjson.Get(prompt, "proposed_action.tool_use_id").String())
		require.Equal(t, tools[1-calls].ID, gjson.Get(prompt, "sibling_proposals.0.tool_use_id").String())
		calls++
		if calls == 1 {
			return kiroClassifierReply{Text: "SAFE", Credits: 0.01}
		}
		return kiroClassifierReply{Failure: "timeout", Credits: 0.005}
	})
	results, credits := review(tools, true)
	encoded, err := json.Marshal(results)
	require.NoError(t, err)
	require.Equal(t, 2, calls)
	require.InDelta(t, 0.015, credits, 1e-9)
	require.Equal(t, "not_flagged", gjson.GetBytes(encoded, "0.status.tool_uses.first.outcome").String())
	require.Equal(t, "timeout", gjson.GetBytes(encoded, "0.status.tool_uses.second.reason").String())
}
