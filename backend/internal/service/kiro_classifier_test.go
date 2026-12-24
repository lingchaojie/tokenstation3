//go:build unit

package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type classifierTestUpstream struct {
	HTTPUpstream
	send func(*http.Request, string, int64, int, *tlsfingerprint.Profile) (*http.Response, error)
}

func (u classifierTestUpstream) DoWithTLS(req *http.Request, proxy string, id int64, concurrency int, profile *tlsfingerprint.Profile) (*http.Response, error) {
	return u.send(req, proxy, id, concurrency, profile)
}

func TestCallKiroClassifierRequest(t *testing.T) {
	for _, tc := range []struct {
		mode, url, header string
	}{
		{KiroEndpointModeQ, "https://q.us-east-1.amazonaws.com/generateAssistantResponse", ""},
		{KiroEndpointModeKRS, "https://runtime.us-east-1.kiro.dev/generateAssistantResponse", "arn:aws:codewhisperer:us-east-1:123456789012:profile/test"},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			account := newKiroCacheTransactionAccount(77, "test")
			account.Credentials["model_mapping"] = map[string]any{"permission-classifier": "other"}
			account.Proxy = &Proxy{ID: 12, Protocol: "http", Host: "proxy.test", Port: 3128}
			account.ProxyID = &account.Proxy.ID
			service := newKiroAutoEndpointTestService(nil)
			service.httpUpstream = classifierTestUpstream{send: func(req *http.Request, proxy string, id int64, concurrency int, profile *tlsfingerprint.Profile) (*http.Response, error) {
				require.Equal(t, "http://proxy.test:3128", proxy)
				require.Equal(t, int64(77), id)
				require.Equal(t, 1, concurrency)
				require.Equal(t, tc.url, req.URL.String())
				require.Equal(t, "Bearer access-token", req.Header.Get("Authorization"))
				require.Equal(t, tc.header, req.Header.Get("x-amzn-kiro-profile-arn"))
				require.Contains(t, req.UserAgent(), buildKiroMachineID(account))
				body, err := io.ReadAll(req.Body)
				require.NoError(t, err)
				conversation := gjson.GetBytes(body, "conversationState.conversationId").String()
				require.NoError(t, uuid.Validate(conversation))
				require.JSONEq(t, fmt.Sprintf(`{
                    "profileArn":"arn:aws:codewhisperer:us-east-1:123456789012:profile/test",
                    "conversationState":{"conversationId":%[1]q,"rootConversationId":%[1]q,
                    "agentTaskType":"vibe","chatTriggerType":"MANUAL",
                    "history":[{"userInputMessage":{"modelId":"permission-classifier","origin":"AI_EDITOR","content":"instructions"}},
                               {"assistantResponseMessage":{"content":"Understood."}}],
                    "currentMessage":{"userInputMessage":{"modelId":"permission-classifier","origin":"AI_EDITOR","content":"evidence"}}}}`, conversation), string(body))
				return newKiroCacheTransactionSuccessResponse(t, "UNSAFE"), nil
			}}
			got := service.callKiroClassifier(context.Background(), account, buildKiroEndpoints(account, tc.mode)[0], "instructions", "evidence")
			require.Equal(t, kiroClassifierReply{Text: "UNSAFE"}, got)
			require.NotContains(t, account.Credentials, "machine_id")
		})
	}
}

func TestCallKiroClassifierStrictEventStream(t *testing.T) {
	frame := func(name, body string) []byte {
		return kiroAWSFailureFrame(t, body, [2]string{":event-type", name})
	}
	answer := frame("assistantResponseEvent", `{"content":"SAFE","modelId":"permission-classifier"}`)
	stop := frame("metadataEvent", `{"stopReason":"END_TURN","tokenUsage":{"outputTokens":1}}`)
	meter := frame("meteringEvent", `{"usage":0.012,"unit":"credit","unitPlural":"credits"}`)
	contextUsage := frame("contextUsageEvent", `{"contextUsagePercentage":0.3}`)
	join := func(parts ...[]byte) []byte { return bytes.Join(parts, nil) }
	bad := kiroClassifierReply{Failure: "error", Credits: 0.012}
	for _, tc := range []struct {
		name string
		body []byte
		want kiroClassifierReply
	}{
		{"native success", join(answer, stop, contextUsage, meter), kiroClassifierReply{Text: "SAFE", Credits: 0.012}},
		{"no metering", join(answer, stop), kiroClassifierReply{Text: "SAFE"}},
		{"split content", join(frame("assistantResponseEvent", `{"content":"UN"}`), answer, stop, meter), kiroClassifierReply{Text: "UNSAFE", Credits: 0.012}},
		{"wrong model", join(frame("assistantResponseEvent", `{"assistantResponseEvent":{"modelId":"claude","content":"SAFE"}}`), stop, meter), bad},
		{"wrong metadata model", join(answer, frame("metadataEvent", `{"modelId":"other","stopReason":"end_turn"}`), meter), bad},
		{"missing terminal", join(answer, meter), bad},
		{"malformed trailer", join(answer, stop, meter, []byte{1}), bad},
		{"empty content", join(stop, meter), bad},
		{"tool stop without tool", join(answer, frame("metadataEvent", `{"stopReason":"tool_use"}`), meter), bad},
		{"refused", join(answer, frame("metadataEvent", `{"stopReason":"content_filtered"}`), meter), bad},
		{"token limit", join(answer, frame("metadataEvent", `{"stopReason":"max_tokens"}`), meter), bad},
		{"tool call", join(answer, frame("assistantResponseEvent", `{"toolUses":[{"name":"go","toolUseId":"id","input":{}}]}`), stop, meter), bad},
		{"reasoning", join(frame("reasoningContentEvent", `{"text":"explanation"}`), answer, stop, meter), bad},
		{"ambiguous text", join(frame("assistantResponseEvent", `{"content":"UNSAFE","content":"SAFE"}`), stop, meter), bad},
		{"malformed frame", join(answer, stop[:len(stop)-1]), kiroClassifierReply{Failure: "error"}},
		{"oversized", join(frame("assistantResponseEvent", `{"content":"SAFE","other":"`+strings.Repeat("x", 1<<20)+`"}`), stop), kiroClassifierReply{Failure: "error"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := &queuedHTTPUpstream{responses: []*http.Response{newJSONResponse(200, string(tc.body))}}
			account := newKiroCacheTransactionAccount(77, "test")
			got := newKiroAutoEndpointTestService(u).callKiroClassifier(context.Background(), account, buildKiroEndpoints(account, KiroEndpointModeQ)[0], "check", "private")
			require.Equal(t, tc.want, got)
			require.Len(t, u.requests, 1)
		})
	}
}

func TestCallKiroClassifierFailures(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
		want   kiroClassifierReply
	}{
		{400, `{"reason":"invalid_model","message":"private"}`, kiroClassifierReply{Failure: "invalid_model", Retry: true}},
		{400, `{"message":"Invalid model requested"}`, kiroClassifierReply{Failure: "invalid_model", Retry: true}},
		{400, `{"message":"modelId is required"}`, kiroClassifierReply{Failure: "error"}},
		{401, "private", kiroClassifierReply{Failure: "error", Retry: true}},
		{402, "private", kiroClassifierReply{Failure: "error", Retry: true}},
		{403, "private", kiroClassifierReply{Failure: "error", Retry: true}},
		{429, "private", kiroClassifierReply{Failure: "rate_limit", Retry: true}},
		{503, "private", kiroClassifierReply{Failure: "error", Retry: true}},
	} {
		t.Run(fmt.Sprint(tc.status), func(t *testing.T) {
			u := &queuedHTTPUpstream{responses: []*http.Response{newJSONResponse(tc.status, tc.body)}}
			account := newKiroCacheTransactionAccount(77, "test")
			svc := newKiroAutoEndpointTestService(u)
			repo := &recordingKiroTempUnschedRepo{}
			cooldown := &kiroAWSExceptionCooldownStore{}
			svc.accountRepo, svc.kiroCooldownStore = repo, cooldown
			got := svc.callKiroClassifier(context.Background(), account, buildKiroEndpoints(account, KiroEndpointModeQ)[0], "check", "private")
			require.Equal(t, tc.want, got)
			require.Len(t, u.requests, 1)
			require.False(t, repo.called)
			require.Zero(t, cooldown.marks)
		})
	}
}

func TestCallKiroClassifierGatesAndTimeout(t *testing.T) {
	account := newKiroCacheTransactionAccount(77, "test")
	endpoint := buildKiroEndpoints(account, KiroEndpointModeQ)[0]
	u := &queuedHTTPUpstream{}
	svc := newKiroAutoEndpointTestService(u)
	until := time.Now().Add(time.Hour)
	svc.accountRepo = &kiroOverageAuthorityRepo{until: &until}
	require.NotEmpty(t, svc.callKiroClassifier(context.Background(), account, endpoint, "check", "private").Failure)
	svc.accountRepo = nil
	svc.kiroCooldownStore = &stubKiroCooldownStore{reserveErr: errors.New("private")}
	require.NotEmpty(t, svc.callKiroClassifier(context.Background(), account, endpoint, "check", "private").Failure)
	require.Empty(t, u.requests)
	svc.kiroCooldownStore = &stubKiroCooldownStore{}
	svc.httpUpstream = classifierTestUpstream{send: func(req *http.Request, _ string, _ int64, _ int, _ *tlsfingerprint.Profile) (*http.Response, error) {
		<-req.Context().Done()
		return nil, req.Context().Err()
	}}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	require.Equal(t, kiroClassifierReply{Failure: "timeout", Retry: true}, svc.callKiroClassifier(ctx, account, endpoint, "check", "private"))
}
