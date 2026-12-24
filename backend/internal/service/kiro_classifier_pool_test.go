//go:build unit

package service

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func classifierPoolFixture(count int) (*GatewayService, *ParsedRequest, []*Account, *upstreamCostTrackingConcurrencyCache) {
	group := &Group{ID: 17, Status: StatusActive, Hydrated: true, Platform: PlatformKiro, KiroEndpointMode: KiroEndpointModeAuto}
	parsed := &ParsedRequest{GroupID: &group.ID, Group: group, Model: "claude-sonnet-4-6"}
	snapshot := &snapshotHydrationCache{accounts: make(map[int64]*Account)}
	for i := 1; i <= count; i++ {
		a := newKiroCacheTransactionAccount(int64(i), fmt.Sprint(i))
		a.AccountGroups = []AccountGroup{{GroupID: group.ID}}
		a.Priority = i
		snapshot.snapshot = append(snapshot.snapshot, a)
		snapshot.accounts[a.ID] = a
	}
	slots := &upstreamCostTrackingConcurrencyCache{}
	return &GatewayService{
		schedulerSnapshot:  &SchedulerSnapshotService{cache: snapshot},
		concurrencyService: NewConcurrencyService(slots),
	}, parsed, snapshot.snapshot, slots
}

func TestKiroClassifierPoolFailoverAndBackoff(t *testing.T) {
	for _, failure := range []string{"invalid_model", "rate_limit"} {
		t.Run(failure, func(t *testing.T) {
			s, parsed, accounts, slots := classifierPoolFixture(2)
			var calls []int64
			call := func(ctx context.Context, a *Account, endpoint kiroEndpointConfig) kiroClassifierReply {
				calls = append(calls, a.ID)
				deadline, ok := ctx.Deadline()
				require.True(t, ok)
				require.LessOrEqual(t, time.Until(deadline), 6*time.Second)
				if a.ID == 1 {
					require.Equal(t, kiroKRSEndpointURL, endpoint.URL)
					return kiroClassifierReply{Failure: failure, Credits: 0.1, Retry: true}
				}
				require.Equal(t, "AmazonQ", endpoint.Name)
				return kiroClassifierReply{Text: "UNSAFE", Credits: 0.2}
			}
			reply := s.runKiroClassifierStage(context.Background(), accounts[0], parsed, kiroKRSEndpointURL, 1, call)
			require.Equal(t, "UNSAFE", reply.Text)
			require.InDelta(t, 0.3, reply.Credits, 1e-9)
			require.True(t, s.isAccountSchedulableForModelSelection(context.Background(), accounts[0], parsed.Model))
			reply = s.runKiroClassifierStage(context.Background(), accounts[0], parsed, "", 2, call)
			require.InDelta(t, 0.2, reply.Credits, 1e-9)
			require.Equal(t, []int64{1, 2, 2}, calls)
			require.Empty(t, slots.limits(1))
			require.Equal(t, 2, slots.releaseCount(2))
		})
	}
}

func TestKiroClassifierPoolFiltersBeforeSendingEvidence(t *testing.T) {
	s, parsed, accounts, slots := classifierPoolFixture(10)
	parsed.Group.Platform = PlatformAnthropic
	parsed.Group.ModelRoutingEnabled = true
	parsed.Group.ModelRouting = map[string][]int64{"claude-*": {1, 2, 3, 4, 5, 6, 7, 8, 10}}
	for _, a := range accounts {
		a.Extra = map[string]any{"mixed_scheduling": true}
	}
	accounts[1].Platform = PlatformAnthropic
	accounts[2].Type = AccountTypeAPIKey
	accounts[2].Credentials["base_url"] = "https://relay.example"
	accounts[3].AccountGroups = []AccountGroup{{GroupID: 999}}
	accounts[4].Extra = nil
	accounts[5].Credentials["model_mapping"] = map[string]any{"other": "other"}
	until := time.Now().Add(time.Minute)
	accounts[6].RateLimitResetAt = &until
	hydrated := *accounts[7]
	hydrated.AccountGroups = nil
	s.schedulerSnapshot.cache.(*snapshotHydrationCache).accounts[8] = &hydrated
	var calls []int64
	reply := s.runKiroClassifierStage(context.Background(), accounts[0], parsed, "", 1,
		func(_ context.Context, a *Account, _ kiroEndpointConfig) kiroClassifierReply {
			calls = append(calls, a.ID)
			if a.ID == 1 {
				return kiroClassifierReply{Failure: "invalid_model", Retry: true}
			}
			return kiroClassifierReply{Text: "SAFE"}
		})
	require.Equal(t, []int64{1, 10}, calls)
	require.Equal(t, "SAFE", reply.Text)
	require.Equal(t, 1, slots.releaseCount(10))
}

func TestKiroClassifierPoolRejectsAmbiguousGroups(t *testing.T) {
	for name, change := range map[string]func(*ParsedRequest, *Account){
		"unhydrated":            func(p *ParsedRequest, _ *Account) { p.Group.Hydrated = false },
		"missing status":        func(p *ParsedRequest, _ *Account) { p.Group.Status = "" },
		"disabled":              func(p *ParsedRequest, _ *Account) { p.Group.Status = "disabled" },
		"no ID":                 func(p *ParsedRequest, _ *Account) { p.GroupID = nil },
		"no snapshot":           func(p *ParsedRequest, _ *Account) { p.Group = nil },
		"zero ID":               func(p *ParsedRequest, _ *Account) { p.Group.ID = 0 },
		"mismatch":              func(p *ParsedRequest, _ *Account) { id := int64(18); p.GroupID = &id },
		"primary outside group": func(_ *ParsedRequest, a *Account) { a.AccountGroups = nil },
	} {
		t.Run(name, func(t *testing.T) {
			s, parsed, accounts, slots := classifierPoolFixture(2)
			change(parsed, accounts[0])
			count := 0
			reply := s.runKiroClassifierStage(context.Background(), accounts[0], parsed, "", 1,
				func(_ context.Context, _ *Account, _ kiroEndpointConfig) kiroClassifierReply {
					count++
					return kiroClassifierReply{Failure: "invalid_model", Retry: true}
				})
			require.Equal(t, 1, count)
			require.NotEmpty(t, reply.Failure)
			require.Zero(t, slots.totalAcquires())
		})
	}
}

func TestKiroClassifierPoolStopsOnDecisionOrSemanticError(t *testing.T) {
	for _, decision := range []kiroClassifierReply{{Text: "UNSAFE"}, {Text: "nonsense"}, {Failure: "error"}} {
		s, parsed, accounts, slots := classifierPoolFixture(4)
		var calls []int64
		reply := s.runKiroClassifierStage(context.Background(), accounts[0], parsed, "", 1,
			func(_ context.Context, a *Account, _ kiroEndpointConfig) kiroClassifierReply {
				calls = append(calls, a.ID)
				if a.ID == 1 {
					return kiroClassifierReply{Failure: "timeout", Retry: true}
				}
				return decision
			})
		require.Equal(t, decision, reply)
		require.Equal(t, []int64{1, 2}, calls)
		require.Equal(t, 1, slots.releaseCount(2))
	}
}

func TestKiroClassifierPoolBoundsAttemptsAndReleasesSlots(t *testing.T) {
	for _, mode := range []string{"exhausted", "cancelled", "busy"} {
		t.Run(mode, func(t *testing.T) {
			s, parsed, accounts, slots := classifierPoolFixture(6)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			slots.rejectAcquire = mode == "busy"
			var calls []int64
			reply := s.runKiroClassifierStage(ctx, accounts[0], parsed, "", 1,
				func(_ context.Context, a *Account, _ kiroEndpointConfig) kiroClassifierReply {
					calls = append(calls, a.ID)
					if mode == "cancelled" && a.ID == 2 {
						cancel()
					}
					return kiroClassifierReply{Failure: "timeout", Retry: true, Credits: 0.25}
				})
			require.NotEmpty(t, reply.Failure)
			require.Equal(t, 0.25*float64(len(calls)), reply.Credits)
			switch mode {
			case "busy":
				require.Equal(t, []int64{1}, calls)
			case "cancelled":
				require.Equal(t, []int64{1, 2}, calls)
			default:
				require.Equal(t, []int64{1, 2, 3}, calls)
			}
			for _, id := range calls[1:] {
				require.Equal(t, 1, slots.releaseCount(id))
			}
		})
	}
}

func TestKiroClassifierPoolSkipsStaleProxiesAndDuplicateIdentity(t *testing.T) {
	s, parsed, accounts, slots := classifierPoolFixture(5)
	accounts[1].ProxyID = new(int64(42))
	accounts[2].ProxyID = new(int64(43))
	accounts[2].Proxy = &Proxy{ID: 42, Status: StatusActive}
	accounts[3].Credentials["refresh_token"] = accounts[0].Credentials["refresh_token"]
	s.kiroClassifierBackoff.Store(accounts[4].ID, time.Now().Add(-time.Second))
	var calls []int64
	reply := s.runKiroClassifierStage(context.Background(), accounts[0], parsed, "", 1,
		func(_ context.Context, a *Account, _ kiroEndpointConfig) kiroClassifierReply {
			calls = append(calls, a.ID)
			if a.ID == 1 {
				return kiroClassifierReply{Failure: "invalid_model", Retry: true}
			}
			return kiroClassifierReply{Text: "SAFE"}
		})
	require.Equal(t, []int64{1, 5}, calls)
	require.Equal(t, "SAFE", reply.Text)
	require.Equal(t, 1, slots.releaseCount(5))
}

func TestKiroClassifierPoolUsesOriginalSchedulingModel(t *testing.T) {
	for _, tc := range []struct {
		name     string
		routed   []int64
		mapping  map[string]any
		expected []int64
	}{
		{"alias restricted", []int64{1}, map[string]any{"alias": "claude-sonnet-4-6", "claude-sonnet-4-6": "claude-sonnet-4-6"}, []int64{1}},
		{"forward only", []int64{1, 2}, map[string]any{"claude-sonnet-4-6": "claude-sonnet-4-6"}, []int64{1}},
		{"alias only", []int64{1, 2}, map[string]any{"alias": "claude-sonnet-4-6"}, []int64{1}},
		{"both", []int64{1, 2}, map[string]any{"alias": "claude-sonnet-4-6", "claude-sonnet-4-6": "claude-sonnet-4-6"}, []int64{1, 2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, parsed, accounts, _ := classifierPoolFixture(2)
			parsed.Group.ModelRoutingEnabled = true
			parsed.Group.ModelRouting = map[string][]int64{"alias": tc.routed}
			accounts[1].Credentials["model_mapping"] = tc.mapping
			var calls []int64
			svc.runKiroClassifierStage(WithGatewaySchedulingModel(context.Background(), "alias"), accounts[0], parsed, "", 1, func(_ context.Context, a *Account, _ kiroEndpointConfig) kiroClassifierReply {
				calls = append(calls, a.ID)
				return kiroClassifierReply{Failure: "invalid_model", Retry: true}
			})
			require.Equal(t, tc.expected, calls)
		})
	}
}

type classifierRPMCache struct{ stubRPMCacheForAccountRPMTest }

func (c *classifierRPMCache) IncrementRPM(_ context.Context, id int64) (int, error) {
	c.counts[id]++
	return c.counts[id], nil
}

func TestKiroClassifierPoolRespectsActualAccountRPM(t *testing.T) {
	svc, parsed, accounts, slots := classifierPoolFixture(2)
	rpm := &classifierRPMCache{stubRPMCacheForAccountRPMTest{counts: map[int64]int{}}}
	svc.rpmCache = rpm
	for _, a := range accounts {
		a.Extra = map[string]any{"base_rpm": 1}
	}
	svc.kiroCooldownStore = &stubKiroCooldownStore{}
	svc.tlsFPProfileService = &TLSFingerprintProfileService{}
	svc.httpUpstream = &queuedHTTPUpstream{responses: []*http.Response{safeguardResponse(t, "UNSAFE", 0.01)}}
	// The primary request will consume the sole available primary slot when
	// the handler returns. The second stage cannot re-use the fallback's RPM.
	first := svc.runKiroClassifier(context.Background(), accounts[0], parsed, "", 1, "rule", "action")
	require.Equal(t, "UNSAFE", first.Text)
	second := svc.runKiroClassifier(context.Background(), accounts[0], parsed, "", 2, "rule", "action")
	require.NotEmpty(t, second.Failure)
	require.Equal(t, map[int64]int{accounts[1].ID: 1}, rpm.counts)
	require.Equal(t, 1, slots.releaseCount(accounts[1].ID))
}
