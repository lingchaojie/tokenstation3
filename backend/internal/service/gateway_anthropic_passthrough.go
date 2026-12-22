package service

// 本文件由 gateway_service.go 纯移动拆分而来：Anthropic APIKey 直通
// （passthrough）转发路径及其流式/非流式响应与 usage 解析。仅做代码搬迁，
// 无任何行为变更。

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/Wei-Shaw/sub2api/internal/util/responseheaders"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"

	"github.com/gin-gonic/gin"
)

type anthropicPassthroughForwardInput struct {
	Body          []byte
	Parsed        *ParsedRequest
	RequestModel  string
	OriginalModel string
	RequestStream bool
	StartTime     time.Time
}

func (s *GatewayService) forwardAnthropicAPIKeyPassthrough(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	body []byte,
	reqModel string,
	originalModel string,
	reqStream bool,
	startTime time.Time,
) (*ForwardResult, error) {
	return s.forwardAnthropicAPIKeyPassthroughWithInput(ctx, c, account, anthropicPassthroughForwardInput{
		Body:          body,
		RequestModel:  reqModel,
		OriginalModel: originalModel,
		RequestStream: reqStream,
		StartTime:     startTime,
	})
}

func (s *GatewayService) forwardAnthropicAPIKeyPassthroughWithInput(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	input anthropicPassthroughForwardInput,
) (*ForwardResult, error) {
	token, tokenType, err := s.GetAccessToken(ctx, account)
	if err != nil {
		return nil, err
	}
	if tokenType != "apikey" {
		return nil, fmt.Errorf("anthropic api key passthrough requires apikey token, got: %s", tokenType)
	}

	proxyURL := ""
	if account.ProxyID != nil && account.Proxy != nil {
		proxyURL = account.Proxy.URL()
	}

	logger.LegacyPrintf("service.gateway", "[Anthropic 自动透传] 命中 API Key 透传分支: account=%d name=%s model=%s stream=%v",
		account.ID, account.Name, input.RequestModel, input.RequestStream)

	if c != nil {
		c.Set("anthropic_passthrough", true)
	}
	// Pre-filter: strip empty text blocks (including nested in tool_result) to prevent upstream 400.
	input.Body = StripEmptyTextBlocks(input.Body)
	// Pre-filter: strip web-search history blocks the upstream cannot accept
	// (emulation-synthesized ones always; genuine ones additionally for
	// passback-required third-party upstreams such as GLM/Kimi/DeepSeek,
	// which reject server_tool_use with 400). input.RequestModel 已是映射后的模型 ID。
	input.Body = FilterWebSearchHistoryBlocks(input.Body, input.RequestModel)
	if input.Parsed != nil {
		// 透传分支也会改写实际 wire body，成功 usage hash 依赖这里同步当前 body。
		if err := input.Parsed.ReplaceBody(input.Body); err != nil {
			return nil, err
		}
	}

	var resp *http.Response
	finishCapture := func() {}
	captureEnabled := s.cfg != nil && s.cfg.Gateway.Capture.Enabled &&
		account != nil && CaptureMayApplyFor(c, string(account.Platform))
	captureLimit := 0
	if s.cfg != nil {
		captureLimit = s.cfg.Gateway.Capture.MaxBodyBytes
	}
	retryStart := time.Now()
	for attempt := 1; attempt <= maxRetryAttempts; attempt++ {
		upstreamCtx, releaseUpstreamCtx := detachStreamUpstreamContext(ctx, input.RequestStream)
		upstreamReq, wireBody, err := s.buildUpstreamRequestAnthropicAPIKeyPassthrough(upstreamCtx, c, account, input.Body, token)
		releaseUpstreamCtx()
		if err != nil {
			return nil, err
		}
		if input.Parsed != nil && !bytes.Equal(wireBody, input.Body) {
			// build 阶段会按 beta 能力清理 body，发送前同步到 ParsedRequest 当前视图。
			if err := input.Parsed.ReplaceBody(wireBody); err != nil {
				return nil, err
			}
			input.Body = input.Parsed.Body.Bytes()
		}

		s.captureOutboundRequest(c, account, upstreamReq, wireBody)
		resp, err = s.httpUpstream.DoWithTLS(upstreamReq, proxyURL, account.ID, account.Concurrency, s.tlsFPProfileService.ResolveTLSProfile(account))
		finishCapture = beginCaptureResponse(c, resp, captureEnabled, captureLimit)
		if err != nil {
			if resp != nil && resp.Body != nil {
				_ = resp.Body.Close()
			}
			return nil, s.handleUpstreamTransportError(ctx, c, account, err, OpsUpstreamErrorEvent{
				UpstreamURL: safeUpstreamURL(upstreamReq.URL.String()),
				Passthrough: true,
			})
		}

		// 透传分支禁止 400 请求体降级重试（该重试会改写请求体）
		if resp.StatusCode >= 400 && resp.StatusCode != 400 && s.shouldRetryUpstreamError(account, resp.StatusCode) {
			if attempt < maxRetryAttempts {
				elapsed := time.Since(retryStart)
				if elapsed >= maxRetryElapsed {
					break
				}

				delay := retryBackoffDelay(attempt)
				remaining := maxRetryElapsed - elapsed
				if delay > remaining {
					delay = remaining
				}
				if delay <= 0 {
					break
				}

				respBody, _ := s.readUpstreamErrorBody(resp)
				_ = resp.Body.Close()
				appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
					ProxyID:            opsUpstreamProxyID(account),
					ProxyName:          opsUpstreamProxyName(account),
					Platform:           account.Platform,
					AccountID:          account.ID,
					AccountName:        account.Name,
					UpstreamStatusCode: resp.StatusCode,
					UpstreamRequestID:  resp.Header.Get("x-request-id"),
					UpstreamURL:        safeUpstreamURL(upstreamReq.URL.String()),
					Passthrough:        true,
					Kind:               "retry",
					Message:            extractUpstreamErrorMessage(respBody),
					Detail: func() string {
						if s.cfg != nil && s.cfg.Gateway.LogUpstreamErrorBody {
							return truncateString(string(respBody), s.cfg.Gateway.LogUpstreamErrorBodyMaxBytes)
						}
						return ""
					}(),
				})
				logger.LegacyPrintf("service.gateway", "Anthropic passthrough account %d: upstream error %d, retry %d/%d after %v (elapsed=%v/%v)",
					account.ID, resp.StatusCode, attempt, maxRetryAttempts, delay, elapsed, maxRetryElapsed)
				if err := sleepWithContext(ctx, delay); err != nil {
					return nil, err
				}
				continue
			}
			break
		}

		break
	}
	if resp == nil || resp.Body == nil {
		return nil, errors.New("upstream request failed: empty response")
	}
	streamOwnsResponseBody := false
	defer func() {
		finishCapture()
		if !streamOwnsResponseBody {
			_ = resp.Body.Close()
		}
	}()

	if resp.StatusCode >= 400 && s.shouldRetryUpstreamError(account, resp.StatusCode) {
		if s.shouldFailoverUpstreamError(resp.StatusCode) {
			respBody, readErr := s.readUpstreamErrorBody(resp)
			_ = resp.Body.Close()
			resp.Body = replayGatewayUpstreamErrorBody(respBody, readErr)

			logger.LegacyPrintf("service.gateway", "[Anthropic Passthrough] Upstream error (retry exhausted, failover): Account=%d(%s) Status=%d RequestID=%s Body=%s",
				account.ID, account.Name, resp.StatusCode, resp.Header.Get("x-request-id"), truncateString(string(respBody), 1000))

			s.handleRetryExhaustedSideEffects(ctx, resp, account, input.RequestModel)
			appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
				ProxyID:            opsUpstreamProxyID(account),
				ProxyName:          opsUpstreamProxyName(account),
				Platform:           account.Platform,
				AccountID:          account.ID,
				AccountName:        account.Name,
				UpstreamStatusCode: resp.StatusCode,
				UpstreamRequestID:  resp.Header.Get("x-request-id"),
				Passthrough:        true,
				Kind:               "retry_exhausted_failover",
				Message:            extractUpstreamErrorMessage(respBody),
				Detail: func() string {
					if s.cfg != nil && s.cfg.Gateway.LogUpstreamErrorBody {
						return truncateString(string(respBody), s.cfg.Gateway.LogUpstreamErrorBodyMaxBytes)
					}
					return ""
				}(),
			})
			return nil, &UpstreamFailoverError{
				StatusCode:                resp.StatusCode,
				ResponseBody:              respBody,
				RequestHeaders:            captureRequestHeadersFromResponse(resp),
				ResponseHeaders:           resp.Header.Clone(),
				UpstreamEndpoint:          captureEndpointFromResponse(resp),
				HasUpstreamHTTPResponse:   true,
				RetryableOnSameAccount:    account.IsPoolMode() && account.IsPoolModeRetryableStatus(resp.StatusCode),
				CaptureResponseIncomplete: !boundedUpstreamErrorResponseComplete(respBody, readErr, s.upstreamErrorBodyReadLimit()),
			}
		}
		return s.handleRetryExhaustedError(ctx, resp, c, account, input.RequestModel)
	}

	if resp.StatusCode >= 400 && s.shouldFailoverUpstreamError(resp.StatusCode) {
		respBody, readErr := s.readUpstreamErrorBody(resp)
		_ = resp.Body.Close()
		resp.Body = replayGatewayUpstreamErrorBody(respBody, readErr)

		logger.LegacyPrintf("service.gateway", "[Anthropic Passthrough] Upstream error (failover): Account=%d(%s) Status=%d RequestID=%s Body=%s",
			account.ID, account.Name, resp.StatusCode, resp.Header.Get("x-request-id"), truncateString(string(respBody), 1000))

		s.handleFailoverSideEffects(ctx, resp, account, input.RequestModel)
		appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
			ProxyID:            opsUpstreamProxyID(account),
			ProxyName:          opsUpstreamProxyName(account),
			Platform:           account.Platform,
			AccountID:          account.ID,
			AccountName:        account.Name,
			UpstreamStatusCode: resp.StatusCode,
			UpstreamRequestID:  resp.Header.Get("x-request-id"),
			Passthrough:        true,
			Kind:               "failover",
			Message:            extractUpstreamErrorMessage(respBody),
			Detail: func() string {
				if s.cfg != nil && s.cfg.Gateway.LogUpstreamErrorBody {
					return truncateString(string(respBody), s.cfg.Gateway.LogUpstreamErrorBodyMaxBytes)
				}
				return ""
			}(),
		})
		return nil, &UpstreamFailoverError{
			StatusCode:                resp.StatusCode,
			ResponseBody:              respBody,
			RequestHeaders:            captureRequestHeadersFromResponse(resp),
			ResponseHeaders:           resp.Header.Clone(),
			UpstreamEndpoint:          captureEndpointFromResponse(resp),
			HasUpstreamHTTPResponse:   true,
			RetryableOnSameAccount:    account.IsPoolMode() && account.IsPoolModeRetryableStatus(resp.StatusCode),
			CaptureResponseIncomplete: !boundedUpstreamErrorResponseComplete(respBody, readErr, s.upstreamErrorBodyReadLimit()),
		}
	}

	if resp.StatusCode >= 400 {
		return s.handleErrorResponse(ctx, resp, c, account, input.RequestModel)
	}

	var usage *ClaudeUsage
	var firstTokenMs *int
	var clientDisconnect bool
	var responseComplete bool
	if input.RequestStream {
		// The streaming reader must close the body itself to interrupt a blocked
		// Scanner and join its goroutine. Transfer ownership before entering it so
		// this caller does not close the same body a second time.
		streamOwnsResponseBody = true
		streamResult, err := s.handleStreamingResponseAnthropicAPIKeyPassthrough(ctx, resp, c, account, input.StartTime, input.RequestModel)
		if err != nil {
			// 流中断时保留已观测到的 usage 与错误一起返回，避免上游已计量的请求
			// 完全漏记漏计费（issue #5148）。
			if partial := partialStreamUsageResult(ctx, c, resp, streamResult, input.OriginalModel, input.RequestModel, input.StartTime, err); partial != nil {
				return partial, err
			}
			// Preserve a real HTTP exchange for the final-account terminal sink.
			// The next account's attempt reset will discard intermediate captures.
			var failure *UpstreamFailoverError
			if !errors.As(err, &failure) || !failure.HasUpstreamHTTPResponse {
				_, _ = takeCaptureResult(c)
			}
			return nil, err
		}
		usage = streamResult.usage
		firstTokenMs = streamResult.firstTokenMs
		clientDisconnect = streamResult.clientDisconnect
		responseComplete = streamResult.responseComplete
	} else {
		usage, err = s.handleNonStreamingResponseAnthropicAPIKeyPassthrough(ctx, resp, c, account)
		if err != nil {
			finishCapture()
			return failedForwardResultForError(c, resp, input.OriginalModel, input.RequestModel, false, input.StartTime, err), err
		}
		responseComplete = true
	}
	if usage == nil {
		usage = &ClaudeUsage{}
	}
	finishCapture()

	return attachCaptureToForwardResult(c, &ForwardResult{
		RequestID:                     resp.Header.Get("x-request-id"),
		UpstreamHeaders:               resp.Header,
		Usage:                         *usage,
		Model:                         input.OriginalModel,
		UpstreamModel:                 input.RequestModel,
		UpstreamResponseModel:         observedUpstreamResponseModel(c),
		UpstreamResponseModelConflict: observedUpstreamResponseModelConflict(c),
		UpstreamResponseServiceTier:   observedUpstreamResponseServiceTier(c),
		Stream:                        input.RequestStream,
		Duration:                      time.Since(input.StartTime),
		FirstTokenMs:                  firstTokenMs,
		ClientDisconnect:              clientDisconnect,
		CaptureResponseComplete:       responseComplete,
	}), nil
}

func (s *GatewayService) buildUpstreamRequestAnthropicAPIKeyPassthrough(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	body []byte,
	token string,
) (*http.Request, []byte, error) {
	targetURL := claudeAPIURL
	baseURL := getAnthropicGatewayBaseURL(account)
	if baseURL != "" {
		validatedURL, err := s.validateUpstreamBaseURL(baseURL)
		if err != nil {
			return nil, nil, err
		}
		targetURL = buildAnthropicMessagesURL(validatedURL)
	}

	// 能力维度 body sanitize：透传路径上 anthropic-beta header 原样透传客户端值，
	// 依此决定是否保留 body 中的 context_management。避免“客户端 body 带字段但
	// header 忘记带 beta token”的客户端 bug 在透传场景下让上游 400。
	clientBeta := ""
	if c != nil && c.Request != nil {
		clientBeta = getHeaderRaw(c.Request.Header, "anthropic-beta")
	}
	// 账号覆写了 anthropic-beta 时，覆写值即最终上游值：净化以覆写值为准
	if beta, ok := account.HeaderOverrideValue("anthropic-beta"); ok {
		clientBeta = beta
	}
	if sanitized, changed := sanitizeAnthropicBodyForBetaTokens(body, clientBeta); changed {
		body = sanitized
	}

	// Ollama Cloud DeepSeek 出站 max_tokens clamp：判定与上方 targetURL 的
	// base 取值同源，详见 helper 注释。
	body = clampOllamaCloudAnthropicMessagesMaxTokens(account, baseURL, body)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(body))
	if err != nil {
		return nil, nil, err
	}

	if c != nil && c.Request != nil {
		for key, values := range c.Request.Header {
			lowerKey := strings.ToLower(strings.TrimSpace(key))
			if !allowedHeaders[lowerKey] {
				continue
			}
			wireKey := resolveWireCasing(key)
			for _, v := range values {
				addHeaderRaw(req.Header, wireKey, v)
			}
		}
	}

	// 覆盖入站鉴权残留，并注入上游认证
	req.Header.Del("authorization")
	req.Header.Del("x-api-key")
	req.Header.Del("x-goog-api-key")
	req.Header.Del("cookie")
	// Ollama Cloud Anthropic 兼容端点按实际 base_url 强制 Bearer（同上方
	// targetURL 的 base 取值），其余保持 extra/default 行为。
	setAnthropicAPIKeyAuthHeader(req.Header, account, token, baseURL)

	if getHeaderRaw(req.Header, "content-type") == "" {
		setHeaderRaw(req.Header, "content-type", "application/json")
	}
	if getHeaderRaw(req.Header, "anthropic-version") == "" {
		setHeaderRaw(req.Header, "anthropic-version", "2023-06-01")
	}

	// 旧版账号级自定义请求头（晚于默认/透传头；header_overrides 仍可最终覆盖）
	applyAccountCustomHeaders(req, account)
	// 账号级请求头覆写（最终生效，覆盖上面所有来源的同名头）
	account.ApplyHeaderOverrides(req.Header)
	filterSonnet55ToolsetBetaHeader(req.Header, body, gjson.GetBytes(body, "model").String())

	s.recordUpstreamUserAgent(ctx, account, req)
	return req, body, nil
}

func (s *GatewayService) handleStreamingResponseAnthropicAPIKeyPassthrough(
	ctx context.Context,
	resp *http.Response,
	c *gin.Context,
	account *Account,
	startTime time.Time,
	model string,
) (*streamingResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	bodyOwnedByScanner := false
	defer func() {
		if !bodyOwnedByScanner && resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
	}()

	observer := upstreamResponseModelObserverFromContext(c)
	if observer == nil {
		observer = beginUpstreamResponseModelObservation(c)
	}
	if s.rateLimitService != nil {
		s.rateLimitService.UpdateSessionWindow(ctx, account, resp.Header)
	}

	// Leave failed attempts' headers out of the next account's response.
	writeStreamHeaders := sync.OnceFunc(func() {
		writeAnthropicPassthroughResponseHeaders(c.Writer.Header(), resp.Header, s.responseHeaderFilter)

		contentType := strings.TrimSpace(resp.Header.Get("Content-Type"))
		if contentType == "" {
			contentType = "text/event-stream"
		}
		c.Header("Content-Type", contentType)
		if c.Writer.Header().Get("Cache-Control") == "" {
			c.Header("Cache-Control", "no-cache")
		}
		if c.Writer.Header().Get("Connection") == "" {
			c.Header("Connection", "keep-alive")
		}
		c.Header("X-Accel-Buffering", "no")
		if v := resp.Header.Get("x-request-id"); v != "" {
			c.Header("x-request-id", v)
		}

	})

	w := c.Writer
	flusher, ok := w.(http.Flusher)
	if !ok {
		return nil, errors.New("streaming not supported")
	}

	usage := &ClaudeUsage{}
	var firstTokenMs *int
	clientDisconnected := false
	semanticOutput := false
	providerPayloadObserved := false
	terminalObserved := false

	stagedOutput := newDefaultOpenAIFirstOutputStage()
	defer func() { _ = stagedOutput.Close() }()
	stageCommitted := false
	pendingEventOutput := newDefaultOpenAIFirstOutputStage()
	defer func() { _ = pendingEventOutput.Close() }()

	readActivity := newProviderBodyReadActivity(resp.Body)
	scanner := bufio.NewScanner(readActivity)
	maxLineSize := defaultMaxLineSize
	if s.cfg != nil && s.cfg.Gateway.MaxLineSize > 0 {
		maxLineSize = s.cfg.Gateway.MaxLineSize
	}
	scanBuf := getSSEScannerBuf64K()
	scanner.Buffer(scanBuf[:0], maxLineSize)
	scanner.Split(newBoundedSSESplit(s.cfg, maxLineSize, boundedStreamScanLines(openAIFirstOutputStageMaxBytes, errStreamScannerTokenLimit)))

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
	go func(scanBuf *sseScannerBuf64K) {
		defer close(scanDone)
		defer putSSEScannerBuf64K(scanBuf)
		defer close(events)
		for scanner.Scan() {
			line := scanner.Text()
			if !sendEvent(scanEvent{line: line}) {
				return
			}
		}
		if err := scanner.Err(); err != nil {
			_ = sendEvent(scanEvent{err: err})
		}
	}(scanBuf)
	bodyOwnedByScanner = true
	providerScanFinished := false
	defer func() {
		if !providerScanFinished {
			drainCaptureScannerOnParserFailure(ctx, resp, events, scanDone, &readActivity.lastRead, 0, func(ev scanEvent) { queueBudget.release(len(ev.line)) }, func() {
				close(done)
			})
			return
		}
		close(done)
		// Closing the owned body is the only way to interrupt Scanner.Read. Join
		// before returning so a canceled/overflowed attempt cannot leak into the
		// next account; the outer caller has transferred close ownership here.
		closeCaptureResponseAndJoinScanner(resp, scanDone)
	}()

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

	keepaliveInterval := time.Duration(0)
	if s.cfg != nil && s.cfg.Gateway.StreamKeepaliveInterval > 0 {
		keepaliveInterval = time.Duration(s.cfg.Gateway.StreamKeepaliveInterval) * time.Second
	}
	var keepaliveTimer *time.Timer
	if keepaliveInterval > 0 {
		keepaliveTimer = time.NewTimer(keepaliveInterval)
		defer keepaliveTimer.Stop()
	}
	var keepaliveCh <-chan time.Time
	if keepaliveTimer != nil {
		keepaliveCh = keepaliveTimer.C
	}
	lastDataAt := time.Now()
	resetKeepaliveTimer := func() {
		if keepaliveTimer == nil {
			return
		}
		if !keepaliveTimer.Stop() {
			select {
			case <-keepaliveTimer.C:
			default:
			}
		}
		keepaliveTimer.Reset(keepaliveInterval)
	}

	streamResult := func() *streamingResult {
		return &streamingResult{
			usage:            usage,
			firstTokenMs:     firstTokenMs,
			clientDisconnect: clientDisconnected,
			semanticOutput:   semanticOutput,
			responseComplete: terminalObserved,
		}
	}
	preOutputFailover := func(message string, retryable bool, responseBody []byte) error {
		if len(responseBody) == 0 {
			responseBody, _ = json.Marshal(map[string]any{
				"type": "error",
				"error": map[string]string{
					"type":    "upstream_disconnected",
					"message": message,
				},
			})
		}
		failure := newIncompleteProviderStreamFailover(resp, message)
		failure.ResponseBody = responseBody
		failure.RetryableOnSameAccount = retryable
		return failure
	}
	transformLine := func(line string) string {
		restored := string(reverseToolNamesIfPresent(c, []byte(line)))
		return stripSub2apiInternalUsageFields(restored)
	}
	commitStageDelivery := func(stage *openAIFirstOutputStage, dst io.Writer, scope string) (int64, error) {
		delivered, commitErr := stage.CommitTo(dst)
		deliveryErr, cleanupErr := splitOpenAIFirstOutputCommitError(commitErr)
		if cleanupErr != nil {
			logger.LegacyPrintf("service.gateway", "[Anthropic passthrough] %s staging cleanup failed after commit: account=%d error=%v", scope, account.ID, cleanupErr)
		}
		return delivered, deliveryErr
	}
	commitStage := func() {
		if stageCommitted {
			return
		}
		stageCommitted = true
		if clientDisconnected {
			return
		}
		writeStreamHeaders()
		if _, err := commitStageDelivery(stagedOutput, w, "first-output"); err != nil {
			clientDisconnected = true
			logger.LegacyPrintf("service.gateway", "[Anthropic passthrough] Client disconnected while committing staged output, continue draining upstream for usage: account=%d error=%v", account.ID, err)
		}
	}

	var ctxDone <-chan struct{}
	if ctx != nil {
		ctxDone = ctx.Done()
	}
	inPartialEvent := false
	pendingEventName := ""
	var pendingData strings.Builder
	pendingIsError := func() bool {
		return strings.EqualFold(pendingEventName, "error") || gjson.Get(pendingData.String(), "type").String() == "error"
	}
	var preambleBytes int64
	pendingEventBytes := 0
	takePendingEvent := func() *openAIFirstOutputStage {
		stage := pendingEventOutput
		pendingEventOutput = newDefaultOpenAIFirstOutputStage()
		pendingData.Reset()
		pendingEventName = ""
		pendingEventBytes = 0
		inPartialEvent = false
		return stage
	}
	discardPendingEvent := func() error {
		return takePendingEvent().Close()
	}
	processPendingEvent := func(finalizeAtCleanEOF bool) error {
		data := pendingData.String()
		isError := pendingIsError()
		eventName := pendingEventName
		if finalizeAtCleanEOF {
			if _, err := pendingEventOutput.WriteString("\n"); err != nil {
				return fmt.Errorf("finalize Anthropic passthrough event: %w", err)
			}
		}
		eventStage := takePendingEvent()

		if isError {
			raw := []byte(data)
			status := anthropicPassthroughStreamErrorStatus(raw)
			retryable := s.shouldFailoverUpstreamError(status)
			policy := retryable || status == http.StatusPaymentRequired
			disabled := s.applyAnthropicPassthroughStreamErrorSideEffects(ctx, c, account, status, raw, model, policy)
			if policy {
				s.recordAnthropicPassthroughStreamErrorOps(c, account, resp, status, raw)
			}
			if !stageCommitted && !semanticOutput && retryable {
				failure := newIncompleteProviderStreamFailover(resp, "Anthropic upstream SSE error")
				failure.StatusCode = status
				failure.ResponseBody = raw
				failure.RetryableOnSameAccount = !disabled && account != nil && account.IsPoolMode() && account.IsPoolModeRetryableStatus(status)
				return errors.Join(failure, eventStage.Close())
			}
			eventErr := &sseStreamErrorEventError{RawData: data}

			if clientDisconnected {
				return errors.Join(eventErr, eventStage.Close())
			}
			writeStreamHeaders()
			expected := eventStage.Buffered()
			delivered, deliverErr := eventStage.CommitTo(w)
			if delivered == expected {
				flusher.Flush()
				lastDataAt = time.Now()
				resetKeepaliveTimer()
				MarkResponseCommitted(c)
			} else if deliverErr != nil {
				clientDisconnected = true
			}
			return errors.Join(eventErr, deliverErr)
		}

		if data != "" {
			if data != "[DONE]" && gjson.Valid(data) {
				if gjson.Get(data, "type").String() == "message_start" {
					providerPayloadObserved = true
				}
			}
			observer.ObserveAnthropic([]byte(data))
			s.parseSSEUsagePassthrough(data, usage)
		}

		// Count discarded pings and comments against the same aggregate budget
		// as buffered events. A busy but silent upstream must not wait forever.
		if !semanticOutput && !stageCommitted {
			if eventStage.Buffered() > openAIFirstOutputStageMaxBytes-preambleBytes {
				return errors.Join(fmt.Errorf("anthropic SSE preamble exceeded %d bytes", openAIFirstOutputStageMaxBytes), eventStage.Close())
			}
			preambleBytes += eventStage.Buffered()
		}

		// Ignore transport-only preludes until the first provider message.
		if !providerPayloadObserved && !semanticOutput && !stageCommitted &&
			((eventName == "" && data == "") || gjson.Get(data, "type").String() == "ping" || (eventName == "ping" && data == "")) {
			return eventStage.Close()
		}

		eventHasSemanticOutput := anthropicSSEEventHasSemanticOutput(data)
		terminal := anthropicStreamEventIsTerminal(eventName, data)
		if terminal {
			terminalObserved = true
		}
		wasSemanticOutput := semanticOutput
		if !wasSemanticOutput {
			if _, err := commitStageDelivery(eventStage, stagedOutput, "event"); err != nil {
				return fmt.Errorf("stage complete Anthropic passthrough event: %w", err)
			}
		} else if clientDisconnected {
			if err := eventStage.Close(); err != nil {
				return fmt.Errorf("discard Anthropic passthrough event after disconnect: %w", err)
			}
		} else {
			if _, err := commitStageDelivery(eventStage, w, "event"); err != nil {
				clientDisconnected = true
				logger.LegacyPrintf("service.gateway", "[Anthropic passthrough] Client disconnected while committing complete event, continue draining upstream for usage: account=%d error=%v", account.ID, err)
			}
		}
		if eventHasSemanticOutput && !semanticOutput {
			semanticOutput = true
			if firstTokenMs == nil {
				ms := int(time.Since(startTime).Milliseconds())
				firstTokenMs = &ms
			}
		}
		if eventHasSemanticOutput || (terminal && providerPayloadObserved) {
			commitStage()
		}
		if (wasSemanticOutput || eventHasSemanticOutput || (terminal && providerPayloadObserved)) && !clientDisconnected {
			flusher.Flush()
			lastDataAt = time.Now()
			resetKeepaliveTimer()
		}
		return nil
	}
	handlePendingEventError := func(eventErr error) (*streamingResult, error) {
		var failure *UpstreamFailoverError
		if errors.As(eventErr, &failure) {
			return nil, eventErr
		}
		var sseErr *sseStreamErrorEventError
		if errors.As(eventErr, &sseErr) {
			return streamResult(), eventErr
		}
		if !stageCommitted && !semanticOutput {
			return nil, preOutputFailover("upstream returned an SSE error before semantic output", true, nil)
		}
		return streamResult(), eventErr
	}

	for {
		select {
		case ev, ok := <-events:
			if ok {
				queueBudget.release(len(ev.line))
			}
			if !ok {
				providerScanFinished = true
				// A clean EOF may complete a recognized terminal/error event when the
				// provider omitted the optional trailing blank line. Any other observed
				// provider event is a malformed tail: discard its downstream staging,
				// but preserve the attempt as failover/partial instead of silently
				// laundering it through an earlier message_stop.
				if inPartialEvent {
					finalizeAtEOF := anthropicStreamEventIsTerminal(pendingEventName, pendingData.String()) || (pendingIsError() && pendingData.Len() > 0)
					if finalizeAtEOF {
						if eventErr := processPendingEvent(true); eventErr != nil {
							return handlePendingEventError(eventErr)
						}
					} else {
						_ = discardPendingEvent()
					}
				}
				if !terminalObserved && !semanticOutput && !providerPayloadObserved && !usage.hasObservedTokens() && !clientDisconnected {
					raw := []byte(anthropicEmptyStreamErrorJSON)
					s.applyAnthropicPassthroughStreamTempUnsched(ctx, c, account, http.StatusBadGateway, raw, model)
					s.recordAnthropicPassthroughStreamErrorOps(c, account, resp, http.StatusBadGateway, raw)
					return nil, preOutputFailover("upstream stream ended without a response", false, raw)
				}
				return streamResult(), nil
			}
			if ev.err != nil {
				if inPartialEvent && pendingIsError() && gjson.Valid(pendingData.String()) {
					if eventErr := processPendingEvent(true); eventErr != nil {
						return handlePendingEventError(eventErr)
					}
				}
				cleanupErr := discardPendingEvent()
				if !stageCommitted && !semanticOutput {
					return nil, errors.Join(
						preOutputFailover("upstream stream disconnected: "+sanitizeStreamError(ev.err), true, nil),
						cleanupErr,
					)
				}
				if errors.Is(ev.err, context.Canceled) || errors.Is(ev.err, context.DeadlineExceeded) {
					return streamResult(), errors.Join(fmt.Errorf("stream usage incomplete: %w", ev.err), cleanupErr)
				}
				if errors.Is(ev.err, errStreamScannerTokenLimit) {
					logger.LegacyPrintf("service.gateway", "[Anthropic passthrough] SSE line exceeded bounded staging limit: account=%d max_size=%d error=%v", account.ID, openAIFirstOutputStageMaxBytes, ev.err)
					return streamResult(), errors.Join(ev.err, cleanupErr)
				}
				if errors.Is(ev.err, bufio.ErrTooLong) {
					logger.LegacyPrintf("service.gateway", "[Anthropic passthrough] SSE line too long: account=%d max_size=%d error=%v", account.ID, maxLineSize, ev.err)
					return streamResult(), errors.Join(ev.err, cleanupErr)
				}
				if clientDisconnected {
					return streamResult(), errors.Join(fmt.Errorf("stream usage incomplete after disconnect: %w", ev.err), cleanupErr)
				}
				return streamResult(), errors.Join(fmt.Errorf("stream read error: %w", ev.err), cleanupErr)
			}

			line := ev.line
			trimmed := strings.TrimSpace(line)
			if trimmed != "" {
				lineBytes := len(line) + 1
				if lineBytes > openAIFirstOutputStageMaxBytes-pendingEventBytes {
					limitErr := fmt.Errorf("anthropic SSE event exceeded %d bytes", openAIFirstOutputStageMaxBytes)
					cleanupErr := discardPendingEvent()
					if !semanticOutput {
						return nil, errors.Join(preOutputFailover(limitErr.Error(), true, nil), cleanupErr)
					}
					return streamResult(), errors.Join(limitErr, cleanupErr)
				}
				pendingEventBytes += lineBytes
			}

			outputLine := transformLine(line)
			if _, err := pendingEventOutput.WriteString(outputLine + "\n"); err != nil {
				cleanupErr := discardPendingEvent()
				if !semanticOutput {
					return nil, errors.Join(preOutputFailover(sanitizeStreamError(err), true, nil), cleanupErr)
				}
				return streamResult(), errors.Join(err, cleanupErr)
			}

			if trimmed != "" {
				if strings.HasPrefix(strings.TrimSpace(outputLine), "event:") {
					pendingEventName = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(outputLine), "event:"))
				}
				if data, ok := extractAnthropicSSEDataLine(outputLine); ok {
					if pendingData.Len() > 0 {
						_ = pendingData.WriteByte('\n')
					}
					_, _ = pendingData.WriteString(strings.TrimSpace(data))
				}
				inPartialEvent = true
				continue
			}

			if eventErr := processPendingEvent(false); eventErr != nil {
				return handlePendingEventError(eventErr)
			}

		case <-ctxDone:
			cancelErr := ctx.Err()
			if cancelErr == nil {
				cancelErr = context.Canceled
			}
			cleanupErr := discardPendingEvent()
			clientDisconnected = true
			if !semanticOutput && !captureAttemptUsableForRequest(c) {
				return nil, errors.Join(
					preOutputFailover("upstream stream canceled: "+sanitizeStreamError(cancelErr), false, nil),
					cleanupErr,
				)
			}
			return streamResult(), errors.Join(fmt.Errorf("stream usage incomplete: %w", cancelErr), cleanupErr)

		case <-intervalCh:
			lastRead := readActivity.LastReadTime()
			if time.Since(lastRead) < streamInterval {
				continue
			}
			logger.LegacyPrintf("service.gateway", "[Anthropic passthrough] Stream data interval timeout: account=%d model=%s interval=%s", account.ID, model, streamInterval)
			if s.rateLimitService != nil {
				s.rateLimitService.HandleStreamTimeout(ctx, account, model)
			}
			cleanupErr := discardPendingEvent()
			if !semanticOutput {
				return nil, errors.Join(
					preOutputFailover(fmt.Sprintf("upstream stream idle for %s", streamInterval), true, nil),
					cleanupErr,
				)
			}
			if clientDisconnected {
				return streamResult(), errors.Join(errors.New("stream usage incomplete after timeout"), cleanupErr)
			}
			return streamResult(), errors.Join(errors.New("stream data interval timeout"), cleanupErr)

		case <-keepaliveCh:
			if clientDisconnected {
				continue
			}
			if !semanticOutput {
				resetKeepaliveTimer()
				continue
			}
			if inPartialEvent {
				resetKeepaliveTimer()
				continue
			}
			if time.Since(lastDataAt) < keepaliveInterval {
				resetKeepaliveTimer()
				continue
			}
			if _, err := fmt.Fprint(w, "event: ping\ndata: {\"type\": \"ping\"}\n\n"); err != nil {
				clientDisconnected = true
				logger.LegacyPrintf("service.gateway", "[Anthropic passthrough] Client disconnected during keepalive ping, continue draining upstream for usage: account=%d", account.ID)
				continue
			}
			flusher.Flush()
			lastDataAt = time.Now()
			resetKeepaliveTimer()
		}
	}
}

const anthropicEmptyStreamErrorJSON = `{"type":"error","error":{"type":"upstream_error","message":"Upstream stream ended without a response"}}`

var anthropicStreamErrorStatusPaths = []string{
	"error.status_code",
	"error.status",
	"status_code",
	"status",
}

// anthropicPassthroughStreamErrorStatus 从 Anthropic 带内 SSE error JSON 提取语义 HTTP 状态码：
// 优先使用载荷显式携带的 4xx/5xx 状态码，否则按 error.type / error.code 归类，默认 502。
func anthropicPassthroughStreamErrorStatus(payload []byte) int {
	if len(payload) > 0 {
		for _, path := range anthropicStreamErrorStatusPaths {
			if status := int(gjson.GetBytes(payload, path).Int()); status >= 400 && status <= 599 {
				return status
			}
		}
		errType := strings.ToLower(strings.TrimSpace(gjson.GetBytes(payload, "error.type").String()))
		errCode := strings.ToLower(strings.TrimSpace(gjson.GetBytes(payload, "error.code").String()))
		switch errType {
		case "overloaded_error":
			return 529
		case "rate_limit_error":
			return http.StatusTooManyRequests
		case "authentication_error":
			return http.StatusUnauthorized
		case "permission_error":
			return http.StatusForbidden
		case "billing_error":
			return http.StatusPaymentRequired
		case "not_found_error":
			return http.StatusNotFound
		case "request_too_large":
			return http.StatusRequestEntityTooLarge
		case "invalid_request_error":
			return http.StatusBadRequest
		}
		switch errCode {
		case "gateway_concurrency_limit", "rate_limit_exceeded":
			return http.StatusTooManyRequests
		case "overloaded", "overloaded_error":
			return 529
		}
	}
	return http.StatusBadGateway
}

func anthropicPassthroughAccountStateContext(ctx context.Context, c *gin.Context) (context.Context, context.CancelFunc) {
	baseCtx := ctx
	if baseCtx == nil && c != nil && c.Request != nil {
		baseCtx = c.Request.Context()
	}
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	return context.WithTimeout(context.WithoutCancel(baseCtx), 5*time.Second)
}

// applyAnthropicPassthroughStreamErrorSideEffects 对带内 SSE 错误执行账号侧错误策略：
// 满足 failover 条件的状态码走 HandleUpstreamError（兼容池模式下的临时不可调度规则及模型级作用域），
// 其余状态码仅评估显式配置的临时不可调度规则。
func (s *GatewayService) applyAnthropicPassthroughStreamErrorSideEffects(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	statusCode int,
	payload []byte,
	model string,
	allowAccountPolicy bool,
) bool {
	if s == nil || s.rateLimitService == nil || s.rateLimitService.accountRepo == nil || account == nil {
		return false
	}
	if !allowAccountPolicy {
		return s.applyAnthropicPassthroughStreamTempUnsched(ctx, c, account, statusCode, payload, model)
	}
	stateCtx, cancel := anthropicPassthroughAccountStateContext(ctx, c)
	defer cancel()
	// 传入空响应头，避免将外层 HTTP 200 的正常头当作错误限流头解析。
	return s.rateLimitService.HandleUpstreamError(stateCtx, account, statusCode, http.Header{}, payload, model)
}

// applyAnthropicPassthroughStreamTempUnsched 仅评估账号显式配置的临时不可调度规则，
// 遵循 ShouldHandleErrorCode 与 tempUnschedRulesApply 门控，不触发默认永久停用。
func (s *GatewayService) applyAnthropicPassthroughStreamTempUnsched(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	statusCode int,
	payload []byte,
	model string,
) bool {
	if s == nil || s.rateLimitService == nil || s.rateLimitService.accountRepo == nil || account == nil || !account.IsTempUnschedulableEnabled() {
		return false
	}
	if !account.ShouldHandleErrorCode(statusCode) || !tempUnschedRulesApply(account, statusCode, payload, model) {
		return false
	}
	stateCtx, cancel := anthropicPassthroughAccountStateContext(ctx, c)
	defer cancel()
	stateCtx = withTempUnschedulableModel(stateCtx, []string{model})
	return s.rateLimitService.tryTempUnschedulable(stateCtx, account, statusCode, payload, model)
}

func (s *GatewayService) recordAnthropicPassthroughStreamErrorOps(
	c *gin.Context,
	account *Account,
	resp *http.Response,
	semanticStatus int,
	rawBody []byte,
) {
	upstreamMsg := sanitizeUpstreamErrorMessage(strings.TrimSpace(extractUpstreamErrorMessage(rawBody)))
	upstreamDetail := ""
	if s != nil && s.cfg != nil && s.cfg.Gateway.LogUpstreamErrorBody {
		maxBytes := s.cfg.Gateway.LogUpstreamErrorBodyMaxBytes
		if maxBytes <= 0 {
			maxBytes = 2048
		}
		upstreamDetail = truncateString(string(rawBody), maxBytes)
	}
	reqID := ""
	if resp != nil {
		reqID = resp.Header.Get("x-request-id")
	}
	var accountID int64
	var accountName, platform string
	if account != nil {
		accountID = account.ID
		accountName = account.Name
		platform = account.Platform
	}
	appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
		ProxyID:            opsUpstreamProxyID(account),
		ProxyName:          opsUpstreamProxyName(account),
		Platform:           platform,
		AccountID:          accountID,
		AccountName:        accountName,
		UpstreamStatusCode: semanticStatus,
		UpstreamRequestID:  reqID,
		Passthrough:        true,
		Kind:               "stream_error",
		Message:            upstreamMsg,
		Detail:             upstreamDetail,
	})
}

func extractAnthropicSSEDataLine(line string) (string, bool) {
	if !strings.HasPrefix(line, "data:") {
		return "", false
	}
	start := len("data:")
	for start < len(line) {
		if line[start] != ' ' && line[start] != '\t' {
			break
		}
		start++
	}
	return line[start:], true
}

func stripSub2apiInternalUsageFields(line string) string {
	if !strings.Contains(line, "_sub2api_kiro_credits") {
		return line
	}
	data, ok := extractAnthropicSSEDataLine(line)
	if !ok {
		return line
	}
	cleaned, err := sjson.Delete(data, "usage._sub2api_kiro_credits")
	if err != nil {
		return line
	}
	return line[:len(line)-len(data)] + cleaned
}

func (s *GatewayService) parseSSEUsagePassthrough(data string, usage *ClaudeUsage) {
	if usage == nil || data == "" || data == "[DONE]" {
		return
	}

	parsed := gjson.Parse(data)
	switch parsed.Get("type").String() {
	case "message_start":
		msgUsage := parsed.Get("message.usage")
		if msgUsage.Exists() {
			usage.InputTokens = int(msgUsage.Get("input_tokens").Int())
			// 与通用解析一致：保留 message_start 已上报的输出用量，message_delta 的累计值随后覆盖。
			if v := msgUsage.Get("output_tokens").Int(); v > 0 {
				usage.OutputTokens = int(v)
			}

			mergeRawAnthropicCacheCreationUsage(msgUsage, usage)
		}
	case "message_delta":
		deltaUsage := parsed.Get("usage")
		if deltaUsage.Exists() {
			if v := deltaUsage.Get("input_tokens").Int(); v > 0 {
				usage.InputTokens = int(v)
			}
			if v := deltaUsage.Get("output_tokens").Int(); v > 0 {
				usage.OutputTokens = int(v)
			}
			mergeRawAnthropicCacheCreationUsage(deltaUsage, usage)
		}
	default:
		usageNode := parsed.Get("usage")
		if !usageNode.Exists() || usageNode.Type == gjson.Null {
			usageNode = parsed.Get("message.usage")
		}
		mergeRawAnthropicCacheCreationUsage(usageNode, usage)
	}

	// Kimi's Anthropic-compatible stream uses input_tokens with two meanings:
	// message_start reports total prompt input, while message_delta reports only
	// uncached input. prompt_tokens remains the total in both events. Normalize
	// to ClaudeUsage's mutually-exclusive buckets so downstream billing does not
	// subtract cache tokens from an already-uncached value.
	usageNode := parsed.Get("usage")
	if parsed.Get("type").String() == "message_start" {
		usageNode = parsed.Get("message.usage")
	}
	if !usageNode.Exists() || usageNode.Type == gjson.Null {
		usageNode = parsed.Get("message.usage")
	}
	for _, path := range []string{"cache_read_input_tokens", "cached_tokens", "prompt_tokens_details.cached_tokens", "prompt_cache_hit_tokens"} {
		if value := usageNode.Get(path); value.Exists() && value.Type != gjson.Null {
			if tokens := int(value.Int()); tokens > 0 {
				usage.CacheReadInputTokens = tokens
				break
			}
		}
	}
	normalizeAnthropicCompatiblePromptUsage(usageNode, usage)
}

// normalizeAnthropicCompatiblePromptUsage converts provider-native OpenAI-style
// prompt/cache fields into Claude's mutually-exclusive usage buckets. Native
// Anthropic responses do not expose these aliases and are left alone.
func normalizeAnthropicCompatiblePromptUsage(usageNode gjson.Result, usage *ClaudeUsage) bool {
	if usage == nil || !usageNode.Exists() {
		return false
	}
	promptTokens := usageNode.Get("prompt_tokens")
	promptCacheHitTokens := usageNode.Get("prompt_cache_hit_tokens")
	promptCacheMissTokens := usageNode.Get("prompt_cache_miss_tokens")
	if (!promptTokens.Exists() || promptTokens.Int() <= 0) &&
		!promptCacheHitTokens.Exists() && !promptCacheMissTokens.Exists() && !usage.promptTotalPresent {
		return false
	}

	cacheReadTokens := usage.CacheReadInputTokens
	for _, path := range []string{"cache_read_input_tokens", "cached_tokens", "prompt_tokens_details.cached_tokens", "prompt_cache_hit_tokens"} {
		if value := usageNode.Get(path); value.Exists() && value.Type != gjson.Null {
			cacheReadTokens = max(int(value.Int()), 0)
			if cacheReadTokens > 0 {
				break
			}
		}
	}

	mergeRawAnthropicCacheCreationUsage(usageNode, usage)
	if cacheReadTokens > 0 || usage.CacheReadInputTokens <= 0 {
		usage.CacheReadInputTokens = cacheReadTokens
	}
	var cacheMissTokens *int
	if promptCacheMissTokens.Exists() && promptCacheMissTokens.Type != gjson.Null {
		value := int(promptCacheMissTokens.Int())
		cacheMissTokens = &value
	}
	normalizeAnthropicPromptTotal(usage, int(promptTokens.Int()), cacheMissTokens)
	return true
}

// parseSSEUsagePassthrough is the upstream package-level entry point used by
// Bedrock and native Anthropic compatibility paths. The local method remains
// for capture-aware callers.
func parseSSEUsagePassthrough(data string, usage *ClaudeUsage) {
	(&GatewayService{}).parseSSEUsagePassthrough(data, usage)
}

// invalidNonStreamingJSONFailoverError is the upstream shared helper. Keep the
// local capture metadata on the returned error without imposing extra payload
// validation.
func invalidNonStreamingJSONFailoverError(
	ctx context.Context,
	rateLimitService *RateLimitService,
	resp *http.Response,
	account *Account,
	body []byte,
	parseErr error,
	requestedModel ...string,
) error {
	const statusCode = http.StatusBadGateway
	accountID := int64(0)
	accountName := ""
	retryableOnSameAccount := false
	if account != nil {
		accountID = account.ID
		accountName = account.Name
		retryableOnSameAccount = account.IsPoolMode() && account.IsPoolModeRetryableStatus(statusCode)
	}
	logger.LegacyPrintf("service.gateway", "Account %d(%s): upstream returned non-JSON 2xx response, attempting failover: status=%d request_id=%s error=%v", accountID, accountName, resp.StatusCode, resp.Header.Get("x-request-id"), parseErr)
	if rateLimitService != nil && account != nil {
		if len(requestedModel) > 0 {
			rateLimitService.HandleUpstreamError(ctx, account, statusCode, resp.Header, body, requestedModel[0])
		} else {
			rateLimitService.HandleUpstreamError(ctx, account, statusCode, resp.Header, body)
		}
	}
	return &UpstreamFailoverError{
		StatusCode:              statusCode,
		ResponseBody:            body,
		RequestHeaders:          captureRequestHeadersFromResponse(resp),
		ResponseHeaders:         resp.Header.Clone(),
		UpstreamEndpoint:        captureEndpointFromResponse(resp),
		HasUpstreamHTTPResponse: true,
		RetryableOnSameAccount:  retryableOnSameAccount,
	}
}

func parseClaudeUsageFromResponseBody(body []byte) *ClaudeUsage {
	usage := &ClaudeUsage{}
	if len(body) == 0 {
		return usage
	}

	parsed := gjson.ParseBytes(body)
	usageNode := parsed.Get("usage")
	if !usageNode.Exists() {
		return usage
	}

	usage.InputTokens = int(usageNode.Get("input_tokens").Int())
	usage.OutputTokens = int(usageNode.Get("output_tokens").Int())
	usage.CacheReadInputTokens = int(usageNode.Get("cache_read_input_tokens").Int())

	mergeRawAnthropicCacheCreationUsage(usageNode, usage)
	if usage.CacheReadInputTokens == 0 {
		if cached := usageNode.Get("cached_tokens").Int(); cached > 0 {
			usage.CacheReadInputTokens = int(cached)
		}
	}
	normalizeAnthropicCompatiblePromptUsage(usageNode, usage)
	return usage
}

func (s *GatewayService) handleNonStreamingResponseAnthropicAPIKeyPassthrough(
	ctx context.Context,
	resp *http.Response,
	c *gin.Context,
	account *Account,
) (*ClaudeUsage, error) {
	if s.rateLimitService != nil {
		s.rateLimitService.UpdateSessionWindow(ctx, account, resp.Header)
	}

	body, err := ReadUpstreamResponseBody(resp.Body, s.cfg, c, nil)
	if err != nil {
		return nil, errors.Join(newInvalidProviderResponseFailover(resp, "failed to read Anthropic passthrough response"), err)
	}
	observer := upstreamResponseModelObserverFromContext(c)
	if observer == nil {
		observer = beginUpstreamResponseModelObservation(c)
	}
	observer.ObserveAnthropic(body)

	usage := parseClaudeUsageFromResponseBody(body)
	if IsForceCacheBilling(ctx) && usage.InputTokens > 0 {
		body, err = classifyAnthropicResponseInputAsCacheRead(body, usage)
		if err != nil {
			return nil, err
		}
	}

	writeAnthropicPassthroughResponseHeaders(c.Writer.Header(), resp.Header, s.responseHeaderFilter)
	contentType := strings.TrimSpace(resp.Header.Get("Content-Type"))
	if contentType == "" {
		contentType = "application/json"
	}
	body = reverseToolNamesIfPresent(c, body)
	c.Data(resp.StatusCode, contentType, body)
	return usage, nil
}

func classifyAnthropicResponseInputAsCacheRead(body []byte, usage *ClaudeUsage) ([]byte, error) {
	classified, err := sjson.SetBytes(body, "usage.input_tokens", 0)
	if err != nil {
		return nil, fmt.Errorf("classify forced cache billing input tokens: %w", err)
	}
	classified, err = sjson.SetBytes(classified, "usage.cache_read_input_tokens", usage.CacheReadInputTokens+usage.InputTokens)
	if err != nil {
		return nil, fmt.Errorf("classify forced cache billing cache read tokens: %w", err)
	}
	return classified, nil
}

func writeAnthropicPassthroughResponseHeaders(dst http.Header, src http.Header, filter *responseheaders.CompiledHeaderFilter) {
	if dst == nil || src == nil {
		return
	}
	if filter != nil {
		responseheaders.WriteFilteredHeaders(dst, src, filter)
		return
	}
	if v := strings.TrimSpace(src.Get("Content-Type")); v != "" {
		dst.Set("Content-Type", v)
	}
	if v := strings.TrimSpace(src.Get("x-request-id")); v != "" {
		dst.Set("x-request-id", v)
	}
}
