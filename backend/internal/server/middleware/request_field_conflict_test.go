package middleware

import (
	"bytes"
	"compress/gzip"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/httputil"
	"github.com/Wei-Shaw/sub2api/internal/service"

	"github.com/gin-gonic/gin"
)

// newRequestFieldConflictTestRouter 挂载请求字段检查。handlerBodies 记录 handler 实际读到的请求体。
func newRequestFieldConflictTestRouter(apiKey *service.APIKey) (*gin.Engine, *[]string) {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	var handlerBodies []string
	router.Use(func(c *gin.Context) {
		if apiKey != nil {
			c.Set(string(ContextKeyAPIKey), apiKey)
		}
		c.Next()
	})
	router.Use(RejectConflictingRequestFields())
	handler := func(c *gin.Context) {
		body, _ := httputil.ReadRequestBodyWithPrealloc(c.Request)
		handlerBodies = append(handlerBodies, string(body))
		c.Status(http.StatusOK)
	}
	for _, path := range []string{
		"/v1/messages", "/v1/responses", "/v1/chat/completions", "/v1/images/edits", "/v1/live",
		"/v1beta/models/*modelAction",
	} {
		router.POST(path, handler)
	}
	router.GET("/v1/models", handler)
	return router, &handlerBodies
}

// 复现报告的请求体：第一个 model 是便宜模型，最后一个是贵模型。分组没有开启
// 白名单时旧行为是放行并按第一个计费，现在必须在进入 handler 之前拒绝。
func TestRejectConflictingRequestFieldsBlocksDisagreeingModelWithoutAllowlist(t *testing.T) {
	for _, apiKey := range []*service.APIKey{nil, {}, &service.APIKey{Group: &service.Group{Platform: service.PlatformOpenAI}}} {
		router, handlerBodies := newRequestFieldConflictTestRouter(apiKey)

		w := sendConflictTestJSON(t, router, http.MethodPost, "/v1/responses",
			`{"model":"gpt-5.4-nano","stream":false,"input":"hi","model":"gpt-5.4"}`)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("conflicting model keys must be rejected, got %d: %s", w.Code, w.Body.String())
		}
		if !strings.Contains(w.Body.String(), `\"model\"`) || !strings.Contains(w.Body.String(), "invalid_request_error") {
			t.Fatalf("expected the field name and invalid_request_error, got %s", w.Body.String())
		}
		if len(*handlerBodies) != 0 {
			t.Fatalf("expected handler not to run, got %v", *handlerBodies)
		}
	}
}

func TestRejectConflictingRequestFieldsBlocksDuplicateMessageModels(t *testing.T) {
	router, handlerBodies := newRequestFieldConflictTestRouter(&service.APIKey{Group: &service.Group{Platform: service.PlatformAnthropic}})

	w := sendConflictTestJSON(t, router, http.MethodPost, "/v1/messages",
		`{"model":"claude-3-5-haiku-20241022","max_tokens":64,"messages":[{"role":"user","content":"hi"}],"model":"claude-opus-4-8"}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("conflicting model keys must be rejected, got %d: %s", w.Code, w.Body.String())
	}
	if len(*handlerBodies) != 0 {
		t.Fatalf("expected handler not to run, got %v", *handlerBodies)
	}
}

func TestRejectConflictingRequestFieldsCoversOtherFields(t *testing.T) {
	router, handlerBodies := newRequestFieldConflictTestRouter(nil)

	for _, body := range []string{
		`{"model":"gpt-5.4","service_tier":"default","input":"hi","service_tier":"priority"}`,
		`{"model":"gpt-5.4","Model":"gpt-5.4-nano"}`,
		`{"model":"gpt-5.4","messages":[],"messages":[{"role":"user","content":"hi"}]}`,
	} {
		w := sendConflictTestJSON(t, router, http.MethodPost, "/v1/chat/completions", body)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("body %s must be rejected, got %d: %s", body, w.Code, w.Body.String())
		}
	}
	if len(*handlerBodies) != 0 {
		t.Fatalf("expected handler not to run, got %v", *handlerBodies)
	}
}

func TestRejectConflictingRequestFieldsErrorFormats(t *testing.T) {
	router, _ := newRequestFieldConflictTestRouter(nil)
	body := `{"model":"a","contents":[],"model":"b"}`

	openai := sendConflictTestJSON(t, router, http.MethodPost, "/v1/responses", body)
	if !strings.Contains(openai.Body.String(), `"error":{"message"`) || strings.Contains(openai.Body.String(), "model_not_found") {
		t.Fatalf("unexpected OpenAI error format: %s", openai.Body.String())
	}
	anthropic := sendConflictTestJSON(t, router, http.MethodPost, "/v1/messages", body)
	if !strings.Contains(anthropic.Body.String(), `"type":"error"`) || !strings.Contains(anthropic.Body.String(), `"type":"invalid_request_error"`) {
		t.Fatalf("unexpected Anthropic error format: %s", anthropic.Body.String())
	}
	google := sendConflictTestJSON(t, router, http.MethodPost, "/v1beta/models/gemini-2.5-pro:generateContent", body)
	if google.Code != http.StatusBadRequest || !strings.Contains(google.Body.String(), `"status":"INVALID_ARGUMENT"`) {
		t.Fatalf("unexpected Google error format: %d %s", google.Code, google.Body.String())
	}
}

// 普通请求体和非对象请求体都放行，handler 读到的请求体与客户端发送的完全一致。
func TestRejectConflictingRequestFieldsPassesUnambiguousBodiesUnchanged(t *testing.T) {
	for _, body := range []string{
		`{"model":"gpt-5.4","input":"hi"}`,
		`{"model":"gpt-5.4","prompt":{"id":"p","variables":{"k":"1","K":"1"}}}`,
		`not json`,
		``,
	} {
		router, handlerBodies := newRequestFieldConflictTestRouter(nil)
		w := sendConflictTestJSON(t, router, http.MethodPost, "/v1/responses", body)
		if w.Code != http.StatusOK {
			t.Fatalf("body %q should pass, got %d: %s", body, w.Code, w.Body.String())
		}
		if len(*handlerBodies) != 1 || (*handlerBodies)[0] != body {
			t.Fatalf("handler must read the original body %q, got %v", body, *handlerBodies)
		}
	}
}

func TestRejectConflictingRequestFieldsMultipart(t *testing.T) {
	send := func(models ...string) *httptest.ResponseRecorder {
		router, _ := newRequestFieldConflictTestRouter(nil)
		var body bytes.Buffer
		writer := multipart.NewWriter(&body)
		for _, model := range models {
			_ = writer.WriteField("model", model)
		}
		_ = writer.WriteField("prompt", "cat")
		_ = writer.Close()
		req := httptest.NewRequest(http.MethodPost, "/v1/images/edits", &body)
		req.Header.Set("Content-Type", writer.FormDataContentType())
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}

	if w := send("gpt-image-1", "gpt-image-1.5"); w.Code != http.StatusBadRequest {
		t.Fatalf("conflicting multipart model fields must be rejected, got %d: %s", w.Code, w.Body.String())
	}
	if w := send("gpt-image-1", "gpt-image-1"); w.Code != http.StatusBadRequest {
		t.Fatalf("repeated multipart model fields must be rejected even when identical, got %d: %s", w.Code, w.Body.String())
	}
	if w := send("gpt-image-1"); w.Code != http.StatusOK {
		t.Fatalf("single multipart model field should pass, got %d: %s", w.Code, w.Body.String())
	}
}

func TestRejectConflictingRequestFieldsLiveSessionModel(t *testing.T) {
	router, _ := newRequestFieldConflictTestRouter(nil)

	w := sendConflictTestJSON(t, router, http.MethodPost, "/v1/live", `{"sdp":"v=0","session":{"model":"gpt-live-a","model":"gpt-live-b"}}`)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "session.model") {
		t.Fatalf("conflicting session.model must be rejected, got %d: %s", w.Code, w.Body.String())
	}
}

// GET/DELETE 不带需要检查的请求体：中间件不读取，直接放行。
func TestRejectConflictingRequestFieldsDoesNotReadBodylessMethods(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(RejectConflictingRequestFields())
	called := false
	router.GET("/v1/models", func(c *gin.Context) {
		called = true
		c.Status(http.StatusOK)
	})

	body := &conflictReadTrackingBody{Reader: strings.NewReader(`{"model":"a","model":"b"}`)}
	req := httptest.NewRequest(http.MethodGet, "/v1/models", body)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK || !called {
		t.Fatalf("GET must reach the handler, got %d", w.Code)
	}
	if body.read {
		t.Fatal("middleware must not read the body of a GET request")
	}
}

// 413 传递：请求体超过上限时保持现有的 413 响应，不被改写成 400。
func TestRejectConflictingRequestFieldsRequestBodyTooLargePassesThrough413(t *testing.T) {
	router, handlerBodies := newRequestFieldConflictTestRouter(nil)

	bigBody := `{"model":"a","padding":"` + strings.Repeat("x", 512) + `","model":"b"}`
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(bigBody))
	req.Header.Set("Content-Type", "application/json")
	req.Body = http.MaxBytesReader(httptest.NewRecorder(), req.Body, 64)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413, got %d: %s", w.Code, w.Body.String())
	}
	// 与 handler 读取失败时一致：Messages 入口用 Anthropic 格式，文案带上限。
	if !strings.Contains(w.Body.String(), `"type":"error"`) || !strings.Contains(w.Body.String(), "Request body too large, limit is 64B") {
		t.Fatalf("expected an Anthropic-shaped 413 naming the limit, got %s", w.Body.String())
	}
	if len(*handlerBodies) != 0 {
		t.Fatalf("expected handler not to run, got %v", *handlerBodies)
	}
}

// 取值相同的重复字段同样拒绝：网关的 sjson 改写（推理强度降级、模型映射、
// fast policy 删除 service_tier）只改首个，改写后两者就会分叉。
func TestRejectConflictingRequestFieldsRejectsIdenticalDuplicates(t *testing.T) {
	for _, body := range []string{
		`{"model":"gpt-5.4","input":"hi","model":"gpt-5.4"}`,
		`{"model":"gpt-5.4","input":"hi","reasoning":{"effort":"xhigh","effort":"xhigh"}}`,
		`{"model":"gpt-5.4","service_tier":"priority","input":"hi","service_tier":"priority"}`,
	} {
		router, handlerBodies := newRequestFieldConflictTestRouter(nil)
		w := sendConflictTestJSON(t, router, http.MethodPost, "/v1/responses", body)
		if w.Code != http.StatusBadRequest || len(*handlerBodies) != 0 {
			t.Fatalf("body %q must be rejected before the handler, got %d: %s", body, w.Code, w.Body.String())
		}
	}
}

// JSON handler 不看 Content-Type：把 JSON 请求体标成 multipart 不能绕过检查。
func TestRejectConflictingRequestFieldsIgnoresMultipartLabelOnJSONBody(t *testing.T) {
	for _, contentType := range []string{"multipart/form-data", "multipart/form-data; boundary=zzz", "text/plain"} {
		router, handlerBodies := newRequestFieldConflictTestRouter(nil)
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"haiku","messages":[],"model":"opus"}`))
		req.Header.Set("Content-Type", contentType)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		if w.Code != http.StatusBadRequest || len(*handlerBodies) != 0 {
			t.Fatalf("Content-Type %q must not bypass the check, got %d: %s", contentType, w.Code, w.Body.String())
		}
	}
}

// BOM 在这里剥掉后回填：handler 读到的是本层检查过的同一份字节。
func TestRejectConflictingRequestFieldsStripsBOMForDownstream(t *testing.T) {
	router, handlerBodies := newRequestFieldConflictTestRouter(nil)
	w := sendConflictTestJSON(t, router, http.MethodPost, "/v1/responses", "\xef\xbb\xbf"+`{"model":"gpt-5.4","input":"hi"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	if len(*handlerBodies) != 1 || (*handlerBodies)[0] != `{"model":"gpt-5.4","input":"hi"}` {
		t.Fatalf("handler must read the BOM-free body, got %q", *handlerBodies)
	}

	w = sendConflictTestJSON(t, router, http.MethodPost, "/v1/responses", "\xef\xbb\xbf"+`{"model":"a","input":"hi","model":"b"}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("BOM-prefixed duplicate must be rejected, got %d: %s", w.Code, w.Body.String())
	}
}

func TestRejectConflictingRequestFieldsMarksIngressReject(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	var reason any
	router.Use(func(c *gin.Context) {
		c.Next()
		reason, _ = c.Get(ingressRejectReasonContextKey)
	})
	router.Use(RejectConflictingRequestFields())
	router.POST("/v1/responses", func(c *gin.Context) { c.Status(http.StatusOK) })

	w := sendConflictTestJSON(t, router, http.MethodPost, "/v1/responses", `{"model":"a","model":"b"}`)
	if w.Code != http.StatusBadRequest || reason != IngressRejectConflictingRequestFields {
		t.Fatalf("expected 400 with ingress reason %q, got %d reason=%v", IngressRejectConflictingRequestFields, w.Code, reason)
	}
}

func sendConflictTestJSON(t *testing.T, router *gin.Engine, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	return w
}

// conflictReadTrackingBody 记录请求体是否被读取，用于断言快速路径零读取。
type conflictReadTrackingBody struct {
	io.Reader
	read bool
}

func (b *conflictReadTrackingBody) Read(p []byte) (int, error) {
	b.read = true
	return b.Reader.Read(p)
}

func (b *conflictReadTrackingBody) Close() error { return nil }

func TestRejectConflictingRequestFieldsScansDecodedGzip(t *testing.T) {
	for _, tc := range []struct {
		body string
		want int
	}{
		{`{"model":"first","model":"second"}`, http.StatusBadRequest},
		{`{"model":"only","input":"text"}`, http.StatusOK},
	} {
		router, seen := newRequestFieldConflictTestRouter(nil)
		var buffer bytes.Buffer
		writer := gzip.NewWriter(&buffer)
		if _, err := writer.Write([]byte(tc.body)); err != nil {
			t.Fatal(err)
		}
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, "/v1/responses", &buffer)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Content-Encoding", "gzip")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != tc.want {
			t.Fatalf("status = %d, want %d: %s", rec.Code, tc.want, rec.Body.String())
		}
		if tc.want == http.StatusOK && (len(*seen) != 1 || (*seen)[0] != tc.body) {
			t.Fatalf("unexpected decoded body: %v", *seen)
		}
		if tc.want == http.StatusBadRequest && len(*seen) != 0 {
			t.Fatal("duplicate reached handler")
		}
	}
}
