//go:build unit

package repository

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

var errSchedulerCacheInjectedMGet = errors.New("injected scheduler cache mget failure")

// schedulerCacheMGetFailHook 让写前读取失败，用于覆盖 MGET 失败后的降级写入路径。
type schedulerCacheMGetFailHook struct {
	mu       sync.Mutex
	failures int
}

func (h *schedulerCacheMGetFailHook) DialHook(next redis.DialHook) redis.DialHook { return next }

func (h *schedulerCacheMGetFailHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if strings.EqualFold(cmd.Name(), "mget") {
			h.recordFailure()
			return errSchedulerCacheInjectedMGet
		}
		return next(ctx, cmd)
	}
}

func (h *schedulerCacheMGetFailHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		for _, cmd := range cmds {
			if strings.EqualFold(cmd.Name(), "mget") {
				h.recordFailure()
				return errSchedulerCacheInjectedMGet
			}
		}
		return next(ctx, cmds)
	}
}

func (h *schedulerCacheMGetFailHook) recordFailure() {
	h.mu.Lock()
	h.failures++
	h.mu.Unlock()
}

func (h *schedulerCacheMGetFailHook) failureCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.failures
}

func TestSchedulerCacheWriteAccountIDsSkipsUnchangedPayloads(t *testing.T) {
	ctx := context.Background()
	cache, _, recorder := newSchedulerCacheMemoUnit(t, defaultSchedulerSnapshotWriteChunkSize)
	accounts := []service.Account{
		memoTestAccount(901, "steady"),
		memoTestAccountOn(service.PlatformGemini, 902, "steady-gemini"),
	}

	ids, err := cache.writeAccountIDs(ctx, accounts)
	require.NoError(t, err)
	require.Equal(t, []int64{901, 902}, ids)
	firstAnthropic := memoRevision(t, cache, memoAnthropicRevisionKey)
	firstGemini := memoRevision(t, cache, schedulerAccountMetaRevisionKeyForPlatform(service.PlatformGemini))
	require.NotEmpty(t, firstAnthropic)

	recorder.reset()
	ids, err = cache.writeAccountIDs(ctx, accounts)
	require.NoError(t, err)
	require.Equal(t, []int64{901, 902}, ids, "unchanged accounts are still reported to the caller")
	// 记录器只保留命令名与首个参数：一次 MGET 覆盖整块旧载荷。
	require.Equal(t, []string{"mget " + schedulerAccountKey("901")}, recorder.recorded(),
		"unchanged payloads must not be rewritten")
	require.Equal(t, firstAnthropic, memoRevision(t, cache, memoAnthropicRevisionKey),
		"a stable payload must not advance its platform revision")
	require.Equal(t, firstGemini, memoRevision(t, cache, schedulerAccountMetaRevisionKeyForPlatform(service.PlatformGemini)))
	require.Empty(t, memoRevision(t, cache, schedulerAccountMetaRevisionKey), "a stable payload must not advance the global revision")
}

func TestSchedulerCacheWriteAccountIDsRewritesChangedPayloads(t *testing.T) {
	ctx := context.Background()
	cache, _, recorder := newSchedulerCacheMemoUnit(t, defaultSchedulerSnapshotWriteChunkSize)
	accounts := []service.Account{
		memoTestAccount(911, "steady"),
		memoTestAccount(912, "before"),
	}
	_, err := cache.writeAccountIDs(ctx, accounts)
	require.NoError(t, err)
	before := memoRevision(t, cache, memoAnthropicRevisionKey)

	changed := []service.Account{accounts[0], accounts[1]}
	changed[1].Name = "after"
	changed[1].Status = service.StatusDisabled
	changed[1].GroupIDs = []int64{77}
	recorder.reset()
	ids, err := cache.writeAccountIDs(ctx, changed)
	require.NoError(t, err)
	require.Equal(t, []int64{911, 912}, ids)
	require.Equal(t, []string{
		"mget " + schedulerAccountKey("911"),
		"eval " + schedulerAccountKey("912"),
		"set " + memoAnthropicRevisionKey,
	}, recorder.recorded(), "only the changed account is rewritten; the revision shares the write batch")
	require.NotEqual(t, before, memoRevision(t, cache, memoAnthropicRevisionKey))

	cached, err := cache.GetAccount(ctx, 912)
	require.NoError(t, err)
	require.NotNil(t, cached)
	require.Equal(t, "after", cached.Name)
	require.Equal(t, service.StatusDisabled, cached.Status)
	require.Equal(t, []int64{77}, cached.GroupIDs)

	unchanged, err := cache.GetAccount(ctx, 911)
	require.NoError(t, err)
	require.NotNil(t, unchanged)
	require.Equal(t, "steady", unchanged.Name)
}

func TestSchedulerCacheWriteAccountIDsSkipsUnchangedChunks(t *testing.T) {
	ctx := context.Background()
	cache, _, recorder := newSchedulerCacheMemoUnit(t, 1)
	accounts := []service.Account{
		memoTestAccount(921, "a"),
		memoTestAccount(922, "b"),
	}
	_, err := cache.writeAccountIDs(ctx, accounts)
	require.NoError(t, err)

	changed := []service.Account{accounts[0], accounts[1]}
	changed[1].Name = "b2"
	recorder.reset()
	_, err = cache.writeAccountIDs(ctx, changed)
	require.NoError(t, err)
	require.Equal(t, []string{
		"mget " + schedulerAccountKey("921"),
		"mget " + schedulerAccountKey("922"),
		"eval " + schedulerAccountKey("922"),
		"set " + memoAnthropicRevisionKey,
	}, recorder.recorded(), "unchanged chunks are read but not rewritten")
}

func TestSchedulerCacheWriteAccountIDsPlatformChangeAdvancesGlobalRevision(t *testing.T) {
	ctx := context.Background()
	cache, _, _ := newSchedulerCacheMemoUnit(t, defaultSchedulerSnapshotWriteChunkSize)
	moved := memoTestAccountOn(service.PlatformGemini, 931, "moved")
	_, err := cache.writeAccountIDs(ctx, []service.Account{moved})
	require.NoError(t, err)
	require.NotEmpty(t, memoRevision(t, cache, schedulerAccountMetaRevisionKeyForPlatform(service.PlatformGemini)))
	require.Empty(t, memoRevision(t, cache, schedulerAccountMetaRevisionKey))

	moved.Platform = service.PlatformAnthropic
	moved.Name = "moved-again"
	_, err = cache.writeAccountIDs(ctx, []service.Account{moved})
	require.NoError(t, err)
	require.NotEmpty(t, memoRevision(t, cache, schedulerAccountMetaRevisionKey),
		"a platform change must still advance the global revision")

	cached, err := cache.GetAccount(ctx, 931)
	require.NoError(t, err)
	require.NotNil(t, cached)
	require.Equal(t, service.PlatformAnthropic, cached.Platform)
	require.Equal(t, "moved-again", cached.Name)
}

func TestSchedulerCacheWriteAccountIDsFallsBackWhenPayloadReadFails(t *testing.T) {
	ctx := context.Background()
	cache, _, recorder := newSchedulerCacheMemoUnit(t, defaultSchedulerSnapshotWriteChunkSize)
	account := memoTestAccount(941, "initial")
	_, err := cache.writeAccountIDs(ctx, []service.Account{account})
	require.NoError(t, err)

	hook := &schedulerCacheMGetFailHook{}
	cache.rdb.AddHook(hook)

	recorder.reset()
	_, err = cache.writeAccountIDs(ctx, []service.Account{account})
	require.NoError(t, err, "a payload read failure must not fail the write")
	require.Positive(t, hook.failureCount())
	require.Equal(t, []string{
		"mget " + schedulerAccountKey("941"),
		"eval " + schedulerAccountKey("941"),
		"set " + memoAnthropicRevisionKey,
	}, recorder.recorded(), "the fallback reads first, then rewrites the account unconditionally")

	account.Platform = service.PlatformGemini
	account.Name = "moved"
	recorder.reset()
	_, err = cache.writeAccountIDs(ctx, []service.Account{account})
	require.NoError(t, err)
	require.NotEmpty(t, memoRevision(t, cache, schedulerAccountMetaRevisionKey),
		"the fallback pair write still detects platform changes")

	cachedPayload, err := cache.rdb.Get(ctx, schedulerAccountKey("941")).Result()
	require.NoError(t, err)
	cached, err := decodeCachedAccount(cachedPayload)
	require.NoError(t, err)
	require.Equal(t, service.PlatformGemini, cached.Platform)
}

// schedulerCacheBeforeWriteHook lets another client publish after the old pair
// has been read but before the pending write reaches Redis.
type schedulerCacheBeforeWriteHook struct {
	beforeWrite func()
}

func (h *schedulerCacheBeforeWriteHook) DialHook(next redis.DialHook) redis.DialHook { return next }
func (h *schedulerCacheBeforeWriteHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return next
}
func (h *schedulerCacheBeforeWriteHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		if h.beforeWrite != nil {
			for _, cmd := range cmds {
				if cmd.Name() == "set" || cmd.Name() == "eval" || cmd.Name() == "mset" {
					run := h.beforeWrite
					h.beforeWrite = nil
					run()
					break
				}
			}
		}
		return next(ctx, cmds)
	}
}

func TestSchedulerCacheWriteAccountIDsConcurrentRefresh(t *testing.T) {
	ctx := context.Background()
	cache, mr, _ := newSchedulerCacheMemoUnit(t, 1)
	otherClient := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = otherClient.Close() })
	other := newSchedulerCacheWithChunkSizes(otherClient, defaultSchedulerSnapshotMGetChunkSize, 1)
	old := memoTestAccount(951, "original")
	require.NoError(t, cache.SetAccount(ctx, &old))

	// This edit affects only the full payload. The other writer updates both.
	planned := memoTestAccount(951, "original")
	planned.Credentials["access_token"] = "rotated"
	newer := memoTestAccountOn(service.PlatformGemini, 951, "newer")
	newer.Status = service.StatusDisabled
	hook := &schedulerCacheBeforeWriteHook{beforeWrite: func() {
		require.NoError(t, other.SetAccount(ctx, &newer))
	}}
	cache.rdb.AddHook(hook)
	_, err := cache.writeAccountIDs(ctx, []service.Account{planned})
	require.Nil(t, hook.beforeWrite)
	full, meta, encodeErr := marshalSchedulerCacheAccount(newer)
	require.NoError(t, encodeErr)
	require.Equal(t, string(full), cache.rdb.Get(ctx, schedulerAccountKey("951")).Val())
	require.Equal(t, string(meta), cache.rdb.Get(ctx, schedulerAccountMetaKey("951")).Val())
	require.Error(t, err, "the stale snapshot must not be published")
	require.NotEmpty(t, memoRevision(t, cache, schedulerAccountMetaRevisionKey))
}

func TestSchedulerCacheWriteAccountIDsDuplicateLastWins(t *testing.T) {
	ctx := context.Background()
	cache, _, _ := newSchedulerCacheMemoUnit(t, 1)
	a := memoTestAccount(961, "a")
	b := memoTestAccountOn(service.PlatformGemini, 961, "b")
	require.NoError(t, cache.SetAccount(ctx, &a))
	before := memoRevision(t, cache, memoAnthropicRevisionKey)
	ids, err := cache.writeAccountIDs(ctx, []service.Account{b, memoTestAccountOn(service.PlatformGemini, 962, "other"), a})
	require.NoError(t, err)
	require.Equal(t, []int64{961, 962, 961}, ids)
	full, meta, err := marshalSchedulerCacheAccount(a)
	require.NoError(t, err)
	require.Equal(t, string(full), cache.rdb.Get(ctx, schedulerAccountKey("961")).Val())
	require.Equal(t, string(meta), cache.rdb.Get(ctx, schedulerAccountMetaKey("961")).Val())
	require.Equal(t, before, memoRevision(t, cache, memoAnthropicRevisionKey))
	require.Empty(t, memoRevision(t, cache, schedulerAccountMetaRevisionKey))
}

func TestSchedulerCacheWriteAccountIDsWrongTypeKeepsPairIntact(t *testing.T) {
	ctx := context.Background()
	cache, mr, _ := newSchedulerCacheMemoUnit(t, 1)
	mr.HSet(schedulerAccountMetaKey("971"), "field", "value")
	cache.rdb.AddHook(&schedulerCacheMGetFailHook{})
	require.Error(t, cache.SetAccount(ctx, ptrAccount(memoTestAccount(971, "failed"))))
	require.False(t, mr.Exists(schedulerAccountKey("971")), "a failed metadata write must not publish the full record")
}

func TestSchedulerCacheWriteAccountIDsConcurrentRetryAndDeletion(t *testing.T) {
	ctx := context.Background()
	for _, test := range []string{"same update", "deletion"} {
		t.Run(test, func(t *testing.T) {
			cache, mr, _ := newSchedulerCacheMemoUnit(t, 1)
			otherClient := redis.NewClient(&redis.Options{Addr: mr.Addr()})
			t.Cleanup(func() { _ = otherClient.Close() })
			other := newSchedulerCacheWithChunkSizes(otherClient, defaultSchedulerSnapshotMGetChunkSize, 1)
			old := memoTestAccount(981, "old")
			updated := memoTestAccount(981, "updated")
			require.NoError(t, cache.SetAccount(ctx, &old))
			cache.rdb.AddHook(&schedulerCacheBeforeWriteHook{beforeWrite: func() {
				if test == "deletion" {
					require.NoError(t, other.DeleteAccount(ctx, updated.ID))
				} else {
					require.NoError(t, other.SetAccount(ctx, &updated))
				}
			}})
			err := cache.SetAccount(ctx, &updated)
			if test == "deletion" {
				require.ErrorContains(t, err, "scheduler account changed")
				require.False(t, mr.Exists(schedulerAccountKey("981")))
				require.False(t, mr.Exists(schedulerAccountMetaKey("981")))
				return
			}
			require.NoError(t, err, "identical concurrent writes should be idempotent")
			got, err := cache.GetAccount(ctx, updated.ID)
			require.NoError(t, err)
			require.Equal(t, updated.Name, got.Name)
		})
	}
}
