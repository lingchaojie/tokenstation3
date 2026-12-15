package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	coderws "github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestOpenAIWSHTTPBridgeRejectsUnresolvedPreviousResponseID(t *testing.T) {
	gin.SetMode(gin.TestMode)

	for _, tc := range []struct {
		name         string
		priorPayload string
		terminal     string
		responseID   string
	}{
		{name: "fresh_connection"},
		{name: "mismatching_parent", priorPayload: `{"input":[{"role":"user","content":"first"}]}`, terminal: "response.completed", responseID: "resp_other"},
		{name: "empty_history", priorPayload: `{}`, terminal: "response.completed", responseID: "resp_parent"},
		{name: "missing_response_id", priorPayload: `{"input":[{"role":"user","content":"first"}]}`, terminal: "response.completed"},
		{name: "failed_parent", priorPayload: `{"input":[{"role":"user","content":"first"}]}`, terminal: "response.failed", responseID: "resp_parent"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := &httpUpstreamRecorder{}
			if tc.priorPayload != "" {
				body := fmt.Sprintf("data: {\"type\":%q,\"response\":{\"id\":%q,\"output\":[]}}\n\n", tc.terminal, tc.responseID)
				if tc.terminal == "response.failed" {
					body = `data: {"type":"response.failed","response":{"id":"resp_parent","output":[],"error":{"type":"invalid_request_error","code":"invalid_value","message":"invalid input"}}}` + "\n\n"
				}
				upstream.responses = append(upstream.responses, &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(body))})
			}
			upstream.responses = append(upstream.responses, &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: io.NopCloser(strings.NewReader("data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_should_not_post\",\"output\":[]}}\n\n"))})
			cfg := &config.Config{}
			cfg.Gateway.OpenAIWS.Enabled = true
			cfg.Gateway.OpenAIWS.APIKeyEnabled = true
			cfg.Gateway.OpenAIWS.ResponsesWebsocketsV2 = true
			cfg.Gateway.OpenAIWS.ModeRouterV2Enabled = true
			cfg.Gateway.OpenAIWS.ReadTimeoutSeconds = 3
			cfg.Gateway.OpenAIWS.WriteTimeoutSeconds = 3
			svc := &OpenAIGatewayService{cfg: cfg, httpUpstream: upstream, cache: &stubGatewayCache{}, openaiWSResolver: NewOpenAIWSProtocolResolver(cfg)}
			account := &Account{
				ID: 9005, Platform: PlatformOpenAI, Type: AccountTypeAPIKey,
				Credentials: map[string]any{"api_key": "sk-test"},
				Extra:       map[string]any{"openai_apikey_responses_websockets_v2_mode": OpenAIWSIngressModeHTTPBridge},
				Status:      StatusActive, Schedulable: true, Concurrency: 1,
			}
			errCh := make(chan error, 1)
			wsServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, err := coderws.Accept(w, r, nil)
				if err != nil {
					errCh <- err
					return
				}
				defer func() { _ = conn.CloseNow() }()
				readCtx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
				_, firstMessage, err := conn.Read(readCtx)
				cancel()
				if err != nil {
					errCh <- err
					return
				}
				c, _ := gin.CreateTestContext(httptest.NewRecorder())
				c.Request = r.Clone(r.Context())
				proxyErr := svc.ProxyResponsesWebSocketFromClient(r.Context(), c, conn, account, "sk-test", firstMessage, nil)
				var closeErr *OpenAIWSClientCloseError
				if errors.As(proxyErr, &closeErr) {
					_ = conn.Close(closeErr.StatusCode(), closeErr.Reason())
				}
				errCh <- proxyErr
			}))
			defer wsServer.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			client, _, err := coderws.Dial(ctx, "ws"+strings.TrimPrefix(wsServer.URL, "http"), nil)
			require.NoError(t, err)
			defer func() { _ = client.CloseNow() }()
			priorTurns := 0
			if tc.priorPayload != "" {
				priorTurns = 1
				priorFrame := `{"type":"response.create","model":"gpt-6.1-sol",` + strings.TrimPrefix(tc.priorPayload, "{")
				if tc.priorPayload == `{}` {
					priorFrame = `{"type":"response.create","model":"gpt-6.1-sol"}`
				}
				require.NoError(t, client.Write(ctx, coderws.MessageText, []byte(priorFrame)))
				_, event, err := client.Read(ctx)
				require.NoError(t, err)
				require.Equal(t, tc.terminal, gjson.GetBytes(event, "type").String())
			}
			require.NoError(t, client.Write(ctx, coderws.MessageText, []byte(`{"type":"response.create","model":"gpt-6.1-sol","previous_response_id":"resp_parent","input":[{"role":"user","content":"delta needing parent"}]}`)))
			_, event, readErr := client.Read(ctx)
			require.Equal(t, coderws.StatusPolicyViolation, coderws.CloseStatus(readErr), "unresolved parent must fail closed, received: %s", event)
			require.Contains(t, readErr.Error(), "previous_response_id")
			require.Contains(t, readErr.Error(), "full input")
			select {
			case proxyErr := <-errCh:
				var closeErr *OpenAIWSClientCloseError
				require.ErrorAs(t, proxyErr, &closeErr)
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for websocket bridge rejection")
			}
			require.Len(t, upstream.bodies, priorTurns, "never POST a delta whose parent cannot be reconstructed")
		})
	}

	t.Run("bound_apikey_cross_connection_turn1_allowed_but_store_false_rejected", func(t *testing.T) {
		upstream := &httpUpstreamRecorder{
			responses: []*http.Response{
				{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Body:       io.NopCloser(strings.NewReader("data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_next\",\"output\":[]}}\n\n")),
				},
			},
		}
		cfg := &config.Config{}
		cfg.Gateway.OpenAIWS.Enabled = true
		cfg.Gateway.OpenAIWS.APIKeyEnabled = true
		cfg.Gateway.OpenAIWS.ResponsesWebsocketsV2 = true
		cfg.Gateway.OpenAIWS.ModeRouterV2Enabled = true
		cfg.Gateway.OpenAIWS.ReadTimeoutSeconds = 3
		cfg.Gateway.OpenAIWS.WriteTimeoutSeconds = 3
		svc := &OpenAIGatewayService{cfg: cfg, httpUpstream: upstream, cache: &stubGatewayCache{}, openaiWSResolver: NewOpenAIWSProtocolResolver(cfg)}
		account := &Account{
			ID: 9006, Platform: PlatformOpenAI, Type: AccountTypeAPIKey,
			Credentials: map[string]any{"api_key": "sk-test"},
			Extra:       map[string]any{"openai_apikey_responses_websockets_v2_mode": OpenAIWSIngressModeHTTPBridge},
			Status:      StatusActive, Schedulable: true, Concurrency: 1,
		}
		require.NoError(t, svc.getOpenAIWSStateStore().BindResponseAccount(context.Background(), 0, "resp_bound", account.ID, time.Hour))

		runTurn1 := func(frame string) (int, coderws.StatusCode) {
			wsServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, err := coderws.Accept(w, r, nil)
				if err != nil {
					return
				}
				defer func() { _ = conn.CloseNow() }()
				readCtx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
				_, firstMessage, err := conn.Read(readCtx)
				cancel()
				if err != nil {
					return
				}
				c, _ := gin.CreateTestContext(httptest.NewRecorder())
				c.Request = r.Clone(r.Context())
				proxyErr := svc.ProxyResponsesWebSocketFromClient(r.Context(), c, conn, account, "sk-test", firstMessage, nil)
				var closeErr *OpenAIWSClientCloseError
				if errors.As(proxyErr, &closeErr) {
					_ = conn.Close(closeErr.StatusCode(), closeErr.Reason())
				}
			}))
			defer wsServer.Close()

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			client, _, err := coderws.Dial(ctx, "ws"+strings.TrimPrefix(wsServer.URL, "http"), nil)
			require.NoError(t, err)
			defer func() { _ = client.CloseNow() }()
			require.NoError(t, client.Write(ctx, coderws.MessageText, []byte(frame)))
			_, event, readErr := client.Read(ctx)
			if readErr != nil {
				return len(upstream.bodies), coderws.CloseStatus(readErr)
			}
			require.Equal(t, "response.completed", gjson.GetBytes(event, "type").String())
			_ = client.Close(coderws.StatusNormalClosure, "done")
			return len(upstream.bodies), coderws.StatusNormalClosure
		}

		posts, status := runTurn1(`{"type":"response.create","model":"gpt-6.1-sol","store":false,"previous_response_id":"resp_bound","input":[{"role":"user","content":"delta"}]}`)
		require.Equal(t, coderws.StatusPolicyViolation, status)
		require.Zero(t, posts)

		posts, status = runTurn1(`{"type":"response.create","model":"gpt-6.1-sol","previous_response_id":"resp_bound","input":[{"role":"user","content":"delta"}]}`)
		require.Equal(t, coderws.StatusNormalClosure, status)
		require.Equal(t, 1, posts)
	})
}

func TestOpenAIWSHTTPBridgeStoredParentAndLocalReplay(t *testing.T) {
	for _, tc := range []struct {
		name        string
		parents     []string
		expectRetry bool
	}{
		{"bound_first_turn_failure", []string{"resp_bound"}, false},
		{"bound_chain_failure", []string{"resp_bound", "resp_1", "resp_2"}, false},
		{"independent_turn_resets_bound_chain", []string{"resp_bound", "", "resp_2"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{}
			cfg.Gateway.OpenAIWS.Enabled = true
			cfg.Gateway.OpenAIWS.APIKeyEnabled = true
			cfg.Gateway.OpenAIWS.ResponsesWebsocketsV2 = true
			cfg.Gateway.OpenAIWS.ModeRouterV2Enabled = true
			upstream := &httpUpstreamRecorder{}
			for i := 1; i < len(tc.parents); i++ {
				sse := fmt.Sprintf("data: "+`{"type":"response.completed","response":{"id":"resp_%d","output":[{"type":"message","id":"msg_%d","role":"assistant","content":[{"type":"output_text","text":"answer_%d"}]}]}}`+"\n\n", i, i, i)
				upstream.responses = append(upstream.responses, &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(sse))})
			}
			upstream.responses = append(upstream.responses, &http.Response{StatusCode: http.StatusTooManyRequests, Header: http.Header{"Retry-After": {"60"}}, Body: io.NopCloser(strings.NewReader(`{"error":{"type":"usage_limit_reached","message":"The usage limit has been reached"}}`))})
			svc := &OpenAIGatewayService{cfg: cfg, httpUpstream: upstream, cache: &stubGatewayCache{}, openaiWSResolver: NewOpenAIWSProtocolResolver(cfg)}
			account := &Account{ID: 9007, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Credentials: map[string]any{"api_key": "sk-test"}, Extra: map[string]any{"openai_apikey_responses_websockets_v2_mode": OpenAIWSIngressModeHTTPBridge}, Status: StatusActive, Schedulable: true, Concurrency: 1}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			require.NoError(t, svc.getOpenAIWSStateStore().BindResponseAccount(ctx, 0, "resp_bound", account.ID, time.Hour))
			var requested []string
			hooks := &OpenAIWSIngressHooks{MaxReasoningEffort: "low", AfterTurn: func(_ int, result *OpenAIForwardResult, _ error) {
				if result != nil && result.RequestedReasoningEffort != nil {
					requested = append(requested, *result.RequestedReasoningEffort)
				}
			}}
			done := make(chan error, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, err := coderws.Accept(w, r, nil)
				if err != nil {
					done <- err
					return
				}
				defer func() { _ = conn.CloseNow() }()
				_, first, err := conn.Read(ctx)
				if err != nil {
					done <- err
					return
				}
				c, _ := gin.CreateTestContext(httptest.NewRecorder())
				c.Request = r
				done <- svc.ProxyResponsesWebSocketFromClient(ctx, c, conn, account, "sk-test", first, hooks)
			}))
			defer server.Close()
			client, _, err := coderws.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), nil)
			require.NoError(t, err)
			defer func() { _ = client.CloseNow() }()
			for i, parent := range tc.parents {
				field := ""
				if parent != "" {
					field = fmt.Sprintf(`"previous_response_id":%q,`, parent)
				}
				frame := fmt.Sprintf(`{"type":"response.create","model":"gpt-5.1",%s"reasoning":{"effort":"high"},"input":[{"role":"user","content":"question_%d"}]}`, field, i+1)
				require.NoError(t, client.Write(ctx, coderws.MessageText, []byte(frame)))
				if i+1 < len(tc.parents) {
					_, event, err := client.Read(ctx)
					require.NoError(t, err)
					require.Equal(t, "response.completed", gjson.GetBytes(event, "type").String())
				}
			}
			var proxyErr error
			select {
			case proxyErr = <-done:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			var failover *UpstreamFailoverError
			require.ErrorAs(t, proxyErr, &failover)
			require.Len(t, upstream.bodies, len(tc.parents))
			for i, body := range upstream.bodies {
				require.Equal(t, "low", gjson.GetBytes(body, "reasoning.effort").String())
				if tc.expectRetry && i == 2 {
					require.False(t, gjson.GetBytes(body, "previous_response_id").Exists())
					require.Equal(t, "answer_2", gjson.GetBytes(body, "input.1.content.0.text").String())
					require.NotContains(t, string(body), "question_1")
				} else {
					require.Equal(t, tc.parents[i], gjson.GetBytes(body, "previous_response_id").String())
					require.Len(t, gjson.GetBytes(body, "input").Array(), 1)
				}
			}
			require.Len(t, requested, len(tc.parents)-1)
			for _, effort := range requested {
				require.Equal(t, "high", effort)
			}
			retry, current := OpenAIWSCurrentTurnRetryPayload(proxyErr)
			require.True(t, current)
			if tc.expectRetry {
				require.Contains(t, string(retry), "answer_2")
				require.NotContains(t, string(retry), "question_1")
			} else {
				require.Empty(t, retry, "an upstream-only parent cannot be reconstructed on another account")
			}
		})
	}
}
