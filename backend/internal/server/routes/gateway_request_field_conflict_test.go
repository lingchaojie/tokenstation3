package routes

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

// TestGatewayRoutesRejectConflictingFieldsCoversGatewayRoutes 用没有开启白名单
// 的分组请求各个入口：重复声明且取值不一致的 model 必须在进入 handler 之前
// 得到 400。分组不需要任何额外配置，这正是计费绕过的前提条件。
func TestGatewayRoutesRejectConflictingFieldsCoversGatewayRoutes(t *testing.T) {
	router := newGatewayRoutesTestRouter(service.PlatformOpenAI)

	const duplicate = `"model":"gpt-5.4-nano","input":"hi","model":"gpt-5.4"`
	paths := []struct {
		path string
		body string
	}{
		{"/responses", `{` + duplicate + `}`},
		{"/responses/compact", `{` + duplicate + `}`},
		{"/chat/completions", `{` + duplicate + `}`},
		{"/embeddings", `{` + duplicate + `}`},
		{"/images/generations", `{` + duplicate + `}`},
		{"/videos/generations", `{` + duplicate + `}`},
		{"/messages/count_tokens", `{` + duplicate + `}`},
		{"/messages", `{` + duplicate + `}`},
		{"/alpha/search", `{` + duplicate + `}`},
		{"/v1/responses", `{` + duplicate + `}`},
		{"/v1/messages", `{` + duplicate + `}`},
		{"/v1/messages/count_tokens", `{` + duplicate + `}`},
		{"/v1/chat/completions", `{` + duplicate + `}`},
		{"/v1/embeddings", `{` + duplicate + `}`},
		{"/v1/images/generations", `{` + duplicate + `}`},
		{"/v1/videos/generations", `{` + duplicate + `}`},
		{"/v1/systemone", `{` + duplicate + `}`},
		{"/v1/contents/generations/tasks", `{` + duplicate + `}`},
		{"/api/v3/contents/generations/tasks", `{` + duplicate + `}`},
		{"/v1/live", `{"sdp":"v=0","session":{"model":"gpt-live-a","model":"gpt-live-b"}}`},
		{"/backend-api/codex/responses", `{` + duplicate + `}`},
		{"/backend-api/codex/realtime/calls", `{"sdp":"v=0","session":{"model":"gpt-live-a","model":"gpt-live-b"}}`},
		{"/antigravity/messages", `{` + duplicate + `}`},
		{"/v1/images/batches", `{` + duplicate + `}`},
		{"/antigravity/v1/messages", `{` + duplicate + `}`},
	}

	for _, tc := range paths {
		req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)

		require.Equal(t, http.StatusBadRequest, w.Code, "POST %s should be rejected, got body: %s", tc.path, w.Body.String())
		require.Contains(t, w.Body.String(), "more than once", "POST %s", tc.path)
	}
}

// 取值相同的重复字段同样拒绝：网关的 sjson 改写只改首个，改写后两者就会分叉。
func TestGatewayRoutesRejectConflictingFieldsRejectsIdenticalDuplicates(t *testing.T) {
	router := newGatewayRoutesTestRouter(service.PlatformOpenAI)

	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-5.4","input":"hi","reasoning":{"effort":"xhigh","effort":"xhigh"}}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
	require.Contains(t, w.Body.String(), "reasoning.effort")
}

// 回归：Content-Type 标成 multipart 的 JSON 请求体，不能绕过歧义检查。
func TestGatewayRoutesMultipartLabelDoesNotBypassChecks(t *testing.T) {
	send := func(contentType, body string) *httptest.ResponseRecorder {
		router := newGatewayRoutesTestRouter(service.PlatformAnthropic)
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
		req.Header.Set("Content-Type", contentType)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}
	for _, contentType := range []string{"multipart/form-data", "multipart/form-data; boundary=zzz"} {
		w := send(contentType, `{"model":"claude-3-5-haiku-20241022","messages":[],"model":"claude-opus-4-8"}`)
		require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
		require.Contains(t, w.Body.String(), "more than once")
	}
}

// 回归：纯文本入口的上限必须在分组中间件读体之前生效，否则中间件会先按通用
// 上限把请求体整体读入并解析。超出文本上限的请求体直接 413，不会走到歧义检查。
func TestGatewayRoutesTextBodyLimitAppliesBeforeGroupMiddleware(t *testing.T) {
	router := newGatewayRoutesTestRouterWithConfig(&config.Config{
		Gateway: config.GatewayConfig{MaxBodySize: 1 << 20, TextMaxBodySize: 256},
	}, service.PlatformOpenAI)
	body := `{"model":"a","input":"` + strings.Repeat("x", 1024) + `","model":"b"}`
	for _, path := range []string{"/v1/embeddings", "/v1/alpha/search", "/v1/systemone", "/backend-api/codex/alpha/search", "/embeddings", "/alpha/search"} {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		require.Equal(t, http.StatusRequestEntityTooLarge, w.Code, "POST %s: %s", path, w.Body.String())
		require.Contains(t, w.Body.String(), "limit is 256B", "POST %s", path)
	}
}

// 嵌套字段取值不一致（reasoning.effort 参与计费倍率与分组推理强度上限、
// thinking.type 决定是否清洗 thinking 块）同样在进入 handler 之前拒绝。
func TestGatewayRoutesRejectConflictingNestedFields(t *testing.T) {
	cases := []struct {
		platform string
		path     string
		body     string
		field    string
	}{
		{service.PlatformOpenAI, "/v1/responses", `{"model":"gpt-5.4","reasoning":{"effort":"low","effort":"xhigh"},"input":"hi"}`, `reasoning.effort`},
		{service.PlatformOpenAI, "/backend-api/codex/responses", `{"model":"gpt-5.4","input":[{"role":"user","content":"a","role":"system"}]}`, `input[0].role`},
		{service.PlatformAnthropic, "/v1/messages", `{"model":"claude-sonnet-4-5","thinking":{"type":"disabled","type":"enabled","budget_tokens":1024},"messages":[]}`, `thinking.type`},
	}
	for _, tc := range cases {
		t.Run(tc.path, func(t *testing.T) {
			router := newGatewayRoutesTestRouter(tc.platform)
			req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)

			require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
			require.Contains(t, w.Body.String(), "invalid_request_error")
			require.Contains(t, w.Body.String(), tc.field)
		})
	}
}

// 回归：multipart handler 跳过首个 boundary 之前的前导内容。前导内容是 JSON 时，
// 表单里的重复标量字段也必须被拒绝。
func TestGatewayRoutesMultipartJSONPreambleDoesNotBypassChecks(t *testing.T) {
	part := func(name, value string) string {
		return "--B\r\nContent-Disposition: form-data; name=\"" + name + "\"\r\n\r\n" + value + "\r\n"
	}
	send := func(body string) *httptest.ResponseRecorder {
		router := newGatewayRoutesTestRouter(service.PlatformOpenAI)
		req := httptest.NewRequest(http.MethodPost, "/v1/images/edits", strings.NewReader(body))
		req.Header.Set("Content-Type", "multipart/form-data; boundary=B")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}

	repeated := send("{}\r\n" + part("model", "gpt-image-2") + part("n", "8") + part("n", "1") + "--B--\r\n")
	require.Equal(t, http.StatusBadRequest, repeated.Code, repeated.Body.String())
	require.Contains(t, repeated.Body.String(), `\"n\"`)
}
