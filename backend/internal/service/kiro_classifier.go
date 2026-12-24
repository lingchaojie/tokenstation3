package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	kiropkg "github.com/Wei-Shaw/sub2api/internal/pkg/kiro"
	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/google/uuid"
	"github.com/tidwall/gjson"
	"go.uber.org/zap"
)

const (
	kiroClassifierModel       = "permission-classifier"
	kiroClassifierMaxResponse = 256 << 10
)

type kiroClassifierReply struct {
	Text    string
	Credits float64
	Failure string
	Retry   bool
}

// Build the native two-turn classifier conversation directly. Main model
// mapping, system prompts, tools and prior conversation IDs must stay out.
func kiroClassifierPayload(profile, instructions, prompt string) ([]byte, error) {
	id := uuid.NewString()
	user := func(content string) kiropkg.KiroUserInputMessage {
		return kiropkg.KiroUserInputMessage{ModelID: kiroClassifierModel, Origin: "AI_EDITOR", Content: content}
	}
	system := user(instructions)
	var payload struct {
		ProfileArn string `json:"profileArn,omitempty"`
		State      struct {
			kiropkg.KiroConversationState
			RootID string `json:"rootConversationId"`
		} `json:"conversationState"`
	}
	payload.ProfileArn = profile
	payload.State.RootID = id
	payload.State.KiroConversationState = kiropkg.KiroConversationState{
		ConversationID: id, AgentTaskType: "vibe", ChatTriggerType: "MANUAL",
		History: []kiropkg.KiroHistoryMessage{
			{UserInputMessage: &system},
			{AssistantResponseMessage: &kiropkg.KiroAssistantResponseMessage{Content: "Understood."}},
		},
		CurrentMessage: kiropkg.KiroCurrentMessage{UserInputMessage: user(prompt)},
	}
	return json.Marshal(payload)
}

// callKiroClassifier makes one attempt. Only the classifier pool may retry or
// back off. Main request success, cooldown and account health are independent.
func (s *GatewayService) callKiroClassifier(ctx context.Context, account *Account, endpoint kiroEndpointConfig, instructions, prompt string) kiroClassifierReply {
	failed := kiroClassifierReply{Failure: "error"}
	if !isKiroDirectModeAccount(account) || ctx.Err() != nil || s.httpUpstream == nil {
		return failed
	}
	// Machine ID persistence and token refresh can update credentials. Keep
	// those writes off the scheduler snapshot and the in-flight main request.
	local := *account
	local.Credentials = cloneCredentials(account.Credentials)
	account = &local
	machineID := ensureKiroMachineIDPersisted(ctx, s.accountRepo, account)
	key := buildKiroAccountKey(account)
	if err := s.checkAndWaitKiroCooldown(ctx, key); err != nil {
		if asKiroCooldownFailoverError(err) != nil {
			return kiroClassifierReply{Failure: "rate_limit", Retry: true}
		}
		return kiroClassifierFailure(ctx, err, false)
	}
	token, _, err := s.GetAccessToken(ctx, account)
	if err != nil || strings.TrimSpace(token) == "" {
		return kiroClassifierFailure(ctx, err, false)
	}
	body, err := kiroClassifierPayload(kiroProfileArnForEndpoint(account, endpoint), instructions, prompt)
	if err != nil {
		return failed
	}
	req, err := newKiroJSONRequest(ctx, endpoint.URL, body, token, key, machineID, endpoint.AmzTarget, account)
	if err != nil {
		return failed
	}
	if err := s.checkKiroOveragePark(ctx, account); err != nil {
		return kiroClassifierFailure(ctx, err, true)
	}
	profile := s.tlsFPProfileService.ResolveTLSProfile(account)
	resp, err := s.httpUpstream.DoWithTLS(req, kiroProxyURL(account), account.ID, account.Concurrency, profile)
	if err != nil {
		return kiroClassifierFailure(ctx, err, true)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, kiroClassifierMaxResponse+1))
	if resp.StatusCode != http.StatusOK {
		return kiroClassifierHTTPFailure(resp.StatusCode, raw)
	}
	if account.GetBaseRPM() > 0 {
		if err := s.IncrementAccountRPM(ctx, account.ID); err != nil {
			logger.FromContext(ctx).Warn("kiro.classifier_rpm_increment_failed", zap.Int64("account_id", account.ID))
		}
	}
	if readErr != nil || len(raw) > kiroClassifierMaxResponse || ctx.Err() != nil {
		failed = kiroClassifierFailure(ctx, readErr, len(raw) == 0 && readErr != nil)
		// Partial verdicts are final failures, including a valid prefix
		// followed by a broken connection or a response over the byte cap.
		usage, _, _ := kiropkg.ReadEventStreamMetadata(bytes.NewReader(raw))
		failed.Credits = usage.KiroCredits
		return failed
	}
	text, credits, ok := kiropkg.ParseClassifierResponse(raw, kiroClassifierModel)
	if !ok {
		failed.Credits = credits
		return failed
	}
	return kiroClassifierReply{Text: text, Credits: credits}
}

func kiroClassifierFailure(ctx context.Context, err error, retry bool) kiroClassifierReply {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return kiroClassifierReply{Failure: "timeout", Retry: retry}
	}
	return kiroClassifierReply{Failure: "error", Retry: retry && ctx.Err() == nil && !errors.Is(err, context.Canceled)}
}

func kiroClassifierHTTPFailure(status int, body []byte) kiroClassifierReply {
	switch status {
	case http.StatusBadRequest:
		reason := strings.ToLower(gjson.GetBytes(body, "reason").Str)
		// A generic 400 mentioning the modelId field can be a schema
		// error. Only explicit unsupported-model errors merit backoff.
		lower := strings.ToLower(string(body))
		if reason == "invalid_model" || reason == "invalid_model_id" || strings.Contains(lower, "invalid model") ||
			strings.Contains(lower, "model not supported") || strings.Contains(lower, "unsupportedmodel") {
			return kiroClassifierReply{Failure: "invalid_model", Retry: true}
		}
	case http.StatusTooManyRequests:
		return kiroClassifierReply{Failure: "rate_limit", Retry: true}
	case http.StatusUnauthorized, http.StatusPaymentRequired, http.StatusForbidden:
		return kiroClassifierReply{Failure: "error", Retry: true}
	}
	return kiroClassifierReply{Failure: "error", Retry: status >= 500 && status < 600}
}
