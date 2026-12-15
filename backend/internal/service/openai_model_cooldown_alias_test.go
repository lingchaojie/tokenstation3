//go:build unit

package service

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func openAIModelCooldownAliasAccount(accountType string) *Account {
	return &Account{
		ID: 101, Platform: PlatformOpenAI, Type: accountType, Status: StatusActive, Schedulable: true,
		Credentials: map[string]any{
			"temp_unschedulable_enabled": true,
			"temp_unschedulable_rules": []any{map[string]any{
				"error_code": http.StatusTooManyRequests, "keywords": []any{"rate limit"},
				"duration_minutes": 5, "scope": TempUnschedScopeModel,
			}},
		},
	}
}

func TestOpenAIModelCooldownAliasesNextSelection(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const (
		upstreamModel = "gpt-6.2-astra"
		otherModel    = "gpt-6.2-sol"
		errorFields   = `"code":"rate_limit_exceeded","message":"Rate limit reached"`
		streamError   = `data: {"type":"response.failed","response":{"error":{` + errorFields + `}}}` + "\n\n"
	)
	for _, routing := range []struct {
		name, accountType, requestedModel, mappedModel string
		passthrough                                    bool
	}{
		{"oauth_canonical", AccountTypeOAuth, upstreamModel, upstreamModel, false},
		{"oauth_normalized_mapping", AccountTypeOAuth, "astra-alias", "openai/" + upstreamModel, false},
		{"apikey_passthrough", AccountTypeAPIKey, upstreamModel, otherModel, true},
	} {
		for _, upstream := range []struct {
			name, contentType, body string
			status                  int
			clientStreams           bool
		}{
			{"http_429", "application/json", `{"error":{` + errorFields + `}}`, http.StatusTooManyRequests, true},
			{"stream_rate_limit", "text/event-stream", streamError, http.StatusOK, true},
			{"buffered_rate_limit", "text/event-stream", streamError, http.StatusOK, false},
		} {
			t.Run(routing.name+"/"+upstream.name, func(t *testing.T) {
				account := openAIModelCooldownAliasAccount(routing.accountType)
				account.Concurrency = 1
				account.Credentials["model_mapping"] = map[string]any{
					routing.requestedModel: routing.mappedModel,
					otherModel:             otherModel,
				}
				account.Credentials["access_token"] = "fixture"
				account.Credentials["api_key"] = "fixture"
				account.Extra = map[string]any{
					"openai_passthrough":         routing.passthrough,
					"openai_responses_supported": true,
				}
				backup := *account
				backup.ID++
				backup.Priority++
				repo := &modelNotFoundAccountRepoStub{}
				upstreamRecorder := &httpUpstreamRecorder{resp: &http.Response{
					StatusCode: upstream.status,
					Header:     http.Header{"Content-Type": {upstream.contentType}},
					Body:       io.NopCloser(strings.NewReader(upstream.body)),
				}}
				svc := &OpenAIGatewayService{
					cfg:              &config.Config{},
					httpUpstream:     upstreamRecorder,
					rateLimitService: &RateLimitService{accountRepo: repo},
				}
				ctx := context.Background()
				c, _ := gin.CreateTestContext(httptest.NewRecorder())
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
				SetOpenAIClientTransport(c, OpenAIClientTransportHTTP)
				body, err := json.Marshal(map[string]any{
					"model":        routing.requestedModel,
					"instructions": "Answer briefly.",
					"input":        "Hello",
					"stream":       upstream.clientStreams,
				})
				require.NoError(t, err)
				_, err = svc.Forward(ctx, c, account, body)
				var failover *UpstreamFailoverError
				require.ErrorAs(t, err, &failover)
				require.False(t, failover.RetryableOnSameAccount)
				require.Equal(t, upstreamModel, gjson.GetBytes(upstreamRecorder.lastBody, "model").String())
				require.Len(t, repo.modelRateLimitCalls, 1)
				cooldown := repo.modelRateLimitCalls[0]
				require.Equal(t, upstreamModel, cooldown.scope)
				require.Zero(t, repo.tempCalls)

				// Reload the persisted model cooldown into the next request's account snapshot.
				setAccountModelRateLimitSnapshot(account, cooldown.scope, cooldown.resetAt, cooldown.reason, time.Now())
				svc.accountRepo = stubOpenAIAccountRepo{accounts: []Account{*account, backup}}
				selection, err := svc.SelectAccountWithLoadAwareness(ctx, nil, "", routing.requestedModel, nil)
				require.NoError(t, err)
				require.NotNil(t, selection)
				require.NotNil(t, selection.Account)
				require.Equal(t, backup.ID, selection.Account.ID, "the next request should skip the cooled account and model")
				if selection.ReleaseFunc != nil {
					selection.ReleaseFunc()
				}
				require.True(t, account.IsSchedulableForModel(otherModel))
			})
		}
	}
}
