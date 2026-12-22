package service

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/Wei-Shaw/sub2api/internal/pkg/claude"
	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/Wei-Shaw/sub2api/internal/util/responseheaders"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/tidwall/gjson"
	"go.uber.org/zap"
)

// Preserve the selected speed through both Messages converters. Let the shared
// policy handle unsupported tiers before recording the actual outbound tier.
func astra63MessagesTier(c *gin.Context, body []byte) string {
	tier := normalizedOpenAIServiceTierValue(gjson.GetBytes(body, "service_tier").String())
	if tier == OpenAIFastTierUltrafast || tier == OpenAIFastTierPriority {
		return tier
	}
	if containsBetaToken(c.GetHeader("anthropic-beta"), claude.BetaFastMode) {
		return OpenAIFastTierPriority
	}
	return ""
}

// ForwardAsAnthropic accepts an Anthropic Messages request body, converts it
// to OpenAI Responses API format, forwards to the OpenAI upstream, and converts
// the response back to Anthropic Messages format. This enables Claude Code
// clients to access OpenAI models through the standard /v1/messages endpoint.
func (s *OpenAIGatewayService) ForwardAsAnthropic(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	body []byte,
	promptCacheKey string,
	defaultMappedModel string,
) (result *OpenAIForwardResult, err error) {
	beginCaptureAttempt(c)
	defer func() {
		result, err = finalizeOpenAIForwardResultWithUsage(c, result, err, body)
	}()
	// 工具 Schema 清洗必须先于所有分流：下游每条路径（原生 Anthropic 直通、
	// Chat Completions 转换、Responses 转换）都会把 tools 原样带给上游，而
	// xAI / Moonshot 等严格校验方会因 input_schema 里的 required:null 或
	// type:null 直接 400。
	if sanitized, changed, err := sanitizeOpenAIResponsesToolSchemasForPlatform(body, account.Platform); err != nil {
		return nil, err
	} else if changed {
		body = sanitized
	}
	rememberOpenCodeInboundBody(c, body)
	beginUpstreamResponseModelObservation(c)
	ClearActualOpenAIUpstreamEndpoint(c)
	// Web Search 模拟：Chat Completions 转换会丢掉 web_search 工具，纯 web_search
	// 请求在此直接调用搜索 API 构造 Anthropic 响应，不访问上游。
	emulateSearch, planned := ctx.Value(messagesSearchPlanKey{}).(bool)
	if !planned {
		groupID := getOpenAIGroupIDFromContext(c)
		emulateSearch = shouldEmulateWebSearchFor(ctx, s.settingService, s.channelService, account, &groupID, body)
	}
	if emulateSearch {
		// This request has no model-provider exchange to archive.
		AbortCaptureAttempt(c)
		stream := gjson.GetBytes(body, "stream").Bool()
		res, err := writeEmulatedWebSearch(ctx, c, account, body, gjson.GetBytes(body, "model").String(), stream, nil)
		if err != nil {
			return nil, err
		}
		return &OpenAIForwardResult{
			RequestID:        "web_search:" + uuid.NewString(),
			Model:            res.Model,
			UpstreamEndpoint: featureKeyWebSearchEmulation,
			Stream:           stream,
			Duration:         res.Duration,
			WebSearchCalls:   1,
		}, nil
	}
	if shouldForwardOpenAIResponsesViaRawChatCompletions(account) {
		SetActualOpenAIUpstreamEndpoint(c, "/v1/chat/completions")
	}
	setCodexToolNameReverse(c, nil)
	if _, err := s.prepareCodexAccountIdentitySource(ctx, c, account); err != nil {
		return nil, err
	}

	// 上游协议统一由 resolveUpstreamProtocol 判定（按模型分流时带上游模型目录）。Anthropic 分流必须先于
	// ShouldUseResponsesAPI：Anthropic 协议账号经 probe 落标
	// openai_responses_supported=false，否则会命中 CC 直转。
	routingModel := upstreamRoutingModel(account, body, defaultMappedModel)
	if account.IsOpenCodeGo() && IsOpenCodeUnsupportedModel(routingModel) {
		return nil, writeOpenCodeUnsupportedModelError(c, true, routingModel)
	}
	switch s.resolveUpstreamProtocolFor(ctx, account, APIProtocolAnthropic, routingModel) {
	case APIProtocolAnthropic:
		// 上游为供应商原生 Anthropic 端点：/v1/messages 零转换直通（仅模型名映射 +
		// 少量 body 清洗），完整保留 thinking / tool_use / cache 语义。
		return s.forwardAnthropicViaNativeAnthropicEndpoint(ctx, c, account, body, defaultMappedModel)
	case APIProtocolChatCompletions:
		// 固定 chat_completions 的多协议账号、规则命中 CC 的按模型分流账号，以及
		// 不支持 Responses 的其他 APIKey 账号，均将 Messages 转为 CC。
		return s.forwardAnthropicViaRawChatCompletions(ctx, c, account, body, defaultMappedModel)
	}
	SetActualOpenAIUpstreamEndpoint(c, openAIResponsesUpstreamEndpoint)

	startTime := time.Now()

	// 1. Parse Anthropic request
	var anthropicReq apicompat.AnthropicRequest
	if err := json.Unmarshal(body, &anthropicReq); err != nil {
		return nil, fmt.Errorf("parse anthropic request: %w", err)
	}
	anthropicDigestReq := cloneAnthropicRequestForDigest(&anthropicReq)
	originalModel := anthropicReq.Model
	applyOpenAICompatModelNormalization(&anthropicReq)
	normalizedModel := anthropicReq.Model
	clientStream := anthropicReq.Stream // client's original stream preference

	// 2. Model mapping
	billingModel := resolveOpenAIAnthropicCompatBillingModel(account, originalModel, normalizedModel, defaultMappedModel)
	upstreamModel := normalizeOpenAIModelForUpstream(account, billingModel)
	if err := validateGPT61RawEffort(body, upstreamModel); err != nil {
		writeAnthropicError(c, http.StatusBadRequest, "invalid_request_error", err.Error())
		return nil, err
	}
	if effort, err := astraAndSolRequestReasoningEffort(body, upstreamModel, billingModel, originalModel); err != nil {
		writeAnthropicError(c, http.StatusBadRequest, "invalid_request_error", err.Error())
		return nil, err
	} else if effort != "" {
		if openai.GPT63ModelID(upstreamModel) != "" {
			ctx = withResolvedAstraMessagesPolicy(ctx)
		}
		if anthropicReq.OutputConfig == nil {
			anthropicReq.OutputConfig = &apicompat.AnthropicOutputConfig{}
		}
		anthropicReq.OutputConfig.Effort = effort
	}
	promptCacheKey = strings.TrimSpace(promptCacheKey)
	apiKeyID := getAPIKeyIDFromContext(c)
	anthropicDigestChain := ""
	anthropicMatchedDigestChain := ""
	compatPromptCacheInjected := false
	// Grok is outside the gpt-5/codex compat injector, but Claude Code still
	// carries a stable session id. Prefer that as the Grok prompt-cache seed so
	// multi-turn /v1/messages traffic can hit xAI's server-side cache.
	if promptCacheKey == "" && account.Platform == PlatformGrok {
		if sessionSeed := extractClaudeCodeSessionID(c, body); sessionSeed != "" {
			promptCacheKey = sessionSeed
			compatPromptCacheInjected = true
		} else if sessionSeed := promptCacheKeyFromAnthropicMetadataSession(&anthropicReq); sessionSeed != "" {
			promptCacheKey = sessionSeed
			compatPromptCacheInjected = true
		}
	}
	if promptCacheKey == "" && shouldAutoInjectPromptCacheKeyForCompat(upstreamModel) {
		promptCacheKey = promptCacheKeyFromAnthropicMetadataSession(&anthropicReq)
		if promptCacheKey == "" {
			promptCacheKey = deriveAnthropicCacheControlPromptCacheKey(&anthropicReq)
		}
		if promptCacheKey == "" {
			anthropicDigestChain = buildOpenAICompatAnthropicDigestChain(anthropicDigestReq)
			if reusedKey, matchedChain := s.findOpenAICompatAnthropicDigestPromptCacheKey(account, apiKeyID, anthropicDigestChain); reusedKey != "" {
				promptCacheKey = reusedKey
				anthropicMatchedDigestChain = matchedChain
			} else {
				promptCacheKey = promptCacheKeyFromAnthropicDigest(anthropicDigestChain)
			}
		}
		compatPromptCacheInjected = promptCacheKey != ""
	}
	compatReplayTrimmed := false
	compatReplayGuardEnabled := shouldAutoInjectPromptCacheKeyForCompat(upstreamModel)
	compatContinuationEnabled := openAICompatContinuationEnabled(account, upstreamModel)
	previousResponseID := ""
	if compatContinuationEnabled {
		previousResponseID = s.getOpenAICompatSessionResponseID(ctx, c, account, promptCacheKey)
	}
	compatContinuationDisabled := compatContinuationEnabled &&
		s.isOpenAICompatSessionContinuationDisabled(ctx, c, account, promptCacheKey)
	compatTurnState := ""
	// ChatGPT/Codex credentials rely on session_id + x-codex-turn-state; trimming to a
	// sliding 12-message window makes the cached prefix stall at system/tools.
	// Keep full replay there so upstream prompt caching can grow turn by turn.
	if compatReplayGuardEnabled && !account.UsesOpenAICodexProtocol() && previousResponseID == "" && !compatContinuationDisabled {
		compatReplayTrimmed = applyAnthropicCompatFullReplayGuard(&anthropicReq)
	}

	// 3. Convert Anthropic → Responses after compatibility-only replay guard.
	anthropicReq.Model = upstreamModel
	responsesReq, err := apicompat.AnthropicToResponsesWithOptions(&anthropicReq, apicompat.AnthropicToResponsesOptions{
		MinOutputTokens:                configuredMinOutputTokens(s.cfg),
		DeferReasoningEffortValidation: true,
	})
	if err != nil {
		return nil, fmt.Errorf("convert anthropic to responses: %w", err)
	}

	// Upstream always uses streaming (upstream may not support sync mode).
	// The client's original preference determines the response format.
	responsesReq.Stream = true
	isStream := true

	// 3b. Handle BetaFastMode → service_tier: "priority"
	if openai.GPT63ModelID(upstreamModel) != "" {
		responsesReq.ServiceTier = astra63MessagesTier(c, body)
	} else if containsBetaToken(c.GetHeader("anthropic-beta"), claude.BetaFastMode) {
		responsesReq.ServiceTier = "priority"
	}

	responsesReq.Model = upstreamModel
	if responsesReq.Reasoning != nil {
		responsesReq.Reasoning.Effort = openAICompatAnthropicReasoningEffort(&anthropicReq, upstreamModel, responsesReq.Reasoning.Effort)
	}
	if previousResponseID != "" {
		responsesReq.PreviousResponseID = previousResponseID
		trimAnthropicCompatResponsesInputToLatestTurn(responsesReq)
	}
	if compatReplayGuardEnabled && !account.UsesOpenAICodexProtocol() {
		appendOpenAICompatClaudeCodeTodoGuard(responsesReq)
	}

	logFields := []zap.Field{
		zap.Int64("account_id", account.ID),
		zap.String("original_model", originalModel),
		zap.String("normalized_model", normalizedModel),
		zap.String("billing_model", billingModel),
		zap.String("upstream_model", upstreamModel),
		zap.Bool("stream", isStream),
	}
	if compatPromptCacheInjected {
		logFields = append(logFields,
			zap.Bool("compat_prompt_cache_key_injected", true),
			zap.String("compat_prompt_cache_key_sha256", hashSensitiveValueForLog(promptCacheKey)),
		)
	}
	if compatReplayTrimmed {
		logFields = append(logFields,
			zap.Bool("compat_full_replay_trimmed", true),
			zap.Int("compat_messages_after_trim", len(anthropicReq.Messages)),
		)
	}
	if previousResponseID != "" {
		logFields = append(logFields,
			zap.Bool("compat_previous_response_id_attached", true),
			zap.String("compat_previous_response_id", truncateOpenAIWSLogValue(previousResponseID, openAIWSIDValueMaxLen)),
		)
	}
	if compatTurnState != "" {
		logFields = append(logFields, zap.Bool("compat_turn_state_attached", true))
	}
	logger.L().Debug("openai messages: model mapping applied", logFields...)

	// 4. Marshal Responses request body, then apply the ChatGPT/Codex transform.
	responsesBody, err := json.Marshal(responsesReq)
	if err != nil {
		return nil, fmt.Errorf("marshal responses request: %w", err)
	}

	if account.UsesOpenAICodexProtocol() && account.Platform != PlatformGrok {
		var reqBody map[string]any
		if err := json.Unmarshal(responsesBody, &reqBody); err != nil {
			return nil, fmt.Errorf("unmarshal for codex transform: %w", err)
		}
		codexResult := applyCodexOAuthTransformWithOptions(reqBody, codexOAuthTransformOptions{
			SkipDefaultInstructions: true,
			PreserveToolCallIDs:     true,
		})
		if codexResult.Error != nil {
			writeAnthropicError(c, http.StatusBadRequest, "invalid_request_error", codexResult.Error.Error())
			return nil, codexResult.Error
		}
		setCodexToolNameReverse(c, codexResult.ToolNameReverse)
		forcedTemplateText := ""
		if s.cfg != nil {
			forcedTemplateText = s.cfg.Gateway.ForcedCodexInstructionsTemplate
		}
		templateUpstreamModel := upstreamModel
		if codexResult.NormalizedModel != "" {
			templateUpstreamModel = codexResult.NormalizedModel
		}
		existingInstructions, _ := reqBody["instructions"].(string)
		if strings.TrimSpace(existingInstructions) == "" {
			existingInstructions = extractPromptLikeInstructionsFromInput(reqBody)
		}
		if _, err := applyForcedCodexInstructionsTemplate(reqBody, forcedTemplateText, forcedCodexInstructionsTemplateData{
			ExistingInstructions: strings.TrimSpace(existingInstructions),
			OriginalModel:        originalModel,
			NormalizedModel:      normalizedModel,
			BillingModel:         billingModel,
			UpstreamModel:        templateUpstreamModel,
		}); err != nil {
			return nil, err
		}
		ensureCodexOAuthInstructionsField(reqBody)
		if shouldAutoInjectPromptCacheKeyForCompat(upstreamModel) {
			appendOpenAICompatClaudeCodeTodoGuardToRequestBody(reqBody)
		}
		if codexResult.NormalizedModel != "" {
			upstreamModel = codexResult.NormalizedModel
		}
		if codexResult.PromptCacheKey != "" {
			promptCacheKey = codexResult.PromptCacheKey
		}
		applyCodexAccountIdentityClientMetadataMap(reqBody, codexAccountIdentitySource(c, account), apiKeyID, codexClientSessionID(c))
		delete(reqBody, "prompt_cache_key")
		if shouldAutoInjectPromptCacheKeyForCompat(upstreamModel) {
			compatTurnState = s.getOpenAICompatSessionTurnState(ctx, c, account, promptCacheKey)
		}
		// OAuth codex transform forces stream=true upstream, so always use
		// the streaming response handler regardless of what the client asked.
		isStream = true
		responsesBody, err = json.Marshal(reqBody)
		if err != nil {
			return nil, fmt.Errorf("remarshal after codex transform: %w", err)
		}
	}

	// For API key accounts (including OpenAI-compatible upstream gateways),
	// ensure promptCacheKey is also propagated via the request body so that
	// upstreams using the Responses API can derive a stable session identifier
	// from prompt_cache_key. This makes our Anthropic /v1/messages compatibility
	// path behave more like a native Responses client.
	if account.Type == AccountTypeAPIKey {
		if trimmedKey := strings.TrimSpace(promptCacheKey); trimmedKey != "" {
			var reqBody map[string]any
			if err := json.Unmarshal(responsesBody, &reqBody); err != nil {
				return nil, fmt.Errorf("unmarshal for prompt cache key injection: %w", err)
			}
			if existing, ok := reqBody["prompt_cache_key"].(string); !ok || strings.TrimSpace(existing) == "" {
				reqBody["prompt_cache_key"] = trimmedKey
				updated, err := json.Marshal(reqBody)
				if err != nil {
					return nil, fmt.Errorf("remarshal after prompt cache key injection: %w", err)
				}
				responsesBody = updated
			}
		}
	}
	if account.Platform == PlatformOpenAI {
		policyBody, changed, policyErr := ApplyOpenAIReasoningEffortPolicyFromContext(ctx, responsesBody)
		if policyErr != nil {
			if IsReasoningEffortPolicyDenied(policyErr) {
				MarkOpsClientBusinessLimited(c, OpsClientBusinessLimitedReasonLocalPolicyDenied)
				writeAnthropicError(c, http.StatusForbidden, "forbidden_error", policyErr.Error())
			}
			return nil, policyErr
		}
		if changed {
			responsesBody = policyBody
			if responsesReq.Reasoning != nil {
				responsesReq.Reasoning.Effort = gjson.GetBytes(responsesBody, "reasoning.effort").String()
			}
		}
	}

	if err := validateGPT61CompatRequest(responsesBody, upstreamModel); err != nil {
		writeAnthropicError(c, http.StatusBadRequest, "invalid_request_error", err.Error())
		return nil, err
	}

	// 4c. Apply OpenAI fast policy (may filter service_tier or block the request).
	// Mirrors the Claude anthropic-beta "fast-mode-2026-02-01" filter, but keyed
	// on the body-level service_tier field (priority/flex).
	updatedBody, policyErr := s.applyOpenAIFastPolicyToBody(ctx, account, upstreamModel, responsesBody)
	if policyErr != nil {
		var blocked *OpenAIFastBlockedError
		if errors.As(policyErr, &blocked) {
			MarkOpsClientBusinessLimited(c, OpsClientBusinessLimitedReasonLocalPolicyDenied)
			writeAnthropicError(c, http.StatusForbidden, "forbidden_error", blocked.Message)
		}
		return nil, policyErr
	}
	responsesBody = updatedBody
	responsesReq.ServiceTier = normalizedOpenAIServiceTierValue(gjson.GetBytes(responsesBody, "service_tier").String())
	grokCacheIdentity := ""
	if account.Platform == PlatformGrok {
		grokIntentBody := responsesBody
		grokCacheIdentity = resolveGrokCacheIdentity(c, grokIntentBody, promptCacheKey, upstreamModel)
		patchedBody, patchErr := patchGrokResponsesBody(grokIntentBody, upstreamModel)
		if patchErr != nil {
			return nil, patchErr
		}
		responsesBody, patchErr = applyGrokResponsesCacheIdentity(patchedBody, grokIntentBody, grokCacheIdentity, account.IsGrokOAuth())
		if patchErr != nil {
			return nil, fmt.Errorf("apply grok prompt cache identity: %w", patchErr)
		}
		responsesBody, patchErr = applyGrokFreeMessagesFunctionToolCacheRoute(responsesBody, grokIntentBody, account, grokCacheIdentity)
		if patchErr != nil {
			return nil, fmt.Errorf("apply grok Free function-tool cache route: %w", patchErr)
		}
	}

	// 5. Get access token
	token, _, err := s.getRequestCredential(ctx, c, account)
	if err != nil {
		return nil, fmt.Errorf("get access token: %w", err)
	}

	// 6. Build upstream request
	if account.UsesOpenAICodexProtocol() && account.Platform != PlatformGrok {
		// Messages 兼容桥即使 body 未带 todo-guard/prompt_cache_key 标记（如映射到非
		// gpt-5/codex 模型），也必须让 buildUpstreamRequest 走 bridge 分支，以保留
		// 既有 body/session/conversation 行为。身份头在 post-build 阶段统一恢复。
		setOpenAICompatMessagesBridgeContext(c, true)
	}
	buildMessagesUpstreamReq := func(payload []byte) (*http.Request, error) {
		upstreamCtx, releaseUpstreamCtx := detachUpstreamContext(ctx)
		var req *http.Request
		var buildErr error
		if account.Platform == PlatformGrok {
			req, buildErr = buildGrokResponsesRequest(upstreamCtx, c, account, payload, token, grokCacheIdentity, s.cfg, s.settingService)
		} else {
			req, buildErr = s.buildUpstreamRequest(upstreamCtx, c, account, payload, token, isStream, promptCacheKey, false)
		}
		releaseUpstreamCtx()
		if buildErr != nil {
			return nil, fmt.Errorf("build upstream request: %w", buildErr)
		}

		// Override session_id with a deterministic UUID derived from the isolated
		// session key, ensuring different API keys produce different upstream sessions.
		if account.Platform != PlatformGrok && promptCacheKey != "" {
			isolatedSessionID := generateSessionUUID(isolateOpenAIUpstreamSessionID(apiKeyID, codexAccountIdentitySource(c, account), promptCacheKey))
			req.Header.Set("session_id", isolatedSessionID)
			if req.Header.Get("conversation_id") != "" {
				req.Header.Set("conversation_id", isolatedSessionID)
			}
		}
		if account.UsesOpenAICodexProtocol() && account.Platform != PlatformGrok {
			// buildUpstreamRequest 保留 Messages bridge 的 body/session 兼容行为，并会先
			// 清除身份头。真正发送前恢复完整 Codex 身份，避免 ChatGPT Codex 上游因缺失
			// originator/OpenAI-Beta 返回 404（issue #3901）。
			ensureCodexIdentityHeaders(req.Header)
			enforceCodexIdentityHeaders(req.Header)
			logger.L().Debug("openai messages: upstream identity restored",
				zap.Int64("account_id", account.ID),
				zap.String("upstream_model", upstreamModel),
				zap.Bool("compat_identity_restored", true),
			)
		}
		if account.UsesOpenAICodexProtocol() && promptCacheKey != "" && strings.TrimSpace(c.GetHeader("conversation_id")) == "" {
			req.Header.Del("conversation_id")
		}
		if compatTurnState != "" && req.Header.Get("x-codex-turn-state") == "" {
			req.Header.Set("x-codex-turn-state", compatTurnState)
		}
		return req, nil
	}

	// 7. Send request
	proxyURL := ""
	if account.ProxyID != nil && account.Proxy != nil {
		proxyURL = account.Proxy.URL()
	}
	// Grok may reject encrypted reasoning replayed under a different OAuth
	// account/cache identity. Match forwardGrokResponses: one strip+retry before
	// treating the 400 as a hard failure / failover trigger.
	// Non-Grok Responses upstreams may also explicitly reject optional fields
	// (such as max_output_tokens on legacy upstreams); strip and retry boundedly.
	rejectedFieldRetryState := openAIResponsesRejectedFieldRetryStateForRequest(c, responsesBody)
	var resp *http.Response
	for attempt := 0; ; attempt++ {
		upstreamReq, buildErr := buildMessagesUpstreamReq(responsesBody)
		if buildErr != nil {
			return nil, buildErr
		}
		s.prepareOpenAIHTTPCaptureAttempt(c, account, upstreamReq, responsesBody)
		resp, err = s.doOpenAIUpstream(upstreamReq, proxyURL, account)
		if err != nil {
			if resp != nil && resp.Body != nil {
				_ = resp.Body.Close()
			}
			return nil, s.handleOpenAIUpstreamTransportError(ctx, c, account, err, false)
		}
		s.wrapOpenAIHTTPCaptureResponse(c, account, resp)
		if (account.Platform == PlatformGrok && attempt > 0) || resp.StatusCode != http.StatusBadRequest {
			break
		}
		respBody, responseComplete := s.readUpstreamErrorBodyWithCompleteness(resp)
		finishOpenAIHTTPCapture(resp)
		if resp.Body != nil {
			closeCaptureResponseUnderlying(resp)
		}
		if account.Platform != PlatformGrok {
			retryBody, reason, changed, retryErr := normalizeOpenAIResponsesRejectedFieldRetryBody(resp.StatusCode, responsesBody, respBody)
			if retryErr != nil {
				return nil, fmt.Errorf("normalize messages rejected Responses field retry body: %w", retryErr)
			}
			if !changed || !canRetryOpenAIRejectedField(ctx, c, responseComplete) || !rejectedFieldRetryState.Allow(retryBody) {
				resp.Body = replayOpenAIUpstreamErrorBody(respBody, responseComplete)
				break
			}
			responsesBody = retryBody
			logger.LegacyPrintf("service.openai_gateway", "[OpenAI] Retrying messages Responses request after %s (account: %s)", reason, account.Name)
			continue
		}
		// Prefer explicit decrypt errors; also strip once on any 400 when the
		// outbound body still carries reasoning.encrypted_content (account
		// switch often returns opaque "Upstream error: 400").
		shouldStrip := isGrokInvalidEncryptedContentResponse(resp.StatusCode, respBody) ||
			requestHasGrokEncryptedReasoning(responsesBody)
		if !shouldStrip {
			resp.Body = replayOpenAIUpstreamErrorBody(respBody, responseComplete)
			break
		}
		retryBody, changed, trimErr := trimGrokInvalidEncryptedContentRetryBody(responsesBody)
		if trimErr != nil {
			return nil, fmt.Errorf("prepare Grok invalid encrypted_content retry: %w", trimErr)
		}
		if !changed {
			resp.Body = replayOpenAIUpstreamErrorBody(respBody, responseComplete)
			break
		}
		responsesBody = retryBody
	}
	defer func() { _ = resp.Body.Close() }()

	// 8. Handle error response with failover
	if resp.StatusCode >= 400 {
		respBody, upstreamMsg := s.readOpenAIUpstreamError(resp)
		finishOpenAIHTTPCapture(resp)
		if !agentIdentityTaskRecoveryWasTried(ctx) && s.isAgentIdentityAccount(ctx, account) && isAgentIdentityTaskInvalidHTTPResponse(resp.StatusCode, respBody) {
			expectedTaskID := account.GetCredential("task_id")
			if err := s.recoverAgentIdentityTask(ctx, account, expectedTaskID); err != nil {
				return nil, fmt.Errorf("agent identity task recovery failed: %w", err)
			}
			return s.ForwardAsAnthropic(markAgentIdentityTaskRecoveryTried(ctx), c, account, body, promptCacheKey, defaultMappedModel)
		}
		if previousResponseID != "" && (isOpenAICompatPreviousResponseNotFound(resp.StatusCode, upstreamMsg, respBody) || isOpenAICompatPreviousResponseUnsupported(resp.StatusCode, upstreamMsg, respBody)) {
			if isOpenAICompatPreviousResponseUnsupported(resp.StatusCode, upstreamMsg, respBody) {
				s.disableOpenAICompatSessionContinuation(ctx, c, account, promptCacheKey)
			} else {
				s.deleteOpenAICompatSessionResponseID(ctx, c, account, promptCacheKey)
			}
			logger.L().Info("openai messages: previous_response_id unavailable, retrying without continuation",
				zap.Int64("account_id", account.ID),
				zap.String("previous_response_id", truncateOpenAIWSLogValue(previousResponseID, openAIWSIDValueMaxLen)),
				zap.String("upstream_model", upstreamModel),
			)
			return s.ForwardAsAnthropic(ctx, c, account, body, promptCacheKey, defaultMappedModel)
		}
		// Grok account-switched history often fails decrypt; strip encrypted
		// reasoning once at the client-body level so failover accounts can accept
		// the multi-turn tool continuation instead of cascading 400s.
		if account.Platform == PlatformGrok &&
			isGrokInvalidEncryptedContentResponse(resp.StatusCode, respBody) &&
			!grokEncryptedContentStripRetried(ctx) {
			if strippedBody, ok := stripAnthropicThinkingSignatures(body); ok {
				logger.L().Info("openai messages: stripping thinking signatures for Grok failover retry",
					zap.Int64("account_id", account.ID),
				)
				return s.ForwardAsAnthropic(markGrokEncryptedContentStripRetried(ctx), c, account, strippedBody, promptCacheKey, defaultMappedModel)
			}
		}
		if foErr := s.failoverOpenAIUpstreamHTTPError(ctx, c, account, resp, respBody, upstreamMsg, upstreamModel); foErr != nil {
			return nil, foErr
		}
		// Non-failover error: return Anthropic-formatted error to client
		if _, writeErr := s.handleAnthropicErrorResponse(resp, c, account, billingModel); writeErr != nil {
			return nil, writeErr
		}
		MarkResponseCommitted(c)
		return nil, newTerminalProviderHTTPError(account, resp, respBody)
	}
	if account.Platform == PlatformGrok && account.Type == AccountTypeOAuth && !account.IsShadow() {
		s.updateGrokUsageFromResponse(ctx, account, resp.Header, resp.StatusCode)
	}

	if account.UsesOpenAICodexProtocol() && promptCacheKey != "" {
		if turnState := strings.TrimSpace(resp.Header.Get("x-codex-turn-state")); turnState != "" {
			s.bindOpenAICompatSessionTurnState(ctx, c, account, promptCacheKey, turnState)
		}
	}
	// 9. Handle normal response
	// Upstream is always streaming; choose response format based on client preference.
	var handleErr error
	outboundTier := extractOpenAIServiceTierFromBody(responsesBody)
	if clientStream {
		result, handleErr = s.handleAnthropicStreamingResponse(resp, c, account, originalModel, billingModel, upstreamModel, startTime, outboundTier)
	} else {
		// Client wants JSON: buffer the streaming response and assemble a JSON reply.
		result, handleErr = s.handleAnthropicBufferedStreamingResponse(resp, c, account, originalModel, billingModel, upstreamModel, startTime)
	}
	finishOpenAIHTTPCapture(resp)
	// A pre-output semantic failure is still safe to replay on another account.
	// Do not attach a usage/capture-bearing result here: the handler uses a nil
	// result as the failover boundary, and the next attempt will replace this
	// bridge through the capture generation token.
	var preOutputFailover *UpstreamFailoverError
	if handleErr != nil && errors.As(handleErr, &preOutputFailover) && !IsResponseCommitted(c) && OpenAICompactKeepaliveAdjustedWrittenSize(c) < 0 {
		return nil, handleErr
	}
	if handleErr != nil {
		captureOnlyFailure := result == nil
		if result == nil {
			result = &OpenAIForwardResult{
				Model: originalModel, BillingModel: billingModel, UpstreamModel: upstreamModel,
				Stream: clientStream, Duration: time.Since(startTime), ResponseHeaders: resp.Header.Clone(),
				UpstreamHTTPStatus: resp.StatusCode,
			}
		}
		result.UpstreamFailed = captureOnlyFailure
		if !isStagedConvertedClientWriteError(handleErr) {
			result.CaptureTerminalError = true
		}
		s.applyOpenAIHTTPSuccessCapture(c, account, result)
	}

	// cyber_policy：标记已设、error 已按 Anthropic 格式发给客户端。丢弃 result、返回哨兵，
	// 使 handler 落入 tokens=0 免费用量行（对齐 /v1/responses），不计费、不 failover。
	if GetOpsCyberPolicy(c) != nil {
		if handleErr == nil {
			handleErr = errOpenAICyberPolicyForwarded
		}
		return nil, handleErr
	}

	// Only successful turns advance the continuation state.
	if handleErr == nil && result != nil {
		s.applyOpenAIHTTPSuccessCapture(c, account, result)
		if compatContinuationEnabled && promptCacheKey != "" && result.ResponseID != "" {
			s.bindOpenAICompatSessionResponseID(ctx, c, account, promptCacheKey, result.ResponseID)
		}
		if promptCacheKey != "" && anthropicDigestChain != "" {
			s.bindOpenAICompatAnthropicDigestPromptCacheKey(account, apiKeyID, anthropicDigestChain, promptCacheKey, anthropicMatchedDigestChain)
		}
		if tier := resolvedOpenAIUpstreamServiceTier(c, outboundTier); tier != nil {
			result.ServiceTier = tier
		}
	}
	if result != nil && (handleErr == nil || (errors.Is(handleErr, ErrOpenAIUpstreamStreamTruncated) && result.HasBillableUsage())) {
		if responsesReq.Reasoning != nil && responsesReq.Reasoning.Effort != "" {
			re := responsesReq.Reasoning.Effort
			result.ReasoningEffort = &re
		}
	}

	// Extract and save Codex usage snapshot from response headers (for OAuth accounts).
	// 排除 spark 影子:其 codex_* 仅由 QueryUsage(/wham/usage bengalfox)更新(外审第7轮 P1)。
	if handleErr == nil && account.Type == AccountTypeOAuth && !account.IsShadow() && account.Platform != PlatformGrok {
		if snapshot := ParseCodexRateLimitHeaders(resp.Header); snapshot != nil {
			s.updateCodexUsageSnapshot(ctx, account.ID, snapshot)
		}
	} else if handleErr == nil && account.IsShadow() && account.ParentAccountID != nil {
		notifyOpenAIAutoReset(*account.ParentAccountID)
	}

	result = finalizeOpenAIForwardResult(c, result, responsesBody)
	stampOpenAIResponsesUpstreamEndpoint(c, result)
	return result, handleErr
}

func ensureCodexOAuthInstructionsField(reqBody map[string]any) {
	if reqBody == nil {
		return
	}
	if value, ok := reqBody["instructions"]; !ok || value == nil {
		reqBody["instructions"] = ""
		return
	}
	if _, ok := reqBody["instructions"].(string); !ok {
		reqBody["instructions"] = ""
	}
}

// handleAnthropicErrorResponse reads an upstream error and returns it in
// Anthropic error format.
func (s *OpenAIGatewayService) handleAnthropicErrorResponse(
	resp *http.Response,
	c *gin.Context,
	account *Account,
	requestedModel ...string,
) (*OpenAIForwardResult, error) {
	return s.handleCompatErrorResponse(resp, c, account, writeAnthropicError, requestedModel...)
}

// handleAnthropicBufferedStreamingResponse reads all Responses SSE events from
// the upstream streaming response, finds the terminal event (response.completed
// / response.incomplete / response.failed), converts the complete response to
// Anthropic Messages JSON format, and writes it to the client.
// This is used when the client requested stream=false but the upstream is always
// streaming.
func (s *OpenAIGatewayService) handleAnthropicBufferedStreamingResponse(
	resp *http.Response,
	c *gin.Context,
	account *Account,
	originalModel string,
	billingModel string,
	upstreamModel string,
	startTime time.Time,
) (*OpenAIForwardResult, error) {
	requestID := resp.Header.Get("x-request-id")

	finalResponse, usage, acc, _, prior, err := s.readOpenAICompatBufferedTerminal(resp, c, account, "openai messages buffered", requestID)
	if err != nil {
		return nil, s.newOpenAIStreamFailoverErrorFromResponse(c, account, false, requestID, nil, "upstream stream read failed before a terminal event: "+sanitizeStreamError(err), resp)
	}

	if finalResponse == nil {
		return nil, s.newOpenAIStreamFailoverErrorFromResponse(c, account, false, requestID, nil, "upstream stream ended without a terminal response event", resp)
	}
	observer := upstreamResponseModelObserverFromContext(c)
	if observer == nil {
		observer = beginUpstreamResponseModelObservation(c)
	}
	prior.apply(observer)
	observer.Observe(finalResponse.Model, true)
	observer.ObserveServiceTier(finalResponse.ServiceTier, true)

	responseStatus := strings.ToLower(strings.TrimSpace(finalResponse.Status))
	if openAIResponsesStatusIsExplicitlyIncomplete(responseStatus) && responseStatus != "failed" && !openAICompatOutputLimitReached(finalResponse) {
		payload, _ := json.Marshal(gin.H{"type": "response." + responseStatus, "response": finalResponse})
		message := openAICompatFailedResponseMessage(finalResponse)
		return nil, s.newOpenAIStreamFailoverErrorFromResponse(c, account, false, requestID, payload, message, resp)
	}
	if responseStatus == "failed" {
		payload := prior.terminalRawPayload
		if len(payload) == 0 {
			payload, _ = json.Marshal(gin.H{"type": "response.failed", "response": finalResponse})
		}
		if hit, code, msg := detectOpenAICyberPolicy(payload); hit {
			MarkOpsCyberPolicy(c, CyberPolicyMark{
				Code:           code,
				Message:        msg,
				Body:           truncateString(string(payload), 4096),
				UpstreamStatus: http.StatusOK,
				UpstreamInTok:  usage.InputTokens,
				UpstreamOutTok: usage.OutputTokens,
			})
			clientMsg := msg
			if clientMsg == "" {
				clientMsg = "Request blocked by upstream cyber-security policy"
			}
			writeAnthropicError(c, http.StatusBadRequest, "invalid_request_error", clientMsg)
			return nil, fmt.Errorf("openai cyber_policy: %s", msg)
		}
		message := openAICompatFailedResponseMessage(finalResponse)
		shouldFailover := openAIStreamFailedEventShouldFailover(payload, message)
		if prior.terminalEventType == "error" {
			shouldFailover = openAIStreamErrorEventShouldFailover(payload, message)
		}
		if shouldFailover {
			return nil, s.newOpenAIStreamFailoverErrorFromResponseWithModel(c, account, false, requestID, payload, message, upstreamModel, resp)
		}
		s.handleOpenAIStreamTerminalAccountSideEffects(c, account, payload, message, resp.Header, upstreamModel)
		// 统一走语义状态推断 + body 归一化（与 /v1/responses 路径一致），
		// 使按错误码配置的透传规则可命中。
		if status, errType, errMsg, matched := applyOpenAIStreamFailedErrorPassthroughRule(
			c, account.Platform, payload, message,
		); matched {
			message = s.recordOpenAIStreamUpstreamError(c, account, false, requestID, "http_error", payload, message)
			if errMsg == "" {
				errMsg = message
			}
			MarkResponseCommitted(c)
			writeAnthropicError(c, status, errType, errMsg)
			return nil, fmt.Errorf("upstream response failed (passthrough): %s", errMsg)
		}
		if isOpenAIStreamDeterministicClientError(payload, message) {
			clientMsg := s.sanitizeOpenAICompatClientErrorMessage(c, account, message)
			MarkOpsRequestScopedError(c, openAIUpstreamClientErrorFallbackType)
			setOpsUpstreamError(c, http.StatusBadRequest, clientMsg, "")
			MarkResponseCommitted(c)
			writeAnthropicError(c, http.StatusBadRequest, openAIUpstreamClientErrorFallbackType, clientMsg)
			return nil, fmt.Errorf("upstream response failed: %s", clientMsg)
		}
		message = s.recordOpenAIStreamUpstreamError(c, account, false, requestID, "http_error", payload, message)
		writeAnthropicError(c, http.StatusBadGateway, "api_error", message)
		return nil, fmt.Errorf("upstream response failed: %s", message)
	}
	if strings.TrimSpace(finalResponse.Status) == "completed" {
		logOpenAISuccessMissingUsage(c.Request.Context(), c, account, resp, &usage, "response.completed", false)
	}

	// When the terminal event has an empty output array, reconstruct from
	// accumulated delta events so the client receives the full content.
	acc.SupplementResponseOutput(finalResponse)

	anthropicResp := apicompat.ResponsesToAnthropic(finalResponse, originalModel)

	if s.responseHeaderFilter != nil {
		responseheaders.WriteFilteredHeaders(c.Writer.Header(), resp.Header, s.responseHeaderFilter)
	}
	c.Header("Content-Type", "application/json; charset=utf-8")
	c.JSON(http.StatusOK, anthropicResp)

	result := &OpenAIForwardResult{
		RequestID:                     requestID,
		UpstreamHeaders:               resp.Header,
		ResponseID:                    finalResponse.ID,
		Usage:                         usage,
		Model:                         originalModel,
		BillingModel:                  billingModel,
		UpstreamModel:                 upstreamModel,
		UpstreamResponseModel:         observedUpstreamResponseModel(c),
		UpstreamResponseModelConflict: observedUpstreamResponseModelConflict(c),
		UpstreamResponseServiceTier:   observedUpstreamResponseServiceTier(c),
		Stream:                        false,
		Duration:                      time.Since(startTime),
		CaptureResponseComplete:       true,
	}
	return result, nil
}

func isOpenAICompatResponsesTerminalEvent(eventType string) bool {
	switch strings.TrimSpace(eventType) {
	case "response.completed", "response.done", "response.incomplete", "response.failed", "response.cancelled", "response.canceled", "error":
		return true
	default:
		return false
	}
}

func openAICompatResponsesFailureStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "failed", "incomplete", "cancelled", "canceled":
		return true
	default:
		return false
	}
}

// An explicit generation limit is a normal length stop in Chat and Messages.
// Other incomplete responses and provider errors retain the failure policy.
func openAICompatOutputLimitReached(response *apicompat.ResponsesResponse) bool {
	return response != nil && response.Status == "incomplete" && response.Error == nil &&
		response.IncompleteDetails != nil && response.IncompleteDetails.Reason == "max_output_tokens"
}

func openAIResponsesStatusIsExplicitlyIncomplete(status string) bool {
	status = strings.ToLower(strings.TrimSpace(status))
	return status != "" && status != "completed"
}

// openAIResponsesTerminalFailureStatus classifies a terminal Responses event
// from both its event name and the authoritative nested response.status. Some
// providers emit response.completed/response.done even when the response
// itself ended as failed, incomplete, or cancelled.
func openAIResponsesTerminalFailureStatus(payload []byte, eventType string) (bool, string) {
	eventStatus := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(eventType)), "response.")
	if (eventStatus == "incomplete" || eventStatus == "done" || eventStatus == "completed") &&
		gjson.GetBytes(payload, "response.status").String() == "incomplete" &&
		gjson.GetBytes(payload, "response.incomplete_details.reason").String() == "max_output_tokens" &&
		gjson.GetBytes(payload, "response.error").Type == gjson.Null && gjson.GetBytes(payload, "error").Type == gjson.Null {
		return false, eventStatus
	}
	if openAICompatResponsesFailureStatus(eventStatus) {
		return true, eventStatus
	}
	status := strings.ToLower(strings.TrimSpace(gjson.GetBytes(payload, "response.status").String()))
	if eventStatus == "completed" || eventStatus == "done" {
		if status == "" || status == "completed" {
			return false, status
		}
		// A terminal event carrying an explicitly non-terminal or unknown nested
		// status is not a completed provider response.
		return true, status
	}
	return false, eventStatus
}

func isOpenAICompatDoneSentinelLine(line string) bool {
	payload, ok := extractOpenAISSEDataLine(line)
	return ok && strings.TrimSpace(payload) == "[DONE]"
}

// A positive Content-Length proves that this response has a finite wire body.
// In that case a terminal frame does not need to trade correctness for an
// indefinitely open SSE connection: drain the remaining bytes and reject any
// provider data after the application terminal. Zero is treated as unknown
// because many synthetic/compat responses omit Content-Length entirely.
func openAICompatHasKnownFiniteBody(resp *http.Response) bool {
	return resp != nil && resp.ContentLength > 0
}

func openAICompatTerminalResponse(event *apicompat.ResponsesStreamEvent, payload []byte) *apicompat.ResponsesResponse {
	if event == nil {
		return nil
	}
	switch strings.TrimSpace(event.Type) {
	case "response.failed", "error":
		// Some providers omit the nested status and put the error at the top
		// level. Preserve any response metadata, including already billed usage.
		response := event.Response
		if response == nil {
			response = &apicompat.ResponsesResponse{}
		}
		response.Status = "failed"
		if response.Error == nil {
			message := extractOpenAISSEErrorMessage(payload)
			if message == "" {
				message = "Upstream response failed"
			}
			response.Error = &apicompat.ResponsesError{Code: event.Code, Message: message}
		}
		return response
	default:
		return event.Response
	}
}

func openAICompatBufferedPriorModel(event *apicompat.ResponsesStreamEvent) (string, bool) {
	if event == nil || event.Response == nil || isOpenAICompatResponsesTerminalEvent(event.Type) {
		return "", false
	}
	model := strings.TrimSpace(event.Response.Model)
	if model == "" {
		return "", false
	}
	return model, true
}

// openAICompatPriorModelAudit 是一次缓冲读取的固定大小审计状态。
// 只有 Grok 折叠非终止 model：保留一条按既有上限截断的声明和冲突位。
// 后面的不同声明只置冲突，不按事件数量或原文长度继续保存。
func (s *OpenAIGatewayService) sanitizeOpenAICompatClientErrorMessage(c *gin.Context, account *Account, message string) string {
	if account != nil && message != "" {
		ctx := context.Background()
		if c != nil && c.Request != nil {
			ctx = c.Request.Context()
		}
		message = string(s.redactAgentIdentitySensitiveBody(ctx, account, []byte(message)))
	}
	clientMsg := sanitizeOpenAIPassthroughClientErrorText(account, message)
	if clientMsg == "" {
		return openAIUpstreamClientErrorFallbackMessage
	}
	return clientMsg
}

type openAICompatPriorModelAudit struct {
	terminalEventType  string
	terminalRawPayload []byte
	enabled            bool
	observer           upstreamResponseModelObserver
}

func newOpenAICompatPriorModelAudit(account *Account) openAICompatPriorModelAudit {
	return openAICompatPriorModelAudit{enabled: account != nil && account.IsGrok()}
}

func (a *openAICompatPriorModelAudit) record(event *apicompat.ResponsesStreamEvent) {
	if a == nil || !a.enabled {
		return
	}
	model, ok := openAICompatBufferedPriorModel(event)
	if !ok {
		return
	}
	a.observer.Observe(model, false)
}

func (a openAICompatPriorModelAudit) apply(observer *upstreamResponseModelObserver) {
	if !a.enabled || observer == nil {
		return
	}
	if a.observer.first != "" {
		observer.Observe(a.observer.first, false)
	}
	if a.observer.conflict {
		observer.conflict = true
	}
}

func (s *OpenAIGatewayService) readOpenAICompatBufferedTerminal(
	resp *http.Response,
	c *gin.Context,
	account *Account,
	logPrefix string,
	requestID string,
) (*apicompat.ResponsesResponse, OpenAIUsage, *apicompat.BufferedResponseAccumulator, []openAIResponsesImageResult, openAICompatPriorModelAudit, error) {
	acc := apicompat.NewBufferedResponseAccumulator()
	acc.XAIServerSideSearch = account != nil && account.IsGrok()
	prior := newOpenAICompatPriorModelAudit(account)
	var usage OpenAIUsage
	imageResults := make([]openAIResponsesImageResult, 0, 1)
	imageResultSeen := make(map[string]int)
	imageRetentionBudget := &openAIResponsesImageRetentionBudget{}
	if resp == nil || resp.Body == nil {
		return nil, usage, acc, imageResults, prior, errors.New("upstream response body is nil")
	}

	lineReader := newProviderLineReader(resp, s.cfg, func(r io.Reader) *bufio.Scanner {
		return newBufferedProviderSSEScanner(r, s.cfg)
	})
	defer lineReader.Close()

	responseLimit := resolveUpstreamResponseReadLimit(s.cfg)
	parser := openAICompatSSEFrameParser{maxEventBytes: responseLimit}
	var terminalResponse *apicompat.ResponsesResponse
	terminalSeen := false
	var terminalTailDeadline time.Time
	finishTerminal := func() (*apicompat.ResponsesResponse, OpenAIUsage, *apicompat.BufferedResponseAccumulator, []openAIResponsesImageResult, openAICompatPriorModelAudit, error) {
		return terminalResponse, usage, acc, imageResults, prior, nil
	}
	processFrame := func(frame openAICompatSSEFrame) error {
		trimmed := strings.TrimSpace(frame.Data)
		if trimmed == "[DONE]" {
			return nil
		}
		payload := openAICompatPayloadWithEventType(frame.Data, frame.EventType)
		payload = string(restoreCodexToolNamesFromContext(c, []byte(payload)))
		if retainErr := collectOpenAIResponsesImageResultsFromEventPayloadRetained([]byte(payload), &imageResults, imageResultSeen, imageRetentionBudget, 0); retainErr != nil {
			return fmt.Errorf("retain OpenAI Responses buffered image output: %w", retainErr)
		}

		var event apicompat.ResponsesStreamEvent
		if err := json.Unmarshal([]byte(payload), &event); err != nil {
			return fmt.Errorf("decode OpenAI Responses event: %w", err)
		}
		s.parseSSEUsageBytesWithType([]byte(payload), event.Type, &usage)
		if err := acc.ProcessEvent(&event); err != nil {
			return fmt.Errorf("retain OpenAI Responses buffered output: %w", err)
		}
		if !isOpenAICompatResponsesTerminalEvent(event.Type) {
			prior.record(&event)
			return nil
		}
		response := openAICompatTerminalResponse(&event, []byte(payload))
		if response == nil {
			terminalSeen = true
			return nil
		}
		if event.Usage != nil {
			usage = copyOpenAIUsageFromResponsesUsage(event.Usage)
			if response.Usage == nil {
				response.Usage = event.Usage
			}
		}
		if response.Usage != nil {
			usage = copyOpenAIUsageFromResponsesUsage(response.Usage)
		}
		mergeOpenAIUsageKiroCreditsFromJSON(&usage, []byte(payload))
		terminalResponse = response
		if response.Status == "failed" {
			prior.terminalEventType, prior.terminalRawPayload = event.Type, []byte(payload)
		}
		terminalSeen = true
		return nil
	}
	finishPendingFrame := func() error {
		hadProviderTail := parser.HasPendingProviderData()
		frame, complete, err := parser.Finish()
		if err != nil {
			return err
		}
		if !complete {
			if hadProviderTail {
				return errors.New("OpenAI Responses stream ended with an incomplete provider event")
			}
			return nil
		}
		return processFrame(frame)
	}
	for {
		var line string
		var ok bool
		var err error
		if terminalSeen {
			if terminalTailDeadline.IsZero() {
				terminalTailDeadline = time.Now().Add(providerTerminalTailDrainGrace)
			}
			var timedOut bool
			line, ok, timedOut, err = lineReader.NextBefore(terminalTailDeadline)
			if timedOut {
				bufferedTail, closeErr := lineReader.CloseAndCollectBufferedTail()
				if closeErr != nil {
					return nil, usage, acc, imageResults, prior, closeErr
				}
				for _, tailLine := range bufferedTail {
					frame, complete, addErr := parser.AddLine(tailLine)
					if addErr != nil {
						return nil, usage, acc, imageResults, prior, addErr
					}
					if complete {
						if processErr := processFrame(frame); processErr != nil {
							return nil, usage, acc, imageResults, prior, processErr
						}
					}
				}
				if finishErr := finishPendingFrame(); finishErr != nil {
					return nil, usage, acc, imageResults, prior, finishErr
				}
				return finishTerminal()
			}
		} else {
			line, ok, err = lineReader.Next()
		}
		if err != nil {
			if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
				logger.L().Warn(logPrefix+": read error",
					zap.Error(err),
					zap.String("request_id", requestID),
				)
			}
			return nil, usage, acc, imageResults, prior, err
		}
		if !ok {
			if finishErr := finishPendingFrame(); finishErr != nil {
				return nil, usage, acc, imageResults, prior, finishErr
			}
			return finishTerminal()
		}

		frame, complete, err := parser.AddLine(line)
		if err != nil {
			return nil, usage, acc, imageResults, prior, err
		}
		if !complete {
			continue
		}
		if err := processFrame(frame); err != nil {
			return nil, usage, acc, imageResults, prior, err
		}
	}
}

// handleAnthropicStreamingResponse reads Responses SSE events from upstream,
// converts each to Anthropic SSE events, and writes them to the client.
// When StreamKeepaliveInterval is configured, it uses a goroutine + channel
// pattern to send Anthropic ping events during periods of upstream silence,
// preventing proxy/client timeout disconnections.
func (s *OpenAIGatewayService) handleAnthropicStreamingResponse(
	resp *http.Response,
	c *gin.Context,
	account *Account,
	originalModel string,
	billingModel string,
	upstreamModel string,
	startTime time.Time,
	outboundTier *string,
) (*OpenAIForwardResult, error) {
	requestID := resp.Header.Get("x-request-id")
	writeStreamHeaders := s.newStreamHeaderWriter(c, resp.Header)

	state := apicompat.NewResponsesEventToAnthropicState()
	state.Model = originalModel
	state.XAIServerSideSearch = account != nil && account.IsGrok()
	var usage OpenAIUsage
	responseID := ""
	var firstTokenMs *int
	firstChunk := true
	clientDisconnected := false
	clientOutputStarted := false
	semanticOutput := false
	staged := &stagedConvertedStream{}
	defer func() { _ = staged.close() }()
	var stagedWriteErr error
	var streamFailoverErr error
	var streamNonFailoverErr error
	providerTerminalObserved := false
	captureResponseComplete := false
	terminalEventType := ""

	readActivity := newProviderBodyReadActivity(resp.Body)
	scanner := s.newUpstreamSSEScanner(readActivity)

	streamInterval := time.Duration(0)
	if s.cfg != nil && s.cfg.Gateway.StreamDataIntervalTimeout > 0 {
		streamInterval = time.Duration(s.cfg.Gateway.StreamDataIntervalTimeout) * time.Second
	}
	var intervalTicker *time.Ticker
	if streamInterval > 0 {
		intervalTicker = time.NewTicker(streamInterval)
		defer intervalTicker.Stop()
	}
	var intervalCh <-chan time.Time
	if intervalTicker != nil {
		intervalCh = intervalTicker.C
	}
	observer := upstreamResponseModelObserverFromContext(c)
	if observer == nil {
		observer = beginUpstreamResponseModelObservation(c)
	}

	// resultWithUsage builds the final result snapshot.
	resultWithUsage := func() *OpenAIForwardResult {
		out := &OpenAIForwardResult{
			RequestID:                     requestID,
			UpstreamHeaders:               resp.Header,
			ResponseID:                    responseID,
			Usage:                         usage,
			Model:                         originalModel,
			BillingModel:                  billingModel,
			UpstreamModel:                 upstreamModel,
			UpstreamResponseModel:         observedUpstreamResponseModel(c),
			UpstreamResponseModelConflict: observedUpstreamResponseModelConflict(c),
			UpstreamResponseServiceTier:   observedUpstreamResponseServiceTier(c),
			Stream:                        true,
			Duration:                      time.Since(startTime),
			FirstTokenMs:                  firstTokenMs,
			ClientDisconnect:              clientDisconnected,
			CaptureResponseComplete:       captureResponseComplete,
		}
		if staged.committed && semanticOutput && out.HasBillableUsage() {
			out.ServiceTier = resolvedOpenAIUpstreamServiceTier(c, outboundTier)
		}
		return out
	}
	handleStagedWriteErr := func(err error) {
		if err == nil {
			return
		}
		stagedWriteErr = err
		if isStagedConvertedClientWriteError(err) {
			clientDisconnected = true
			return
		}
		if !staged.committed {
			streamFailoverErr = s.newOpenAIStreamFailoverErrorFromResponse(c, account, false, requestID, nil, "OpenAI messages first-output staging failed: "+sanitizeStreamError(err), resp)
			return
		}
		clientDisconnected = true
		streamNonFailoverErr = fmt.Errorf("OpenAI messages downstream staging failed: %w", err)
	}

	// processDataLine handles a single "data: ..." SSE line from upstream.
	processDataLine := func(payload string) bool {
		payload = string(restoreCodexToolNamesFromContext(c, []byte(payload)))
		if firstChunk {
			firstChunk = false
			ms := int(time.Since(startTime).Milliseconds())
			firstTokenMs = &ms
		}
		payloadBytes := []byte(payload)
		var event apicompat.ResponsesStreamEvent
		if err := json.Unmarshal(payloadBytes, &event); err != nil {
			logger.L().Warn("openai messages stream: failed to parse event",
				zap.Error(err),
				zap.String("request_id", requestID),
			)
			message := "OpenAI Responses returned malformed JSON data"
			if !staged.committed {
				streamFailoverErr = s.newOpenAIStreamFailoverErrorFromResponse(c, account, false, requestID, []byte(payload), message, resp)
			} else {
				streamNonFailoverErr = fmt.Errorf("%s: %w", message, err)
			}
			return true
		}
		observer.ObserveOpenAI([]byte(payload), event.Type)

		eventType := strings.TrimSpace(event.Type)
		if openAIResponsesEventIsSemanticPayload([]byte(payload), eventType) {
			semanticOutput = true
		}
		isBareErrorEvent := eventType == "error"
		isTerminalEvent := isOpenAICompatResponsesTerminalEvent(eventType) || isBareErrorEvent
		terminalFailed, _ := openAIResponsesTerminalFailureStatus([]byte(payload), eventType)
		if (eventType == "response.completed" || eventType == "response.done" || eventType == "response.incomplete") && !terminalFailed {
			captureResponseComplete = true
		}
		if isTerminalEvent {
			providerTerminalObserved = true
			terminalEventType = eventType
			usage = resolveOpenAIMessagesTerminalUsage(payloadBytes, usage)
			if event.Response != nil {
				if id := strings.TrimSpace(event.Response.ID); id != "" {
					responseID = id
				}
			}
			// cyber_policy 致命不可重试：标记供 handler 事后记录；以 Anthropic SSE error 事件
			// 回写让客户端感知并停止重试（F4），丢弃后续转换输出。
			if terminalFailed || isBareErrorEvent {
				payloadBytes := []byte(payload)
				if hit, code, msg := detectOpenAICyberPolicy(payloadBytes); hit {
					MarkOpsCyberPolicy(c, CyberPolicyMark{
						Code:           code,
						Message:        msg,
						Body:           truncateString(payload, 4096),
						UpstreamStatus: http.StatusOK,
						UpstreamInTok:  usage.InputTokens,
						UpstreamOutTok: usage.OutputTokens,
					})
					if !clientDisconnected {
						clientMsg := msg
						if clientMsg == "" {
							clientMsg = "Request blocked by upstream cyber-security policy"
						}
						writeStreamHeaders()
						if _, err := fmt.Fprint(c.Writer, buildAnthropicStreamErrorSSE("invalid_request_error", clientMsg)); err == nil {
							c.Writer.Flush()
						}
						clientDisconnected = true
					}
					return true
				}
				message := extractOpenAISSEErrorMessage(payloadBytes)
				// Once Anthropic output has started, switching accounts would splice
				// two model streams together. Surface a proper Anthropic error event
				// instead of returning a failover error that the handler cannot retry.
				shouldFailover := openAIStreamFailedEventShouldFailover(payloadBytes, message)
				if isBareErrorEvent {
					shouldFailover = openAIStreamErrorEventShouldFailover(payloadBytes, message)
				}
				if !staged.committed && shouldFailover {
					streamFailoverErr = s.newOpenAIStreamFailoverErrorFromResponseWithModel(c, account, false, requestID, payloadBytes, message, upstreamModel, resp)
					return true
				}
				s.handleOpenAIStreamTerminalAccountSideEffects(c, account, payloadBytes, message, resp.Header, upstreamModel)
				errStatus, errType := http.StatusBadGateway, "api_error"
				var errMsg string
				// 统一走语义状态推断 + body 归一化（与 /v1/responses 路径一致），
				// 使按错误码配置的透传规则可命中。
				if status, et, em, matched := applyOpenAIStreamFailedErrorPassthroughRule(
					c, account.Platform, payloadBytes, message,
				); matched {
					errMsg = s.recordOpenAIStreamUpstreamError(c, account, false, requestID, "http_error", payloadBytes, message)
					if em != "" {
						errMsg = em
					}
					errStatus, errType = status, et
					MarkResponseCommitted(c)
				} else if isOpenAIStreamDeterministicClientError(payloadBytes, message) {
					errMsg = s.sanitizeOpenAICompatClientErrorMessage(c, account, message)
					errStatus, errType = http.StatusBadRequest, openAIUpstreamClientErrorFallbackType
					MarkOpsRequestScopedError(c, errType)
					setOpsUpstreamError(c, http.StatusBadRequest, errMsg, "")
				} else {
					errMsg = s.recordOpenAIStreamUpstreamError(c, account, false, requestID, "http_error", payloadBytes, message)
				}
				if !clientDisconnected {
					if !clientOutputStarted {
						writeAnthropicError(c, errStatus, errType, errMsg)
						clientOutputStarted = true
					} else {
						writeStreamHeaders()
						if _, err := fmt.Fprint(c.Writer, buildAnthropicStreamErrorSSE(errType, errMsg)); err == nil {
							c.Writer.Flush()
						}
					}
				}
				streamNonFailoverErr = fmt.Errorf("upstream response failed: %s", errMsg)
				return true
			}
			if openAIUsageHasTokens(&usage) {
				// The Anthropic terminal event and settlement use the same snapshot.
				event.Usage = responsesUsageFromCCUsage(usage)
				if event.Response != nil {
					event.Response.Usage = event.Usage
				}
			}
		} else {
			s.parseSSEUsageBytesWithType(payloadBytes, event.Type, &usage)
		}

		// Convert to Anthropic events
		events := apicompat.ResponsesEventToAnthropicEvents(&event, state)
		if !clientDisconnected {
			for _, evt := range events {
				sse, err := apicompat.ResponsesAnthropicEventToSSE(evt)
				if err != nil {
					logger.L().Warn("openai messages stream: failed to marshal event",
						zap.Error(err),
						zap.String("request_id", requestID),
					)
					continue
				}
				// A known finite response can be drained to EOF before exposing its
				// terminal conversion. This keeps a terminal-plus-tail protocol error
				// replay-safe when no semantic output preceded it, while indefinite SSE
				// connections still return immediately at the application terminal.
				commit := semanticOutput || (isTerminalEvent && event.Response != nil && !terminalFailed && !openAICompatHasKnownFiniteBody(resp))
				if err := staged.write(c, writeStreamHeaders, sse, commit); err != nil {
					handleStagedWriteErr(err)
					logger.L().Info("openai messages stream: client disconnected, continuing to drain upstream for billing",
						zap.String("request_id", requestID),
					)
					break
				}
				clientOutputStarted = staged.committed
			}
		}
		if len(events) > 0 && !clientDisconnected && staged.committed {
			c.Writer.Flush()
		}
		return isTerminalEvent || streamFailoverErr != nil || streamNonFailoverErr != nil
	}

	// finalizeStream sends any remaining Anthropic events and returns the result.
	finalizeStream := func() (*OpenAIForwardResult, error) {
		if stagedWriteErr != nil && streamFailoverErr == nil && streamNonFailoverErr == nil {
			handleStagedWriteErr(stagedWriteErr)
		}
		// A finite stream may end without a text delta. The converter can already
		// have staged message_stop, leaving the finalizer with nothing to emit.
		if providerTerminalObserved && streamFailoverErr == nil && streamNonFailoverErr == nil &&
			!clientDisconnected && !staged.committed && staged.pending != nil {
			if err := staged.write(c, writeStreamHeaders, "", true); err != nil {
				handleStagedWriteErr(err)
			}
			clientOutputStarted = staged.committed
		}
		if streamFailoverErr != nil {
			if !staged.committed {
				return nil, streamFailoverErr
			}
			return resultWithUsage(), streamFailoverErr
		}
		if streamNonFailoverErr != nil {
			return resultWithUsage(), streamNonFailoverErr
		}
		if finalEvents := apicompat.FinalizeResponsesAnthropicStream(state); len(finalEvents) > 0 && !clientDisconnected {
			for _, evt := range finalEvents {
				sse, err := apicompat.ResponsesAnthropicEventToSSE(evt)
				if err != nil {
					continue
				}
				if err := staged.write(c, writeStreamHeaders, sse, true); err != nil {
					handleStagedWriteErr(err)
					logger.L().Info("openai messages stream: client disconnected during final flush",
						zap.String("request_id", requestID),
					)
					break
				}
				clientOutputStarted = staged.committed
			}
			if !clientDisconnected {
				c.Writer.Flush()
			}
		}
		logOpenAISuccessMissingUsage(c.Request.Context(), c, account, resp, &usage, terminalEventType, clientDisconnected)
		return resultWithUsage(), nil
	}

	writeInterruptionError := func(readErr error) {
		if !clientOutputStarted || clientDisconnected || c.Request.Context().Err() != nil {
			return
		}
		if readErr != nil {
			s.recordOpenAIStreamUpstreamError(c, account, false, requestID, "stream_read_error", nil, "OpenAI messages stream read error")
		}
		writeAnthropicError(c, http.StatusBadGateway, "api_error", "Upstream stream interrupted")
	}

	// handleScanErr logs scanner errors if meaningful.
	handleScanErr := func(err error) {
		writeInterruptionError(err)
		if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			logger.L().Warn("openai messages stream: read error",
				zap.Error(err),
				zap.String("request_id", requestID),
			)
		}
	}
	missingTerminalErr := func() (*OpenAIForwardResult, error) {
		clientDisconnected = clientDisconnected || ginRequestContext(c).Err() != nil
		if !clientDisconnected {
			const message = "OpenAI messages stream ended before a terminal event"
			if !staged.committed {
				failure := s.newOpenAIStreamFailoverErrorFromResponse(c, account, false, requestID, nil, message, resp)
				failure.CaptureResponseIncomplete = true
				failure.UpstreamHTTPStatus = resp.StatusCode
				return nil, failure
			}
			const code = "stream_missing_terminal"
			s.recordOpenAIStreamUpstreamError(c, account, false, requestID, code, nil, message)
			MarkOpsPostResponseFailure(c, "upstream_error", code, message, http.StatusBadGateway, true)
		}
		result := resultWithUsage()
		if result.ServiceTier == nil && result.HasBillableUsage() {
			result.ServiceTier = resolvedOpenAIUpstreamServiceTier(c, outboundTier)
		}
		writeInterruptionError(nil)
		return result, newOpenAIUpstreamStreamReadError(ErrOpenAIUpstreamStreamTruncated)
	}
	processFrame := func(frame openAICompatSSEFrame) bool {
		payload := openAICompatPayloadWithEventType(frame.Data, frame.EventType)
		return processDataLine(payload)
	}

	// ── Determine keepalive interval ──
	keepaliveInterval := time.Duration(0)
	if s.cfg != nil && s.cfg.Gateway.StreamKeepaliveInterval > 0 {
		keepaliveInterval = time.Duration(s.cfg.Gateway.StreamKeepaliveInterval) * time.Second
	}

	// ── No keepalive: fast synchronous path (no goroutine overhead) ──
	if streamInterval <= 0 && keepaliveInterval <= 0 {
		providerScanFinished := false
		defer func() {
			if !providerScanFinished && captureResponseNeedsDrain(resp.Body) {
				drainCaptureResponseRemainderBounded(ginRequestContext(c), resp.Body, captureOverflowDrainTimeout)
			}
		}()
		parser := openAICompatSSEFrameParser{maxEventBytes: resolveUpstreamSSEEventLimit(s.cfg)}
		finishOpenTerminal := func() (*OpenAIForwardResult, error) {
			tailLines, scanErr := closeAndCollectScannerBufferedTail(resp, scanner, readActivity, providerTerminalTailDrainGrace)
			for _, line := range tailLines {
				if isOpenAICompatDoneSentinelLine(line) {
					continue
				}
				frame, ok, err := parser.AddLine(line)
				if err != nil {
					if !staged.committed {
						return nil, s.newOpenAIStreamFailoverErrorFromResponse(c, account, false, requestID, nil, err.Error(), resp)
					}
					return resultWithUsage(), newOpenAIUpstreamStreamReadError(err)
				}
				if ok && processFrame(frame) {
					return finalizeStream()
				}
			}
			if scanErr != nil {
				handleScanErr(scanErr)
				if !staged.committed {
					return nil, s.newOpenAIStreamFailoverErrorFromResponse(c, account, false, requestID, nil, "upstream stream read failed before semantic output: "+sanitizeStreamError(scanErr), resp)
				}
				return resultWithUsage(), newOpenAIUpstreamStreamReadError(scanErr)
			}
			if parser.HasPendingProviderData() {
				err := errors.New("OpenAI Responses stream ended with an incomplete provider event")
				if !staged.committed {
					return nil, s.newOpenAIStreamFailoverErrorFromResponse(c, account, false, requestID, nil, err.Error(), resp)
				}
				return resultWithUsage(), newOpenAIUpstreamStreamReadError(err)
			}
			return finalizeStream()
		}
		for scanner.Scan() {
			line := scanner.Text()
			if isOpenAICompatDoneSentinelLine(line) {
				if providerTerminalObserved {
					if openAICompatHasKnownFiniteBody(resp) {
						continue
					}
					return finishOpenTerminal()
				}
				return missingTerminalErr()
			}
			frame, ok, err := parser.AddLine(line)
			if err != nil {
				if !staged.committed {
					return nil, s.newOpenAIStreamFailoverErrorFromResponse(c, account, false, requestID, nil, err.Error(), resp)
				}
				return resultWithUsage(), newOpenAIUpstreamStreamReadError(err)
			}
			if !ok {
				continue
			}
			if processFrame(frame) {
				if providerTerminalObserved && streamFailoverErr == nil && streamNonFailoverErr == nil && stagedWriteErr == nil && openAICompatHasKnownFiniteBody(resp) {
					continue
				}
				if providerTerminalObserved && streamFailoverErr == nil && streamNonFailoverErr == nil && stagedWriteErr == nil {
					return finishOpenTerminal()
				}
				return finalizeStream()
			}
		}
		if err := scanner.Err(); err != nil {
			handleScanErr(err)
			if !staged.committed {
				failure := s.newOpenAIStreamFailoverErrorFromResponse(c, account, false, requestID, nil, "upstream stream read failed before semantic output: "+sanitizeStreamError(err), resp)
				return nil, errors.Join(failure, err)
			}
			return resultWithUsage(), fmt.Errorf("stream usage incomplete: %w", err)
		}
		providerScanFinished = true
		if frame, ok, err := parser.Finish(); err != nil {
			if !staged.committed {
				return nil, s.newOpenAIStreamFailoverErrorFromResponse(c, account, false, requestID, nil, err.Error(), resp)
			}
			return resultWithUsage(), newOpenAIUpstreamStreamReadError(err)
		} else if ok {
			if strings.TrimSpace(frame.Data) == "[DONE]" {
				return missingTerminalErr()
			}
			if processFrame(frame) {
				return finalizeStream()
			}
		}
		if providerTerminalObserved {
			return finalizeStream()
		}
		return missingTerminalErr()
	}

	// ── With keepalive: goroutine + channel + select ──
	type scanEvent struct {
		line string
		err  error
	}
	events := make(chan scanEvent, openAIDefaultStreamQueueSize)
	done := make(chan struct{})
	scanDone := make(chan struct{})
	queueBudget := newSSEQueueBudget(s.cfg)
	sendEvent := func(ev scanEvent) bool {
		if !queueBudget.acquire(len(ev.line), done) {
			return false
		}
		select {
		case events <- ev:
			return true
		case <-done:
			queueBudget.release(len(ev.line))
			return false
		}
	}
	go func() {
		defer close(scanDone)
		defer close(events)
		for scanner.Scan() {
			if !sendEvent(scanEvent{line: scanner.Text()}) {
				return
			}
		}
		if err := scanner.Err(); err != nil {
			_ = sendEvent(scanEvent{err: err})
		}
	}()
	providerScanFinished := false
	defer func() {
		if !providerScanFinished {
			drainCaptureScannerOnParserFailure(
				ginRequestContext(c), resp, events, scanDone, &readActivity.lastRead,
				streamInterval, func(ev scanEvent) { queueBudget.release(len(ev.line)) }, func() { close(done) },
			)
			return
		}
		close(done)
		closeCaptureResponseAndJoinScanner(resp, scanDone)
	}()

	var keepaliveTicker *time.Ticker
	if keepaliveInterval > 0 {
		keepaliveTicker = time.NewTicker(keepaliveInterval)
		defer keepaliveTicker.Stop()
	}
	var keepaliveCh <-chan time.Time
	if keepaliveTicker != nil {
		keepaliveCh = keepaliveTicker.C
	}
	lastDataAt := time.Now()
	parser := openAICompatSSEFrameParser{maxEventBytes: resolveUpstreamSSEEventLimit(s.cfg)}
	var terminalTailTimer *time.Timer
	var terminalTailCh <-chan time.Time
	terminalTailClosing := false
	armTerminalTail := func() {
		if terminalTailClosing || terminalTailCh != nil {
			return
		}
		terminalTailTimer = time.NewTimer(providerTerminalTailDrainGrace)
		terminalTailCh = terminalTailTimer.C
	}
	defer func() {
		if terminalTailTimer != nil {
			terminalTailTimer.Stop()
		}
	}()

	for {
		select {
		case ev, ok := <-events:
			if ok {
				queueBudget.release(len(ev.line))
			}
			if !ok {
				providerScanFinished = true
				// Upstream closed
				hadPendingProviderData := parser.HasPendingProviderData()
				if frame, ok, err := parser.Finish(); err != nil {
					if !staged.committed {
						return nil, s.newOpenAIStreamFailoverErrorFromResponse(c, account, false, requestID, nil, err.Error(), resp)
					}
					return resultWithUsage(), newOpenAIUpstreamStreamReadError(err)
				} else if ok {
					if strings.TrimSpace(frame.Data) == "[DONE]" {
						hadPendingProviderData = false
						if !providerTerminalObserved {
							return missingTerminalErr()
						}
					} else {
						hadPendingProviderData = false
						if processFrame(frame) {
							return finalizeStream()
						}
					}
				}
				if hadPendingProviderData && !providerTerminalObserved {
					return missingTerminalErr()
				}
				if hadPendingProviderData {
					err := errors.New("OpenAI Responses stream ended with an incomplete provider event")
					if !staged.committed {
						return nil, s.newOpenAIStreamFailoverErrorFromResponse(c, account, false, requestID, nil, err.Error(), resp)
					}
					return resultWithUsage(), newOpenAIUpstreamStreamReadError(err)
				}
				if providerTerminalObserved {
					return finalizeStream()
				}
				return missingTerminalErr()
			}
			if ev.err != nil {
				if terminalTailClosing && providerScannerCloseError(ev.err) {
					continue
				}
				handleScanErr(ev.err)
				if !staged.committed {
					failure := s.newOpenAIStreamFailoverErrorFromResponse(c, account, false, requestID, nil, "upstream stream read failed before semantic output: "+sanitizeStreamError(ev.err), resp)
					return nil, errors.Join(failure, ev.err)
				}
				return resultWithUsage(), fmt.Errorf("stream usage incomplete: %w", ev.err)
			}
			lastDataAt = time.Now()
			line := ev.line
			if isOpenAICompatDoneSentinelLine(line) {
				if providerTerminalObserved {
					if openAICompatHasKnownFiniteBody(resp) {
						continue
					}
					armTerminalTail()
					continue
				}
				return missingTerminalErr()
			}
			frame, ok, err := parser.AddLine(line)
			if err != nil {
				if !staged.committed {
					return nil, s.newOpenAIStreamFailoverErrorFromResponse(c, account, false, requestID, nil, err.Error(), resp)
				}
				return resultWithUsage(), newOpenAIUpstreamStreamReadError(err)
			}
			if !ok {
				continue
			}
			if processFrame(frame) {
				if providerTerminalObserved && streamFailoverErr == nil && streamNonFailoverErr == nil && stagedWriteErr == nil && openAICompatHasKnownFiniteBody(resp) {
					continue
				}
				if providerTerminalObserved && streamFailoverErr == nil && streamNonFailoverErr == nil && stagedWriteErr == nil {
					armTerminalTail()
					continue
				}
				return finalizeStream()
			}

		case <-terminalTailCh:
			remaining := providerTerminalTailDrainGrace - time.Since(readActivity.LastReadTime())
			if remaining > 0 {
				terminalTailTimer.Reset(remaining)
				continue
			}
			terminalTailCh = nil
			terminalTailClosing = true
			closeCaptureResponseUnderlying(resp)

		case <-intervalCh:
			lastRead := readActivity.LastReadTime()
			if time.Since(lastRead) < streamInterval {
				continue
			}
			if clientDisconnected {
				return resultWithUsage(), fmt.Errorf("stream usage incomplete after timeout")
			}
			logger.L().Warn("openai messages stream: data interval timeout",
				zap.String("request_id", requestID),
				zap.String("model", originalModel),
				zap.Duration("interval", streamInterval),
			)
			if !staged.committed {
				return nil, s.newOpenAIStreamFailoverErrorFromResponse(c, account, false, requestID, nil, fmt.Sprintf("upstream stream idle for %s before semantic output", streamInterval), resp)
			}
			writeInterruptionError(errProviderStreamIdleTimeout)
			return resultWithUsage(), fmt.Errorf("stream data interval timeout")

		case <-keepaliveCh:
			if clientDisconnected {
				continue
			}
			if clientOutputStarted && time.Since(lastDataAt) < keepaliveInterval {
				continue
			}
			// Stage pre-content pings with the prelude to preserve failover
			// and leave the HTTP status and response headers open.
			if err := staged.write(c, writeStreamHeaders, "event: ping\ndata: {\"type\":\"ping\"}\n\n", staged.committed); err != nil {
				handleStagedWriteErr(err)
				logger.L().Info("openai messages stream: keepalive delivery or staging failed",
					zap.String("request_id", requestID),
				)
				if isStagedConvertedClientWriteError(err) {
					continue
				}
				return finalizeStream()
			}
			clientOutputStarted = staged.committed
		}
	}
}

// writeAnthropicError writes an error response in Anthropic Messages API format.
// Once the response is committed as SSE (keepalive pings went out), a bare JSON
// body would be unreadable to the client's SSE parser, so the error is written
// as an SSE error event instead.
func writeAnthropicError(c *gin.Context, statusCode int, errType, message string) {
	if c.Writer.Written() && strings.HasPrefix(c.Writer.Header().Get("Content-Type"), "text/event-stream") {
		if _, err := fmt.Fprint(c.Writer, buildAnthropicStreamErrorSSE(errType, message)); err == nil {
			c.Writer.Flush()
		}
		return
	}
	c.JSON(statusCode, gin.H{
		"type": "error",
		"error": gin.H{
			"type":    errType,
			"message": message,
		},
	})
}

// buildAnthropicStreamErrorSSE builds one Anthropic SSE `error` event so a
// streaming response can terminate with a visible error (e.g. upstream
// cyber_policy) and programmatic clients stop retrying.
// Marshal 失败的兜底仅保留固定提示。
func buildAnthropicStreamErrorSSE(errType, message string) string {
	payload, err := json.Marshal(gin.H{
		"type": "error",
		"error": gin.H{
			"type":    errType,
			"message": message,
		},
	})
	if err != nil {
		return "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"" + errType + "\",\"message\":\"upstream error\"}}\n\n"
	}
	return "event: error\ndata: " + string(payload) + "\n\n"
}

// Prefer the nested terminal snapshot when it reports usage. Compatible
// upstreams may instead report it at the event level or only on earlier frames.
func resolveOpenAIMessagesTerminalUsage(payload []byte, progressive OpenAIUsage) OpenAIUsage {
	root := gjson.ParseBytes(payload)
	response := root.Get("response")
	terminal, hasUsage := openAIUsageFromGJSON(response.Get("usage"))
	if eventUsage, ok := openAIUsageFromGJSON(root.Get("usage")); ok &&
		(!hasUsage || (!openAIUsageHasTokens(&terminal) && openAIUsageHasTokens(&eventUsage))) {
		terminal, hasUsage = eventUsage, true
	}
	if !hasUsage || !openAIUsageHasTokens(&terminal) {
		terminal = progressive
	}
	// Hosted-tool tokens and credit meters are reported separately from the
	// terminal token snapshot. They supplement whichever token counts won.
	imageGen := response.Get("tool_usage.image_gen")
	if !imageGen.Exists() {
		imageGen = root.Get("tool_usage.image_gen")
	}
	mergeHostedImageGenToolUsage(imageGen, &terminal)
	mergeOpenAIUsageKiroCreditsFromJSON(&terminal, payload)
	return terminal
}

func copyOpenAIUsageFromResponsesUsage(usage *apicompat.ResponsesUsage) OpenAIUsage {
	if usage == nil {
		return OpenAIUsage{}
	}
	result := OpenAIUsage{
		InputTokens:              usage.InputTokens,
		OutputTokens:             usage.OutputTokens,
		CacheCreationInputTokens: usage.CacheCreationInputTokens,
	}
	if usage.InputTokensDetails != nil {
		result.CacheReadInputTokens = usage.InputTokensDetails.CachedTokens
	}
	return result
}
