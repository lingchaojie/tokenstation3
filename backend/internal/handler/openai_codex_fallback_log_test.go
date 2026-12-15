package handler

import (
	"fmt"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"testing"
)

func TestCodexFallbackDoesNotLogUpstreamBody(t *testing.T) {
	core, logs := observer.New(zap.WarnLevel)
	err := infraerrors.New(503, "OPENAI_MODELS_UPSTREAM_ERROR", "upstream echoed test-secret-never-log")
	zap.New(core).Warn("fallback", codexFallbackErrorFields(err)...)
	fields := logs.All()[0].ContextMap()
	require.EqualValues(t, 503, fields["upstream_status"])
	require.Equal(t, "OPENAI_MODELS_UPSTREAM_ERROR", fields["upstream_reason"])
	require.NotContains(t, fmt.Sprint(fields), "test-secret-never-log")
}
