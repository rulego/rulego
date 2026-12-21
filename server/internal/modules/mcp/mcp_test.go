package mcp

import (
	"context"
	"errors"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/rulego/rulego"
	"github.com/rulego/rulego/api/types"
	"github.com/rulego/rulego/server/app"
	"github.com/rulego/rulego/server/config"
	"github.com/rulego/rulego/server/internal/modules/user"
	"github.com/rulego/rulego/server/model"
	"github.com/rulego/rulego/server/services"
	"github.com/rulego/rulego/server/store"
	"github.com/rulego/rulego/utils/str"
)

func TestMcpModuleInterface(t *testing.T) {
	m := New()
	if m.Name() != "mcp" {
		t.Errorf("Name() = %q, want %q", m.Name(), "mcp")
	}
	if m.Priority() != 25 {
		t.Errorf("Priority() = %d, want 25", m.Priority())
	}
}

func TestMcpModuleInitDisabled(t *testing.T) {
	m := New()
	container := app.NewContainer()
	cfg := config.DefaultConfig()
	cfg.MCP.Enable = false
	container.Register("core.config", &cfg)

	ctx := &app.ModuleContext{Container: container, Config: &cfg}
	if err := m.Init(ctx); err != nil {
		t.Fatal(err)
	}

	if _, ok := container.Get(services.KeyMcpService); !ok {
		t.Error("module.mcp.service not registered")
	}
}

func TestMcpModuleStartStop(t *testing.T) {
	m := New()
	if err := m.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := m.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestRegisterTool(t *testing.T) {
	m := New()
	m.cfg = &config.Config{MCP: config.MCPConfig{Enable: true}}
	m.users = make(map[string]*userMcpState)
	m.toolDefs = make(map[string]toolDefEntry)

	err := m.RegisterTool("testuser", "custom_tool", "A custom test tool",
		[]byte(`{"type":"object","properties":{"input":{"type":"string"}}}`),
		func(ctx context.Context, args map[string]interface{}) (string, error) {
			return "custom result: " + str.ToString(args["input"]), nil
		},
	)

	if err != nil {
		t.Fatalf("RegisterTool failed: %v", err)
	}
	if _, ok := m.toolDefs["custom_tool"]; !ok {
		t.Error("custom_tool not found in toolDefs")
	}
}

func TestRegisterTool_Disabled(t *testing.T) {
	m := New()
	m.cfg = &config.Config{MCP: config.MCPConfig{Enable: false}}

	err := m.RegisterTool("testuser", "custom_tool", "desc", nil, nil)
	if err == nil {
		t.Error("expected error when MCP is disabled")
	}
}

func TestRegisterTool_CallTool(t *testing.T) {
	m := New()
	m.cfg = &config.Config{MCP: config.MCPConfig{Enable: true}}
	m.users = make(map[string]*userMcpState)
	m.toolDefs = make(map[string]toolDefEntry)

	_ = m.RegisterTool("testuser", "echo_tool", "Echo input",
		[]byte(`{"type":"object","properties":{"msg":{"type":"string"}},"required":["msg"]}`),
		func(ctx context.Context, args map[string]interface{}) (string, error) {
			return str.ToString(args["msg"]), nil
		},
	)

	// 通过 CallTool 调用
	result, err := m.CallTool(context.Background(), "echo_tool", map[string]interface{}{
		"msg": "hello",
	})
	if err != nil {
		t.Fatalf("CallTool failed: %v", err)
	}
	if result != "hello" {
		t.Errorf("CallTool result = %q, want %q", result, "hello")
	}
}

func TestRegisterTool_ListDefinitions(t *testing.T) {
	m := New()
	m.cfg = &config.Config{MCP: config.MCPConfig{Enable: true}}
	m.users = make(map[string]*userMcpState)
	m.toolDefs = make(map[string]toolDefEntry)

	_ = m.RegisterTool("testuser", "tool_a", "Tool A", nil,
		func(ctx context.Context, args map[string]interface{}) (string, error) { return "a", nil },
	)
	_ = m.RegisterTool("testuser", "tool_b", "Tool B", nil,
		func(ctx context.Context, args map[string]interface{}) (string, error) { return "b", nil },
	)

	defs, err := m.ListToolDefinitions()
	if err != nil {
		t.Fatalf("ListToolDefinitions failed: %v", err)
	}
	if len(defs) != 2 {
		t.Errorf("ListToolDefinitions returned %d defs, want 2", len(defs))
	}
}

type stubUserAdmin struct {
	roles map[string][]string
}

func (s *stubUserAdmin) List() []model.User                     { return nil }
func (s *stubUserAdmin) Get(username string) (model.User, bool) { return model.User{}, false }
func (s *stubUserAdmin) Save(user model.User) error             { return nil }
func (s *stubUserAdmin) Delete(username string) error           { return nil }
func (s *stubUserAdmin) RolesOf(username string) []string       { return s.roles[username] }

// mcpAuthorize 走与 REST 同一套授权器：viewer 拒写、admin 放行；
// 宿主未注册授权器（嵌入模式）时放行
func TestMcpAuthorize(t *testing.T) {
	m := New()
	m.container = app.NewContainer()
	m.container.Register(services.KeyAuthorizer, user.NewDefaultAuthorizer())
	m.container.Register(services.KeyUserAdmin, &stubUserAdmin{
		roles: map[string][]string{"viewer1": {"viewer"}, "admin1": {"admin"}},
	})
	if err := m.mcpAuthorize("viewer1", "rule", "write"); err == nil {
		t.Error("viewer should be denied on rule:write")
	}
	if err := m.mcpAuthorize("admin1", "rule", "delete"); err != nil {
		t.Errorf("admin should pass rule:delete, got %v", err)
	}

	bare := New()
	bare.container = app.NewContainer()
	if err := bare.mcpAuthorize("anyone", "rule", "delete"); err != nil {
		t.Errorf("no authorizer registered should allow, got %v", err)
	}
}

var errStubEngine = errors.New("stub engine error")

type stubEngineManager struct {
	calls int
	ue    services.UserEngine
}

func (s *stubEngineManager) GetOrCreate(username string) (services.UserEngine, error) {
	s.calls++
	if s.ue != nil {
		return s.ue, nil
	}
	return nil, errStubEngine
}
func (s *stubEngineManager) Get(username string) (services.UserEngine, bool) { return nil, false }
func (s *stubEngineManager) InitUserEngines() error                          { return nil }
func (s *stubEngineManager) Remove(username string) error                    { return nil }
func (s *stubEngineManager) Stop()                                           {}
func (s *stubEngineManager) PropagateGlobal(newGlobal map[string]string, changedKeys []string) services.GlobalReloadResult {
	return services.GlobalReloadResult{}
}

func newAuthorizerTestModule() (*Module, *stubEngineManager) {
	m := New()
	m.container = app.NewContainer()
	m.container.Register(services.KeyAuthorizer, user.NewDefaultAuthorizer())
	m.container.Register(services.KeyUserAdmin, &stubUserAdmin{
		roles: map[string][]string{
			"viewer1": {"viewer"},
			"editor1": {"editor"},
			"admin1":  {"admin"},
		},
	})
	em := &stubEngineManager{}
	m.engineMgr = em
	return m, em
}

func ctxWithUsername(username string) context.Context {
	return context.WithValue(context.Background(), usernameKey, username)
}

// 组件工具会直接执行节点（exec/restApiCall 等）：viewer 必须被拒，editor/admin 放行
func TestComponentToolHandlerAuthorize(t *testing.T) {
	m, em := newAuthorizerTestModule()
	handler := m.componentToolHandler("exec")

	if _, err := handler(context.Background(), mcp.CallToolRequest{}); err == nil {
		t.Error("missing username in context should be rejected")
	}

	_, err := handler(ctxWithUsername("viewer1"), mcp.CallToolRequest{})
	var pe *user.PermissionError
	if !errors.As(err, &pe) {
		t.Errorf("viewer should be denied with PermissionError, got %v", err)
	}
	if em.calls != 0 {
		t.Errorf("viewer denied before engine lookup, GetOrCreate called %d times", em.calls)
	}

	for _, u := range []string{"editor1", "admin1"} {
		em.calls = 0
		if _, err := handler(ctxWithUsername(u), mcp.CallToolRequest{}); !errors.Is(err, errStubEngine) {
			t.Errorf("%s should pass authorization gate, got %v", u, err)
		}
		if em.calls != 1 {
			t.Errorf("%s: GetOrCreate called %d times, want 1", u, em.calls)
		}
	}
}

// 嵌入模式未注册授权器时保持放行（与管理面工具一致）
func TestComponentToolHandlerNoAuthorizer(t *testing.T) {
	m := New()
	m.container = app.NewContainer()
	em := &stubEngineManager{}
	m.engineMgr = em

	if _, err := m.componentToolHandler("exec")(ctxWithUsername("anyone"), mcp.CallToolRequest{}); !errors.Is(err, errStubEngine) {
		t.Errorf("no authorizer registered should pass gate, got %v", err)
	}
}

// 链工具执行规则链，与 execute_rule_chain 同权限要求
func TestRuleChainToolHandlerAuthorize(t *testing.T) {
	m, em := newAuthorizerTestModule()
	handler := m.ruleChainToolHandler("chain1")

	if _, err := handler(context.Background(), mcp.CallToolRequest{}); err == nil {
		t.Error("missing username in context should be rejected")
	}

	_, err := handler(ctxWithUsername("viewer1"), mcp.CallToolRequest{})
	var pe *user.PermissionError
	if !errors.As(err, &pe) {
		t.Errorf("viewer should be denied with PermissionError, got %v", err)
	}
	if em.calls != 0 {
		t.Errorf("viewer denied before engine lookup, GetOrCreate called %d times", em.calls)
	}

	for _, u := range []string{"editor1", "admin1"} {
		em.calls = 0
		if _, err := handler(ctxWithUsername(u), mcp.CallToolRequest{}); !errors.Is(err, errStubEngine) {
			t.Errorf("%s should pass authorization gate, got %v", u, err)
		}
		if em.calls != 1 {
			t.Errorf("%s: GetOrCreate called %d times, want 1", u, em.calls)
		}
	}
}

func TestRuleChainToolHandlerNoAuthorizer(t *testing.T) {
	m := New()
	m.container = app.NewContainer()
	em := &stubEngineManager{}
	m.engineMgr = em

	if _, err := m.ruleChainToolHandler("chain1")(ctxWithUsername("anyone"), mcp.CallToolRequest{}); !errors.Is(err, errStubEngine) {
		t.Errorf("no authorizer registered should pass gate, got %v", err)
	}
}

type stubUserEngine struct {
	ruleConfig types.Config
}

func (s *stubUserEngine) Pool() *rulego.RuleGo                              { return nil }
func (s *stubUserEngine) RuleConfig() types.Config                          { return s.ruleConfig }
func (s *stubUserEngine) RuleStore() store.RuleStore                        { return nil }
func (s *stubUserEngine) GetEngine(chainId string) (types.RuleEngine, bool) { return nil, false }
func (s *stubUserEngine) ReconcileInstances(chainId string, def []byte, reload map[string]bool) map[string]error {
	return nil
}
func (s *stubUserEngine) StopChain(chainId string)            {}
func (s *stubUserEngine) SetMainChainId(chainId string) error { return nil }
func (s *stubUserEngine) Username() string                    { return "" }
func (s *stubUserEngine) SaveSetting(key, value string) error { return nil }
func (s *stubUserEngine) GetSetting(key string) string        { return "" }

// 报告的攻击路径：分组 ops = components,exec 会把 exec 注册成 MCP 工具，
// viewer 调用该工具必须被判权拒绝，且不进入引擎查询/节点执行
func TestGroupComponentToolViewerDenied(t *testing.T) {
	m := New()
	m.cfg = &config.Config{
		MCP: config.MCPConfig{
			Enable: true,
			Groups: map[string]string{"ops": "components,exec"},
		},
	}
	m.initGroups()
	m.container = app.NewContainer()
	m.container.Register(services.KeyAuthorizer, user.NewDefaultAuthorizer())
	m.container.Register(services.KeyUserAdmin, &stubUserAdmin{
		roles: map[string][]string{"viewer1": {"viewer"}},
	})
	em := &stubEngineManager{ue: &stubUserEngine{ruleConfig: rulego.NewConfig()}}
	m.engineMgr = em

	state, err := m.getOrCreateGroupState("viewer1", "ops")
	if err != nil {
		t.Fatalf("getOrCreateGroupState: %v", err)
	}
	tool := state.mcpServer.GetTool("exec")
	if tool == nil {
		t.Fatal("exec tool not registered in group ops")
	}
	callsAfterBuild := em.calls

	_, err = tool.Handler(ctxWithUsername("viewer1"), mcp.CallToolRequest{})
	var pe *user.PermissionError
	if !errors.As(err, &pe) {
		t.Errorf("viewer should be denied executing exec via group, got %v", err)
	}
	if em.calls != callsAfterBuild {
		t.Errorf("denied call should not touch engine manager: calls %d -> %d", callsAfterBuild, em.calls)
	}
}

type stubChainCatalog struct {
	lastUsername string
}

func (s *stubChainCatalog) List(username, keywords string, root *bool, disabled *bool, category string, size, page int) ([]types.RuleChain, int, error) {
	s.lastUsername = username
	return nil, 0, nil
}
func (s *stubChainCatalog) Get(username, chainId string) ([]byte, error) { return nil, nil }
func (s *stubChainCatalog) GetAsRuleChain(username, chainId string) (types.RuleChain, error) {
	return types.RuleChain{}, nil
}

// 带 username 的调用不得回退到全局 toolDefs 里其他用户的闭包
func TestCallToolDoesNotFallbackToOtherUsersHandler(t *testing.T) {
	m := New()
	m.cfg = &config.Config{MCP: config.MCPConfig{Enable: true}}
	called := false
	if err := m.RegisterTool("admin1", "admin_only_tool", "admin tool", nil,
		func(ctx context.Context, args map[string]interface{}) (string, error) {
			called = true
			return "admin secret", nil
		}); err != nil {
		t.Fatal(err)
	}

	if _, err := m.CallTool(ctxWithUsername("editor1"), "admin_only_tool", nil); err == nil {
		t.Fatal("editor1 should not reach admin1's tool handler")
	}
	if called {
		t.Fatal("admin1's tool handler ran for editor1")
	}
	// 无 username 的旧调用仍走全局回退
	if out, err := m.CallTool(context.Background(), "admin_only_tool", nil); err != nil || out != "admin secret" {
		t.Fatalf("legacy unscoped CallTool = (%q, %v), want (\"admin secret\", nil)", out, err)
	}
}

// 运行期创建的用户首次经 CallTool 调用管理工具时按需装载，且 handler 绑定到调用方租户
func TestCallToolLazilyLoadsToolsScopedToCaller(t *testing.T) {
	m := New()
	m.cfg = &config.Config{MCP: config.MCPConfig{Enable: true}}
	catalog := &stubChainCatalog{}
	m.catalog = catalog

	if _, err := m.CallTool(ctxWithUsername("editor1"), "list_rule_chains", map[string]interface{}{}); err != nil {
		t.Fatalf("CallTool for runtime user: %v", err)
	}
	if catalog.lastUsername != "editor1" {
		t.Errorf("list_rule_chains operated on %q, want editor1", catalog.lastUsername)
	}
}
