package service

import (
	"context"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"go.uber.org/zap"
)

const (
	kiroClassifierStageAttempts  = 3
	kiroClassifierAttemptTimeout = 6 * time.Second
)

func (s *GatewayService) runKiroClassifier(ctx context.Context, primary *Account, parsed *ParsedRequest, primaryURL string, stage int, instructions, prompt string) kiroClassifierReply {
	return s.runKiroClassifierStage(ctx, primary, parsed, primaryURL, stage,
		func(ctx context.Context, a *Account, endpoint kiroEndpointConfig) kiroClassifierReply {
			return s.callKiroClassifier(ctx, a, endpoint, instructions, prompt)
		})
}

type kiroClassifierCall func(context.Context, *Account, kiroEndpointConfig) kiroClassifierReply

// The main request already holds its slot. Never enter regular selection here:
// sticky reassignment and pool recovery would affect subsequent main requests.
func (s *GatewayService) runKiroClassifierStage(ctx context.Context, primary *Account, parsed *ParsedRequest, primaryURL string, stage int, call kiroClassifierCall) kiroClassifierReply {
	reply := kiroClassifierReply{Failure: "error"}
	if !isKiroDirectModeAccount(primary) || parsed == nil || ctx.Err() != nil {
		return reply
	}
	attempts := 0
	if !s.kiroClassifierDeferred(primary.ID) && s.kiroClassifierRPMAvailable(ctx, primary, 1) {
		endpoints := buildKiroEndpoints(primary, kiroEndpointModeForRequest(primary, parsed))
		endpoint := endpoints[0]
		if primaryURL != "" {
			for _, e := range endpoints {
				if e.URL == primaryURL {
					endpoint = e
					break
				}
			}
			if endpoint.URL != primaryURL {
				return reply
			}
		}
		reply = s.attemptKiroClassifier(ctx, primary, endpoint, stage, nil, call)
		attempts++
		if !reply.Retry || ctx.Err() != nil {
			return reply
		}
	}

	group := parsed.Group
	if parsed.GroupID == nil || !IsGroupContextValid(group) || group.ID != *parsed.GroupID ||
		!group.IsActive() || !s.isAccountInGroup(primary, parsed.GroupID) ||
		strings.TrimSpace(parsed.Model) == "" ||
		(s.schedulerSnapshot == nil && s.accountRepo == nil) || s.concurrencyService == nil {
		return reply
	}
	// Channel mapping rewrites parsed.Model after main account selection.
	// Keep the original model's routing restrictions as well as the actual
	// forwarding model's account whitelist.
	model, _ := ctx.Value(gatewaySchedulingModelContextKey{}).(string)
	if model == "" {
		model = parsed.Model
	}
	platform, forced, err := s.resolvePlatform(ctx, parsed.GroupID, group, model)
	if err != nil || (!forced && group.ClaudeCodeOnly && !IsClaudeCodeClient(ctx)) ||
		!s.isAccountAllowedForPlatform(primary, platform, !forced) ||
		s.checkChannelPricingRestriction(ctx, parsed.GroupID, model) {
		return reply
	}
	ctx = s.withGatewayProfitControlGate(s.withGroupContext(ctx, group), parsed.GroupID)
	accounts, mixed, err := s.listSchedulableAccounts(ctx, parsed.GroupID, platform, forced)
	if err != nil {
		return reply
	}
	routed := group.GetRoutingAccountIDs(model)
	candidates := make([]*Account, 0, len(accounts))
	for i := range accounts {
		a := &accounts[i]
		if a.ID > 0 && a.ID != primary.ID && isKiroDirectModeAccount(a) &&
			s.isAccountInGroup(a, parsed.GroupID) && s.isAccountAllowedForPlatform(a, platform, mixed) &&
			(len(routed) == 0 || containsInt64(routed, a.ID)) && !s.kiroClassifierDeferred(a.ID) {
			candidates = append(candidates, a)
		}
	}
	sortAccountsByPriorityAndLastUsed(candidates, false)
	seen := map[string]bool{buildKiroMachineID(primary): true}
	for _, candidate := range candidates {
		if attempts >= kiroClassifierStageAttempts || ctx.Err() != nil {
			break
		}
		a, err := s.hydrateSelectedAccount(ctx, candidate)
		if err != nil || a == nil || a.ID != candidate.ID || !isKiroDirectModeAccount(a) ||
			!s.isAccountInGroup(a, parsed.GroupID) || !s.isAccountAllowedForPlatform(a, platform, mixed) ||
			!kiroClassifierProxyReady(a) {
			continue
		}
		// Runtime cooldown checks can derive a machine_id. Keep shared snapshot credentials immutable.
		account := *a
		account.Credentials = cloneCredentials(a.Credentials)
		identity := buildKiroMachineID(&account)
		if seen[identity] || !s.kiroClassifierEligible(ctx, &account, parsed, model) {
			continue
		}
		slot, err := s.tryAcquireAccountSlot(ctx, account.ID, account.Concurrency)
		if err != nil || slot == nil || !slot.Acquired {
			continue
		}
		seen[identity] = true
		endpoint := buildKiroEndpoints(&account, kiroEndpointModeForRequest(&account, parsed))[0]
		next := s.attemptKiroClassifier(ctx, &account, endpoint, stage, slot.ReleaseFunc, call)
		attempts++
		next.Credits += reply.Credits
		reply = next
		if !reply.Retry {
			break
		}
	}
	return reply
}

func kiroClassifierProxyReady(a *Account) bool {
	if a.ProxyID == nil {
		return true
	}
	return a.Proxy != nil && a.Proxy.ID == *a.ProxyID &&
		(a.Proxy.Status == "" || a.Proxy.IsActive()) && !a.Proxy.IsExpired(time.Now())
}

func (s *GatewayService) kiroClassifierEligible(ctx context.Context, a *Account, parsed *ParsedRequest, model string) bool {
	return s.isGatewayAccountProfitEligible(ctx, a) &&
		s.isModelSupportedByAccountWithContext(ctx, a, model) &&
		(model == parsed.Model || s.isModelSupportedByAccountWithContext(ctx, a, parsed.Model)) &&
		!s.isStickyAccountUpstreamRestricted(ctx, parsed.GroupID, a, model) &&
		s.isAccountSchedulableForModelSelection(ctx, a, model) &&
		s.isAccountSchedulableForQuota(a) &&
		s.isAccountSchedulableForWindowCost(ctx, a, false) &&
		s.kiroClassifierRPMAvailable(ctx, a, 0)
}

// Read live counts between stages. The handler records the main request
// only after Forward succeeds, so reserve that pending request on the primary.
func (s *GatewayService) kiroClassifierRPMAvailable(ctx context.Context, a *Account, pending int) bool {
	if a.GetBaseRPM() <= 0 {
		return true
	}
	current := 0
	if s.rpmCache != nil {
		if count, err := s.rpmCache.GetRPM(ctx, a.ID); err == nil {
			current = count
		}
	}
	return a.CheckRPMSchedulability(current+pending) == WindowCostSchedulable
}

func (s *GatewayService) kiroClassifierDeferred(id int64) bool {
	until, ok := s.kiroClassifierBackoff.Load(id)
	if !ok {
		return false
	}
	if deadline, valid := until.(time.Time); valid && time.Now().Before(deadline) {
		return true
	}
	s.kiroClassifierBackoff.CompareAndDelete(id, until)
	return false
}

func (s *GatewayService) attemptKiroClassifier(ctx context.Context, a *Account, endpoint kiroEndpointConfig, stage int, release func(), call kiroClassifierCall) kiroClassifierReply {
	if release != nil {
		defer release()
	}
	if ctx.Err() != nil {
		return kiroClassifierReply{Failure: "timeout"}
	}
	ctx, cancel := context.WithTimeout(ctx, kiroClassifierAttemptTimeout)
	defer cancel()
	start := time.Now()
	reply := call(ctx, a, endpoint)
	if ctx.Err() != nil && reply.Failure == "" {
		reply = kiroClassifierReply{Failure: "timeout", Credits: reply.Credits}
	}
	outcome := reply.Failure
	switch outcome {
	case "invalid_model":
		s.kiroClassifierBackoff.Store(a.ID, time.Now().Add(time.Minute))
	case "rate_limit":
		s.kiroClassifierBackoff.Store(a.ID, time.Now().Add(15*time.Second))
	case "timeout", "error":
	case "":
		outcome, _ = kiroReviewVerdict(stage, reply.Text)
	default:
		outcome = "error"
	}
	fields := []zap.Field{
		zap.Int64("account_id", a.ID),
		zap.Int("stage", stage),
		zap.Int64("latency_ms", time.Since(start).Milliseconds()),
		zap.String("outcome", outcome),
	}
	if reply.Credits > 0 {
		fields = append(fields, zap.Float64("credits", reply.Credits))
	}
	logger.FromContext(ctx).Info("kiro.classifier_attempt", fields...)
	return reply
}
