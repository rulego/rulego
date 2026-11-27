package bridge

// 路由注册 SPI（services.RouteContributor）的验收测试。
// 模块自带路由必须拿到与内置路由同一套认证/审计，且同一实例多键注册不能重复注册路由
//（httprouter 对重复路径直接 panic，注册成功本身就是去重生效的证据）。

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	endpointApi "github.com/rulego/rulego/api/types/endpoint"
	"github.com/rulego/rulego/endpoint"
	"github.com/rulego/rulego/server/app"
	"github.com/rulego/rulego/server/services"
)

// routeContribModule 测试模块：Init 把自己注册进容器，RegisterRoutes 挂两个探测路由
type routeContribModule struct {
	keys     []string
	gotCtx   services.RouteContext
	registry []string // 已注册的路径，供断言
}

func (m *routeContribModule) Name() string  { return "routeContrib" }
func (m *routeContribModule) Priority() int { return 99 }

func (m *routeContribModule) Init(ctx *app.ModuleContext) error {
	for _, key := range m.keys {
		if err := ctx.Container.Register(key, m); err != nil {
			return err
		}
	}
	return nil
}

func (m *routeContribModule) Start(context.Context) error { return nil }
func (m *routeContribModule) Stop(context.Context) error  { return nil }
func (m *routeContribModule) started() bool               { return m.gotCtx != nil }

func (m *routeContribModule) RegisterRoutes(ctx services.RouteContext) {
	m.gotCtx = ctx
	base := ctx.ApiBasePath()

	// 仅认证：回显登录态写入的 username
	ctx.Endpoint().GET(endpoint.NewRouter().From(base + "/test-contrib/ping").Process(ctx.AuthWithPermission("", "")).Process(func(_ endpointApi.Router, exchange *endpointApi.Exchange) bool {
		username := exchange.In.GetMsg().Metadata.GetValue("username")
		b, _ := json.Marshal(map[string]string{"username": username})
		exchange.Out.SetBody(b)
		return true
	}).End())
	m.registry = append(m.registry, base+"/test-contrib/ping")
}

func newContribBridge(t *testing.T, requireAuth bool, modules ...app.Module) *Bridge {
	t.Helper()
	cfgContent := "server = :0\ndata_dir = " + filepath.Join(t.TempDir(), "data") + "\n" +
		"default_username = admin\n" +
		"require_auth = " + map[bool]string{true: "true", false: "false"}[requireAuth] + "\n" +
		"[users]\nadmin = admin,2af255ea5618467d914c67a8beeca31d\n"
	cfgFile := filepath.Join(t.TempDir(), "config.conf")
	if err := os.WriteFile(cfgFile, []byte(cfgContent), 0644); err != nil {
		t.Fatal(err)
	}
	application := app.New(
		app.WithConfigFile(cfgFile),
		app.WithModules(modules...),
	)
	br, err := NewBridge(application)
	if err != nil {
		t.Fatalf("NewBridge error: %v", err)
	}
	return br
}

// SPI 注册上下文必须带着正确的 API 前缀与登录态中间件：匿名（require_auth=false）
// 以默认用户放行，回显的 username 证明中间件真的跑了
func TestRouteContributorPing(t *testing.T) {
	mod := &routeContribModule{keys: []string{"test.contrib"}}
	br := newContribBridge(t, false, mod)
	defer br.Stop()

	if !mod.started() {
		t.Fatal("RegisterRoutes 未被调用")
	}
	if !strings.HasSuffix(mod.registry[0], "/api/v1/test-contrib/ping") {
		t.Fatalf("注册路径前缀不对: %s", mod.registry[0])
	}

	code, body := doGet(t, br, "/api/v1/test-contrib/ping")
	if code != http.StatusOK {
		t.Fatalf("GET ping = %d；响应: %s", code, body)
	}
	var payload map[string]string
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("响应不是 JSON: %v；原始: %s", err, body)
	}
	if payload["username"] != "admin" {
		t.Fatalf("登录态未写入 metadata: %v", payload)
	}
}

// require_auth=true 下走完整认证链：无 token 401，登录 token 放行
func TestRouteContributorAuthEnforced(t *testing.T) {
	mod := &routeContribModule{keys: []string{"test.contrib"}}
	br := newContribBridge(t, true, mod)
	defer br.Stop()

	code, _ := doGet(t, br, "/api/v1/test-contrib/ping")
	if code != http.StatusUnauthorized {
		t.Fatalf("无 token GET ping = %d, want 401", code)
	}

	token := loginAndGetToken(t, br)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/test-contrib/ping", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	br.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("带 token GET ping = %d；响应: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"username":"admin"`) {
		t.Fatalf("响应缺登录态: %s", w.Body.String())
	}
}

// 同一实例注册多个容器键只下发一次 RegisterRoutes——重复注册同路径会让 httprouter panic，
// 这里能起来就是去重生效
func TestRouteContributorDedupesMultiKey(t *testing.T) {
	mod := &routeContribModule{keys: []string{"test.contrib.a", "test.contrib.b"}}
	br := newContribBridge(t, false, mod)
	defer br.Stop()

	code, body := doGet(t, br, "/api/v1/test-contrib/ping")
	if code != http.StatusOK {
		t.Fatalf("GET ping = %d；响应: %s", code, body)
	}
}
