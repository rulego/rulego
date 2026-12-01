package endpoint

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/julienschmidt/httprouter"
	"github.com/rulego/rulego/api/types"
	endpointApi "github.com/rulego/rulego/api/types/endpoint"
	"github.com/rulego/rulego/endpoint"
	"github.com/rulego/rulego/server/app"
	"github.com/rulego/rulego/server/config"
)

// newCorsTestConfig 返回带指定 cors_origins 的测试配置（纯函数判定用）。
func newCorsTestConfig(corsOrigins string) *config.Config {
	cfg := config.DefaultConfig()
	cfg.CorsOrigins = corsOrigins
	return &cfg
}

// newCorsTestHandler 走真实装配（NewStandardRestEndpoint，拦截器 + GlobalOPTIONS 均生效）
// 返回可直接 ServeHTTP 的路由器，无需绑定端口。extraRoute 可选注册一条
// share_http_server 形态的业务链路由，用于验证业务面不受管理面收紧影响。
func newCorsTestHandler(t *testing.T, allowCors bool, corsOrigins string, extraRoute ...string) http.Handler {
	t.Helper()
	cfg := config.DefaultConfig()
	cfg.DataDir = filepath.Join(t.TempDir(), "data")
	cfg.AllowCors = allowCors
	cfg.CorsOrigins = corsOrigins
	srv := NewServer(app.NewContainer(), &cfg, types.DefaultLogger())
	ep, err := srv.NewStandardRestEndpoint()
	if err != nil {
		t.Fatalf("NewStandardRestEndpoint error: %v", err)
	}
	for _, path := range extraRoute {
		ep.GET(endpoint.NewRouter().From(path).Process(func(_ endpointApi.Router, exchange *endpointApi.Exchange) bool {
			exchange.Out.SetBody([]byte("ok"))
			return true
		}).End())
	}
	router, ok := ep.(interface{ Router() *httprouter.Router })
	if !ok || router.Router() == nil {
		t.Fatal("rest endpoint exposes no http router")
	}
	return router.Router()
}

// 业务链路由（中间件消费面）保持引擎通配 CORS：规则链 HTTP 端点常被浏览器页面
// 跨源调用，收紧只作用于 /api/v1 管理面，业务面零变化。
func TestBusinessRouteKeepsWildcardCors(t *testing.T) {
	handler := newCorsTestHandler(t, true, "", "/device/data")

	req := httptest.NewRequest(http.MethodGet, "/device/data", nil)
	req.Header.Set("Origin", "http://any.example")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("code = %d, want 200", w.Code)
	}
	if v := w.Header().Get("Access-Control-Allow-Origin"); v != "*" {
		t.Errorf("ACAO = %q, want * (business routes keep wildcard CORS)", v)
	}

	// 业务路由预检同样保持通配
	req2 := httptest.NewRequest(http.MethodOptions, "/device/data", nil)
	req2.Header.Set("Origin", "http://any.example")
	req2.Header.Set("Access-Control-Request-Method", http.MethodPost)
	w2 := httptest.NewRecorder()
	handler.ServeHTTP(w2, req2)
	if w2.Code != http.StatusNoContent {
		t.Fatalf("preflight code = %d, want 204", w2.Code)
	}
	if v := w2.Header().Get("Access-Control-Allow-Origin"); v != "*" {
		t.Errorf("preflight ACAO = %q, want *", v)
	}
}

func TestIsManagementPath(t *testing.T) {
	base := "/api/v1"
	cases := []struct {
		path string
		want bool
	}{
		{"/api/v1", true},
		{"/api/v1/rules", true},
		{"/api/v1/mcp/key", true},
		{"/api/v12/rules", false},
		{"/ui/index.html", false},
		{"/editor/x", false},
		{"/api/v1/", true},
	}
	for _, c := range cases {
		if got := isManagementPath(c.path, base); got != c.want {
			t.Errorf("isManagementPath(%q) = %v, want %v", c.path, got, c.want)
		}
	}
}

func TestOriginAllowed(t *testing.T) {
	s := &Server{config: newCorsTestConfig("")}
	const host = "127.0.0.1:9090"
	cases := []struct {
		name   string
		origin string
		host   string
		want   bool
	}{
		{"empty origin passes", "", host, true},
		{"same origin", "http://127.0.0.1:9090", host, true},
		{"same origin default port", "http://localhost", "localhost", true},
		{"cross origin", "http://evil.example", host, false},
		{"origin null", "null", host, false},
		{"malformed origin", "://bad", host, false},
		{"origin without host", "http://", host, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := s.originAllowed(c.origin, c.host); got != c.want {
				t.Errorf("originAllowed(%q,%q) = %v, want %v", c.origin, c.host, got, c.want)
			}
		})
	}
}

func TestOriginAllowedWithAllowlist(t *testing.T) {
	s := &Server{config: newCorsTestConfig("https://editor.example.com , https://ui.example.com:8080")}
	const host = "127.0.0.1:9090"
	if !s.originAllowed("https://editor.example.com", host) {
		t.Error("allowlisted origin should be allowed")
	}
	if !s.originAllowed("https://ui.example.com:8080", host) {
		t.Error("allowlisted origin with port should be allowed")
	}
	if s.originAllowed("https://evil.example", host) {
		t.Error("non-allowlisted origin should be denied")
	}
	if !s.originAllowed("http://127.0.0.1:9090", host) {
		t.Error("same origin should stay allowed alongside allowlist")
	}
}

func TestOriginAllowedWildcard(t *testing.T) {
	s := &Server{config: newCorsTestConfig("*")}
	if !s.originAllowed("http://evil.example", "127.0.0.1:9090") {
		t.Error("wildcard allowlist should allow any origin")
	}
}

func TestCorsInterceptorAndPreflight(t *testing.T) {
	handler := newCorsTestHandler(t, true, "")
	const api = "/api/v1/rules"

	t.Run("cross origin actual request denied", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, api, nil)
		req.Header.Set("Origin", "http://evil.example")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != http.StatusForbidden {
			t.Fatalf("code = %d, want 403", w.Code)
		}
		if !strings.Contains(w.Body.String(), "origin not allowed") {
			t.Errorf("body = %q, want origin rejection", w.Body.String())
		}
		if v := w.Header().Get("Access-Control-Allow-Origin"); v != "" {
			t.Errorf("ACAO = %q, want empty (must not be readable cross origin)", v)
		}
	})

	t.Run("no origin passes to downstream", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, api, nil)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code == http.StatusForbidden {
			t.Fatal("origin-less request must not be blocked by CORS")
		}
	})

	t.Run("same origin allowed with reflected ACAO", func(t *testing.T) {
		// httptest.NewRequest 默认 Host=example.com，同源即配同源 Origin
		req := httptest.NewRequest(http.MethodGet, api, nil)
		req.Header.Set("Origin", "http://example.com")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code == http.StatusForbidden {
			t.Fatal("same-origin request must not be blocked")
		}
		if v := w.Header().Get("Access-Control-Allow-Origin"); v != "http://example.com" {
			t.Errorf("ACAO = %q, want concrete origin", v)
		}
	})

	t.Run("cross origin preflight denied without CORS headers", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodOptions, api, nil)
		req.Header.Set("Origin", "http://evil.example")
		req.Header.Set("Access-Control-Request-Method", http.MethodPost)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != http.StatusForbidden {
			t.Fatalf("code = %d, want 403", w.Code)
		}
		if v := w.Header().Get("Access-Control-Allow-Origin"); v != "" {
			t.Errorf("ACAO = %q, want empty", v)
		}
	})

	t.Run("same origin preflight reflects origin", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodOptions, api, nil)
		req.Header.Set("Origin", "http://example.com")
		req.Header.Set("Access-Control-Request-Method", http.MethodPost)
		req.Header.Set("Access-Control-Request-Headers", "Content-Type,Authorization")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != http.StatusNoContent {
			t.Fatalf("code = %d, want 204", w.Code)
		}
		if v := w.Header().Get("Access-Control-Allow-Origin"); v != "http://example.com" {
			t.Errorf("ACAO = %q, want concrete origin", v)
		}
		if v := w.Header().Get("Access-Control-Allow-Methods"); v != http.MethodPost {
			t.Errorf("Allow-Methods = %q, want reflected method", v)
		}
		if v := w.Header().Get("Access-Control-Allow-Headers"); v != "Content-Type,Authorization" {
			t.Errorf("Allow-Headers = %q, want reflected headers", v)
		}
	})
}

// allow_cors=false 时业务面不回任何 CORS 头（引擎此时不装通配预检），
// 管理面收紧不能把业务面放开成通配预检。
func TestBusinessRouteNoCorsWhenAllowCorsDisabled(t *testing.T) {
	handler := newCorsTestHandler(t, false, "", "/device/data")

	req := httptest.NewRequest(http.MethodOptions, "/device/data", nil)
	req.Header.Set("Origin", "http://any.example")
	req.Header.Set("Access-Control-Request-Method", http.MethodPost)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if v := w.Header().Get("Access-Control-Allow-Origin"); v != "" {
		t.Errorf("preflight ACAO = %q, want empty (allow_cors=false must not serve wildcard preflight)", v)
	}

	req2 := httptest.NewRequest(http.MethodGet, "/device/data", nil)
	req2.Header.Set("Origin", "http://any.example")
	w2 := httptest.NewRecorder()
	handler.ServeHTTP(w2, req2)
	if v := w2.Header().Get("Access-Control-Allow-Origin"); v != "" {
		t.Errorf("ACAO = %q, want empty", v)
	}
}

// 调试 WS 的来源门禁与 REST 管理面同策略：同源/无 Origin 放行，跨源按 cors_origins。
// 升级层引擎只有布尔语义，拦截发生在 connect 事件（wsOriginAllowed）。
func TestWsOriginGate(t *testing.T) {
	s := &Server{config: newCorsTestConfig("https://editor.example.com")}
	newExchange := func(origin string) *endpointApi.Exchange {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/logs/ws/c/1", nil)
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		return newTestExchangeWithRequest(t, req)
	}
	if !s.wsOriginAllowed(newExchange("")) {
		t.Error("non-browser handshake (no Origin) must pass")
	}
	if !s.wsOriginAllowed(newExchange("http://example.com")) {
		t.Error("same-origin handshake must pass")
	}
	if !s.wsOriginAllowed(newExchange("https://editor.example.com")) {
		t.Error("allowlisted cross-origin handshake must pass")
	}
	if s.wsOriginAllowed(newExchange("http://evil.example")) {
		t.Error("non-allowlisted cross-origin handshake must be rejected")
	}
}

func TestCorsPreflightWithAllowlist(t *testing.T) {
	handler := newCorsTestHandler(t, true, "https://editor.example.com")
	req := httptest.NewRequest(http.MethodOptions, "/api/v1/rules", nil)
	req.Header.Set("Origin", "https://editor.example.com")
	req.Header.Set("Access-Control-Request-Method", http.MethodGet)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusNoContent {
		t.Fatalf("code = %d, want 204", w.Code)
	}
	if v := w.Header().Get("Access-Control-Allow-Origin"); v != "https://editor.example.com" {
		t.Errorf("ACAO = %q, want allowlisted origin", v)
	}

	// 非白名单来源仍拒绝
	req2 := httptest.NewRequest(http.MethodOptions, "/api/v1/rules", nil)
	req2.Header.Set("Origin", "https://other.example.com")
	req2.Header.Set("Access-Control-Request-Method", http.MethodGet)
	w2 := httptest.NewRecorder()
	handler.ServeHTTP(w2, req2)
	if w2.Code != http.StatusForbidden {
		t.Fatalf("code = %d, want 403 for non-allowlisted preflight", w2.Code)
	}
}
