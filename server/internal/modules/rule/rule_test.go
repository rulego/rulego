package rule

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/rulego/rulego/api/types"
	endpointapi "github.com/rulego/rulego/api/types/endpoint"
	rulegoendpoint "github.com/rulego/rulego/endpoint"
	"github.com/rulego/rulego/endpoint/impl"
	rulegoengine "github.com/rulego/rulego/engine"
	"github.com/rulego/rulego/server/app"
	"github.com/rulego/rulego/server/config"
	"github.com/rulego/rulego/server/internal/constants"
	"github.com/rulego/rulego/server/internal/modules/runlog"
	"github.com/rulego/rulego/server/internal/store/filestore"
	"github.com/rulego/rulego/server/model"
	"github.com/rulego/rulego/server/services"
	"github.com/rulego/rulego/server/store"
)

func setupRuleModule(t *testing.T) (*Module, *app.Container) {
	t.Helper()
	return setupRuleModuleWith(t, nil)
}

// setupRuleModuleWith 建模块实例；configure 在模块 Init 前改配置、往容器注册服务
func setupRuleModuleWith(t *testing.T, configure func(cfg *config.Config, container *app.Container)) (*Module, *app.Container) {
	t.Helper()
	tmpDir := t.TempDir()
	cfg := config.Config{DataDir: tmpDir, DefaultUsername: "admin"}
	cfg.InitUserMap()

	container := app.NewContainer()
	logger := types.DefaultLogger()
	provider := filestore.NewFileStoreProvider(cfg, logger)
	container.Register("store.provider", store.StoreProvider(provider))
	if configure != nil {
		configure(&cfg, container)
	}

	ctx := &app.ModuleContext{Container: container, Config: &cfg, Logger: logger}

	m := New()
	if err := m.Init(ctx); err != nil {
		t.Fatalf("Init: %v", err)
	}
	return m, container
}

func TestRuleModule_Interface(t *testing.T) {
	m := New()
	if m.Name() != "rule" {
		t.Errorf("Name() = %q, want %q", m.Name(), "rule")
	}
	if m.Priority() != 30 {
		t.Errorf("Priority() = %d, want 30", m.Priority())
	}
}

func TestRuleModule_Init(t *testing.T) {
	m, container := setupRuleModule(t)
	_, _ = m, container

	if _, ok := container.Get(services.KeyRuleCatalog); !ok {
		t.Error("KeyRuleCatalog not registered")
	}
	if _, ok := container.Get(services.KeyRuleExecutor); !ok {
		t.Error("KeyRuleExecutor not registered")
	}
	if _, ok := container.Get(services.KeyRuleManager); !ok {
		t.Error("KeyRuleManager not registered")
	}
	if _, ok := container.Get(services.KeyEngineManager); !ok {
		t.Error("KeyEngineManager not registered")
	}
}

func TestRuleModule_StartStop(t *testing.T) {
	m, _ := setupRuleModule(t)

	if err := m.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := m.Stop(context.Background()); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}

func TestRuleModule_List_Empty(t *testing.T) {
	m, _ := setupRuleModule(t)
	if err := m.Start(context.Background()); err != nil {
		t.Fatal(err)
	}

	chains, total, err := m.List("admin", "", nil, nil, "", 20, 1)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if total != 0 {
		t.Errorf("total = %d, want 0", total)
	}
	if chains != nil && len(chains) != 0 {
		t.Errorf("chains should be empty, got %d", len(chains))
	}
}

func TestRuleModule_ChainStats(t *testing.T) {
	m, _ := setupRuleModule(t)
	if err := m.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	ue, err := m.getUserEngine("admin")
	if err != nil {
		t.Fatal(err)
	}
	save := func(id, dsl string) {
		t.Helper()
		if err := ue.RuleStore().Save("admin", id, []byte(dsl)); err != nil {
			t.Fatalf("Save(%s): %v", id, err)
		}
	}
	save("c1", `{"ruleChain":{"id":"c1","name":"C1","root":true,"additionalInfo":{"category":"ops"}},"metadata":{"nodes":[]}}`)
	save("c2", `{"ruleChain":{"id":"c2","name":"C2","disabled":true,"additionalInfo":{"category":"ops"}},"metadata":{"nodes":[]}}`)
	save("sys", `{"ruleChain":{"id":"sys","name":"S","additionalInfo":{"systemAgent":true,"category":"sys"}},"metadata":{"nodes":[]}}`)

	stats, err := m.ChainStats("admin")
	if err != nil {
		t.Fatalf("ChainStats: %v", err)
	}
	if stats.Total != 2 || stats.Deployed != 1 || stats.Disabled != 1 || stats.Root != 1 || stats.Sub != 1 {
		t.Errorf("stats = %+v", stats)
	}
	if stats.Categories["ops"] != 2 || len(stats.Categories) != 1 {
		t.Errorf("categories = %v, want ops=2", stats.Categories)
	}
}

func TestRuleModule_Get_NotFound(t *testing.T) {
	m, _ := setupRuleModule(t)
	if err := m.Start(context.Background()); err != nil {
		t.Fatal(err)
	}

	_, err := m.Get("admin", "nonexistent")
	if err == nil {
		t.Error("Get with nonexistent chain should return error")
	}
}

func TestRuleModule_Execute_ChainNotFound(t *testing.T) {
	m, _ := setupRuleModule(t)
	if err := m.Start(context.Background()); err != nil {
		t.Fatal(err)
	}

	msg := types.NewMsg(0, "TEST", types.JSON, types.NewMetadata(), `{"test":true}`)
	err := m.Execute("admin", "nonexistent-chain", msg)
	if err == nil {
		t.Error("Execute with nonexistent chain should return error")
	}
}

func TestRuleModule_Delete_Nonexistent(t *testing.T) {
	m, _ := setupRuleModule(t)
	if err := m.Start(context.Background()); err != nil {
		t.Fatal(err)
	}

	err := m.Delete("admin", "nonexistent")
	if err == nil {
		t.Error("Delete nonexistent should return error")
	}
}

func TestRuleModule_SaveBaseInfo_EmptyChainId(t *testing.T) {
	m, _ := setupRuleModule(t)
	if err := m.Start(context.Background()); err != nil {
		t.Fatal(err)
	}

	err := m.SaveBaseInfo("admin", "", types.RuleChainBaseInfo{})
	if err == nil {
		t.Error("SaveBaseInfo with empty chainId should return error")
	}
}

func TestRuleModule_SaveConfiguration_EmptyChainId(t *testing.T) {
	m, _ := setupRuleModule(t)
	if err := m.Start(context.Background()); err != nil {
		t.Fatal(err)
	}

	err := m.SaveConfiguration("admin", "", "key", "value")
	if err == nil {
		t.Error("SaveConfiguration with empty chainId should return error")
	}
}

func TestRuleModule_SaveConfiguration_ChainNotFound(t *testing.T) {
	m, _ := setupRuleModule(t)
	if err := m.Start(context.Background()); err != nil {
		t.Fatal(err)
	}

	err := m.SaveConfiguration("admin", "nonexistent", "key", "value")
	if err == nil {
		t.Error("SaveConfiguration with nonexistent chain should return error")
	}
}

const raceChainDef = `{
	"ruleChain": {"id": "race-chain", "name": "Race Chain"},
	"metadata": {"nodes": [], "connections": []}
}`

// 并发保存与 DSL 快照读取（模拟消息执行路径的 Definition 读取），-race 下应无数据竞争。
func TestRuleModule_SaveConfiguration_ConcurrentNoRace(t *testing.T) {
	m, _ := setupRuleModule(t)
	if err := m.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := m.SaveAndLoad("admin", "race-chain", []byte(raceChainDef)); err != nil {
		t.Fatal(err)
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 200; i++ {
			engine, ok := m.GetEngine("admin", "race-chain")
			if !ok {
				t.Error("engine missing during concurrent save")
				return
			}
			_ = engine.DSL()
			_ = m.isSystemAgentEngine(engine)
		}
	}()
	for i := 0; i < 50; i++ {
		if err := m.SaveConfiguration("admin", "race-chain", "counter", i); err != nil {
			t.Fatalf("SaveConfiguration: %v", err)
		}
	}
	<-done

	def, err := m.Get("admin", "race-chain")
	if err != nil {
		t.Fatal(err)
	}
	var parsed map[string]interface{}
	if err := json.Unmarshal(def, &parsed); err != nil {
		t.Fatal(err)
	}
	rc, _ := parsed["ruleChain"].(map[string]interface{})
	cfg, _ := rc["configuration"].(map[string]interface{})
	if cfg == nil || cfg["counter"] == nil {
		t.Error("configuration not persisted")
	}
}

func TestRuleModule_SaveBaseInfo_ConcurrentNoRace(t *testing.T) {
	m, _ := setupRuleModule(t)
	if err := m.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := m.SaveAndLoad("admin", "race-chain", []byte(raceChainDef)); err != nil {
		t.Fatal(err)
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 200; i++ {
			engine, ok := m.GetEngine("admin", "race-chain")
			if !ok {
				t.Error("engine missing during concurrent save")
				return
			}
			_ = engine.DSL()
			_ = m.isSystemAgentEngine(engine)
		}
	}()
	for i := 0; i < 50; i++ {
		baseInfo := types.RuleChainBaseInfo{
			ID:             "race-chain",
			Name:           fmt.Sprintf("Race Chain %d", i),
			Root:           true,
			AdditionalInfo: map[string]interface{}{"seq": i},
		}
		if err := m.SaveBaseInfo("admin", "race-chain", baseInfo); err != nil {
			t.Fatalf("SaveBaseInfo: %v", err)
		}
	}
	<-done

	def, err := m.Get("admin", "race-chain")
	if err != nil {
		t.Fatal(err)
	}
	var parsed map[string]interface{}
	if err := json.Unmarshal(def, &parsed); err != nil {
		t.Fatal(err)
	}
	rc, _ := parsed["ruleChain"].(map[string]interface{})
	if name, _ := rc["name"].(string); name != "Race Chain 49" {
		t.Errorf("final name = %q, want %q", name, "Race Chain 49")
	}
}

func TestRuleModule_GetRuleConfig_NoUser(t *testing.T) {
	m, _ := setupRuleModule(t)
	if err := m.Start(context.Background()); err != nil {
		t.Fatal(err)
	}

	rc := m.GetRuleConfig("nonexistent")
	// 用户不存在时应返回空配置
	_ = rc
}

func TestRuleModule_GetSetting_NoUser(t *testing.T) {
	m, _ := setupRuleModule(t)
	if err := m.Start(context.Background()); err != nil {
		t.Fatal(err)
	}

	v := m.GetSetting("nonexistent", "some-key")
	if v != "" {
		t.Errorf("GetSetting for nonexistent user should return empty, got %q", v)
	}
}

func TestRuleModule_isSystemAgent(t *testing.T) {
	m := &Module{}
	tests := []struct {
		name string
		rc   types.RuleChain
		want bool
	}{
		{"system agent", types.RuleChain{RuleChain: types.RuleChainBaseInfo{AdditionalInfo: map[string]interface{}{constants.KeySystemAgent: true}}}, true},
		{"not system", types.RuleChain{RuleChain: types.RuleChainBaseInfo{AdditionalInfo: map[string]interface{}{constants.KeySystemAgent: false}}}, false},
		{"nil info", types.RuleChain{RuleChain: types.RuleChainBaseInfo{AdditionalInfo: nil}}, false},
		{"no key", types.RuleChain{RuleChain: types.RuleChainBaseInfo{AdditionalInfo: map[string]interface{}{"other": true}}}, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := m.isSystemAgent(tt.rc); got != tt.want {
				t.Errorf("isSystemAgent() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestRuleModule_SaveAndLoad(t *testing.T) {
	m, _ := setupRuleModule(t)
	if err := m.Start(context.Background()); err != nil {
		t.Fatal(err)
	}

	chainDef := `{
		"ruleChain": {
			"id": "test-chain-1",
			"name": "Test Chain"
		},
		"metadata": {
			"nodes": [],
			"connections": []
		}
	}`

	err := m.SaveAndLoad("admin", "test-chain-1", []byte(chainDef))
	if err != nil {
		t.Fatalf("SaveAndLoad: %v", err)
	}

	// 验证能获取到
	def, err := m.Get("admin", "test-chain-1")
	if err != nil {
		t.Fatalf("Get after SaveAndLoad: %v", err)
	}
	if len(def) == 0 {
		t.Error("Get should return non-empty definition")
	}

	// 验证 List 能看到
	chains, total, err := m.List("admin", "", nil, nil, "", 20, 1)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if total != 1 {
		t.Errorf("total = %d, want 1", total)
	}
	if len(chains) != 1 {
		t.Fatalf("chains count = %d, want 1", len(chains))
	}
	if chains[0].RuleChain.ID != "test-chain-1" {
		t.Errorf("chain ID = %q, want %q", chains[0].RuleChain.ID, "test-chain-1")
	}
}

func TestRuleModule_DeployUndeploy(t *testing.T) {
	m, _ := setupRuleModule(t)
	if err := m.Start(context.Background()); err != nil {
		t.Fatal(err)
	}

	chainDef := `{
		"ruleChain": {"id": "deploy-test", "name": "Deploy Test"},
		"metadata": {"nodes": [], "connections": []}
	}`
	if err := m.SaveAndLoad("admin", "deploy-test", []byte(chainDef)); err != nil {
		t.Fatalf("SaveAndLoad: %v", err)
	}

	// Undeploy
	if err := m.Undeploy("admin", "deploy-test"); err != nil {
		t.Fatalf("Undeploy: %v", err)
	}

	// 重新 Deploy
	if err := m.Deploy("admin", "deploy-test"); err != nil {
		t.Fatalf("Deploy: %v", err)
	}
}

// 部署失败的保存不得落库:坏 DSL(未注册组件)被拒后,存储保持旧链,
// 重启不会加载坏链;引擎内旧链不受影响
func TestRuleModule_SaveAndLoad_RejectsBadDSLWithoutPollutingStore(t *testing.T) {
	m, _ := setupRuleModule(t)
	if err := m.Start(context.Background()); err != nil {
		t.Fatal(err)
	}

	good := `{
		"ruleChain": {"id": "pollute-test", "name": "Good"},
		"metadata": {"nodes": [], "connections": []}
	}`
	if err := m.SaveAndLoad("admin", "pollute-test", []byte(good)); err != nil {
		t.Fatalf("SaveAndLoad good: %v", err)
	}

	bad := `{
		"ruleChain": {"id": "pollute-test", "name": "Bad"},
		"metadata": {"nodes": [{"id": "n1", "type": "no.such.component", "name": "ghost"}], "connections": []}
	}`
	if err := m.SaveAndLoad("admin", "pollute-test", []byte(bad)); err == nil {
		t.Fatal("SaveAndLoad with unregistered component should fail")
	}

	def, err := m.Get("admin", "pollute-test")
	if err != nil {
		t.Fatalf("Get after rejected save: %v", err)
	}
	if strings.Contains(string(def), "no.such.component") {
		t.Error("rejected save polluted store: ghost node persisted")
	}
	if !strings.Contains(string(def), `"Good"`) {
		t.Errorf("store should keep previous good chain, got: %s", def)
	}
}

// disabled DSL 的 SaveAndLoad 必须成功：市场安装、新建不上线存的都是 disabled 链，
// 落库前的构建校验不能把「不上线」当成构建错误拦下。校验副本归一 disabled，落库保持原样
func TestRuleModule_SaveAndLoad_DisabledChainStores(t *testing.T) {
	m, _ := setupRuleModule(t)
	if err := m.Start(context.Background()); err != nil {
		t.Fatal(err)
	}

	chainDef := `{
		"ruleChain": {"id": "disabled-store", "name": "Disabled Store", "disabled": true},
		"metadata": {"nodes": [{"id": "n1", "type": "jsFilter", "name": "n1"}], "connections": []}
	}`
	if err := m.SaveAndLoad("admin", "disabled-store", []byte(chainDef)); err != nil {
		t.Fatalf("SaveAndLoad disabled chain: %v", err)
	}

	def, err := m.Get("admin", "disabled-store")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	var saved types.RuleChain
	if err := json.Unmarshal(def, &saved); err != nil {
		t.Fatal(err)
	}
	if !saved.RuleChain.Disabled {
		t.Error("disabled flag should persist unchanged")
	}
	if _, inPool := m.GetEngine("admin", "disabled-store"); inPool {
		t.Error("disabled chain must not enter the engine pool on save")
	}
	if err := m.Deploy("admin", "disabled-store"); err != nil {
		t.Fatalf("Deploy after save: %v", err)
	}
}

// 已下线的链不在引擎池：基础信息/链配置保存必须落在存储 DSL 副本上，
// 保留全部节点与下线状态，不能按新链重建清空并悄悄上线
func TestRuleModule_SaveBaseInfo_UndeployedChain(t *testing.T) {
	m, _ := setupRuleModule(t)
	if err := m.Start(context.Background()); err != nil {
		t.Fatal(err)
	}

	chainDef := `{
		"ruleChain": {"id": "offline-base", "name": "Offline Base"},
		"metadata": {"nodes": [{"id": "n1", "type": "jsFilter", "name": "keep-me"}], "connections": []}
	}`
	if err := m.SaveAndLoad("admin", "offline-base", []byte(chainDef)); err != nil {
		t.Fatalf("SaveAndLoad: %v", err)
	}
	if err := m.Undeploy("admin", "offline-base"); err != nil {
		t.Fatalf("Undeploy: %v", err)
	}

	if err := m.SaveBaseInfo("admin", "offline-base", types.RuleChainBaseInfo{Name: "Renamed"}); err != nil {
		t.Fatalf("SaveBaseInfo on undeployed chain: %v", err)
	}
	if err := m.SaveConfiguration("admin", "offline-base", "myVar", "v1"); err != nil {
		t.Fatalf("SaveConfiguration on undeployed chain: %v", err)
	}

	def, err := m.Get("admin", "offline-base")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	var saved types.RuleChain
	if err := json.Unmarshal(def, &saved); err != nil {
		t.Fatalf("unmarshal saved def: %v", err)
	}
	if saved.RuleChain.Name != "Renamed" {
		t.Errorf("name = %q, want Renamed", saved.RuleChain.Name)
	}
	if len(saved.Metadata.Nodes) != 1 || saved.Metadata.Nodes[0].Id != "n1" {
		t.Errorf("nodes = %v, want single node n1 to survive", saved.Metadata.Nodes)
	}
	if v, ok := saved.RuleChain.Configuration["myVar"]; !ok || v != "v1" {
		t.Errorf("configuration[myVar] = %v,%v want v1", v, ok)
	}
	if !saved.RuleChain.Disabled {
		t.Error("chain should stay disabled after base info / configuration save")
	}
	if _, ok := m.GetEngine("admin", "offline-base"); ok {
		t.Error("chain should not be redeployed by base info / configuration save")
	}
}

// /base 新建链按 disabled 决定是否部署：缺省/false 保持建即部署，true 只落库
func TestRuleModule_SaveBaseInfo_NewChainRespectsDisabled(t *testing.T) {
	m, _ := setupRuleModule(t)
	if err := m.Start(context.Background()); err != nil {
		t.Fatal(err)
	}

	// 旧客户端不传 disabled：保持建即部署
	if err := m.SaveBaseInfo("admin", "fresh-online", types.RuleChainBaseInfo{Name: "Fresh"}); err != nil {
		t.Fatalf("SaveBaseInfo new chain: %v", err)
	}
	if _, ok := m.GetEngine("admin", "fresh-online"); !ok {
		t.Error("new chain with disabled=false should be deployed")
	}
	def, err := m.Get("admin", "fresh-online")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	var saved types.RuleChain
	if err := json.Unmarshal(def, &saved); err != nil {
		t.Fatalf("unmarshal saved def: %v", err)
	}
	if saved.RuleChain.Disabled {
		t.Error("new chain with disabled=false should not be stored disabled")
	}

	// 显式 disabled=true：只落库不进引擎池，Deploy 后才可执行
	if err := m.SaveBaseInfo("admin", "fresh-offline", types.RuleChainBaseInfo{Name: "Fresh Offline", Disabled: true}); err != nil {
		t.Fatalf("SaveBaseInfo disabled chain: %v", err)
	}
	def, err = m.Get("admin", "fresh-offline")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	saved = types.RuleChain{}
	if err := json.Unmarshal(def, &saved); err != nil {
		t.Fatalf("unmarshal saved def: %v", err)
	}
	if !saved.RuleChain.Disabled {
		t.Error("new chain with disabled=true should be stored disabled")
	}
	if _, ok := m.GetEngine("admin", "fresh-offline"); ok {
		t.Error("disabled new chain should not enter the engine pool")
	}
	if err := m.Deploy("admin", "fresh-offline"); err != nil {
		t.Fatalf("Deploy after create: %v", err)
	}
}

func TestRuleModule_ExecuteOnDeployedChain(t *testing.T) {
	m, _ := setupRuleModule(t)
	if err := m.Start(context.Background()); err != nil {
		t.Fatal(err)
	}

	chainDef := `{
		"ruleChain": {"id": "exec-chain", "name": "Exec Chain"},
		"metadata": {"nodes": [], "connections": []}
	}`
	if err := m.SaveAndLoad("admin", "exec-chain", []byte(chainDef)); err != nil {
		t.Fatal(err)
	}

	msg := types.NewMsg(0, "TEST", types.JSON, types.NewMetadata(), `{"hello":"world"}`)
	if err := m.Execute("admin", "exec-chain", msg); err != nil {
		t.Fatalf("Execute on deployed chain: %v", err)
	}
}

func TestRuleModule_Delete_SystemAgent(t *testing.T) {
	m, _ := setupRuleModule(t)
	if err := m.Start(context.Background()); err != nil {
		t.Fatal(err)
	}

	chainDef := `{
		"ruleChain": {
			"id": "system-agent-1",
			"name": "System Agent",
			"additionalInfo": {"systemAgent": true}
		},
		"metadata": {"nodes": [], "connections": []}
	}`
	if err := m.SaveAndLoad("admin", "system-agent-1", []byte(chainDef)); err != nil {
		t.Fatal(err)
	}

	err := m.Delete("admin", "system-agent-1")
	if err == nil {
		t.Error("Delete system agent should return error")
	}
}

// TestRuleModule_SaveAndLoad_StripsSystemAgentFromUserNamespace 验证非 DefaultUsername
// 命名空间的调用者无法通过 SaveAndLoad 注入 systemAgent 标记（防止伪装不可删除链）。
func TestRuleModule_SaveAndLoad_StripsSystemAgentFromUserNamespace(t *testing.T) {
	m, _ := setupRuleModule(t)
	if err := m.Start(context.Background()); err != nil {
		t.Fatal(err)
	}

	// 模拟普通用户命名空间（DefaultUsername="admin"，使用 "tenant-1" 区分）
	chainDef := `{
		"ruleChain": {
			"id": "poison-chain",
			"name": "Poison",
			"additionalInfo": {"systemAgent": true}
		},
		"metadata": {"nodes": [], "connections": []}
	}`
	if err := m.SaveAndLoad("tenant-1", "poison-chain", []byte(chainDef)); err != nil {
		t.Fatalf("SaveAndLoad: %v", err)
	}

	// 保存后读取定义：systemAgent 标记应已被剥离
	raw, err := m.Get("tenant-1", "poison-chain")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	var def types.RuleChain
	if err := json.Unmarshal(raw, &def); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if _, ok := def.RuleChain.GetAdditionalInfo(constants.KeySystemAgent); ok {
		t.Error("systemAgent marker should be stripped for non-default namespace")
	}

	// 剥离后该链应可被删除（非系统智能体）
	if err := m.Delete("tenant-1", "poison-chain"); err != nil {
		t.Errorf("Delete should succeed after stripping systemAgent, got: %v", err)
	}
}

// TestRuleModule_SystemAgentDiskDirProtection 验证磁盘模板（无 systemAgent 标记）
// 重装链后：标记自动补回，Undeploy/Delete 被拒绝，链保持可执行。
func TestRuleModule_SystemAgentDiskDirProtection(t *testing.T) {
	m, _ := setupRuleModule(t)
	if err := m.Start(context.Background()); err != nil {
		t.Fatal(err)
	}

	agentDir := filepath.Join(m.cfg.DataDir, constants.DirSystemAgents, "_assistant")
	if err := os.MkdirAll(agentDir, 0755); err != nil {
		t.Fatal(err)
	}

	chainDef := `{
		"ruleChain": {"id": "_assistant", "name": "Assistant"},
		"metadata": {"nodes": [], "connections": []}
	}`
	if err := m.SaveAndLoad("admin", "_assistant", []byte(chainDef)); err != nil {
		t.Fatalf("SaveAndLoad: %v", err)
	}

	// 标记须自动补回（Delete 与 Execute 回退判断依赖）
	raw, err := m.Get("admin", "_assistant")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	var def types.RuleChain
	if err := json.Unmarshal(raw, &def); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if v, ok := def.RuleChain.GetAdditionalInfo(constants.KeySystemAgent); !ok {
		t.Error("systemAgent marker should be auto-injected for disk-dir system agent")
	} else if b, ok := v.(bool); !ok || !b {
		t.Error("systemAgent marker should be boolean true")
	}

	if err := m.Undeploy("admin", "_assistant"); err == nil {
		t.Error("Undeploy system agent should return error")
	}
	if err := m.Delete("admin", "_assistant"); err == nil {
		t.Error("Delete system agent should return error")
	}

	// 保护生效后链必须仍在引擎池中可执行
	msg := types.NewMsg(0, "TEST", types.JSON, types.NewMetadata(), `{}`)
	if err := m.Execute("admin", "_assistant", msg); err != nil {
		t.Errorf("Execute after blocked undeploy: %v", err)
	}
}

// capturingListener 记录收到的事件，用于断言 Save/Deploy/Undeploy/Delete 是否触发监听器
type capturingListener struct {
	savedEvents      []services.ChainLifecycleEvent
	deployedEvents   []services.ChainLifecycleEvent
	undeployedEvents []services.ChainLifecycleEvent
	deletedEvents    []services.ChainLifecycleEvent
}

func (c *capturingListener) OnSaved(e services.ChainLifecycleEvent) {
	c.savedEvents = append(c.savedEvents, e)
}
func (c *capturingListener) OnDeployed(e services.ChainLifecycleEvent) {
	c.deployedEvents = append(c.deployedEvents, e)
}
func (c *capturingListener) OnUndeployed(e services.ChainLifecycleEvent) {
	c.undeployedEvents = append(c.undeployedEvents, e)
}
func (c *capturingListener) OnDeleted(e services.ChainLifecycleEvent) {
	c.deletedEvents = append(c.deletedEvents, e)
}

// TestRuleModule_LifecycleListener_AllEvents 验证全部 4 个事件正确触发
func TestRuleModule_LifecycleListener_AllEvents(t *testing.T) {
	m, _ := setupRuleModule(t)
	if err := m.Start(context.Background()); err != nil {
		t.Fatal(err)
	}

	listener := &capturingListener{}
	m.AddLifecycleListener(listener)

	chainDef := `{
		"ruleChain": {"id": "lifecycle-test", "name": "Lifecycle Test"},
		"metadata": {"nodes": [], "connections": []}
	}`
	// SaveAndLoad → OnSaved + OnDeployed
	if err := m.SaveAndLoad("admin", "lifecycle-test", []byte(chainDef)); err != nil {
		t.Fatal(err)
	}
	if len(listener.savedEvents) != 1 {
		t.Errorf("after SaveAndLoad, expected 1 saved event, got %d", len(listener.savedEvents))
	}
	if len(listener.deployedEvents) != 1 {
		t.Errorf("after SaveAndLoad, expected 1 deployed event, got %d", len(listener.deployedEvents))
	} else {
		e := listener.deployedEvents[0]
		if e.ChainId != "lifecycle-test" || e.Username != "admin" {
			t.Errorf("deployed event mismatch: %+v", e)
		}
	}

	// Undeploy → OnUndeployed
	if err := m.Undeploy("admin", "lifecycle-test"); err != nil {
		t.Fatal(err)
	}
	if len(listener.undeployedEvents) != 1 {
		t.Errorf("after Undeploy, expected 1 undeployed event, got %d", len(listener.undeployedEvents))
	}

	// 再次 Deploy → OnDeployed
	if err := m.Deploy("admin", "lifecycle-test"); err != nil {
		t.Fatal(err)
	}
	if len(listener.deployedEvents) != 2 {
		t.Errorf("after second Deploy, expected 2 deployed events, got %d", len(listener.deployedEvents))
	}

	// Delete → OnDeleted
	if err := m.Delete("admin", "lifecycle-test"); err != nil {
		t.Fatal(err)
	}
	if len(listener.deletedEvents) != 1 {
		t.Errorf("after Delete, expected 1 deleted event, got %d", len(listener.deletedEvents))
	}
}

// TestRuleModule_LifecycleListener_BaseDefault 验证 BaseChainLifecycleListener 默认实现可用
// （监听器只关心 OnDeleted，其他用 Base 的默认空实现）
type deleteOnlyListener struct {
	services.BaseChainLifecycleListener
	deletedCount int
}

func (d *deleteOnlyListener) OnDeleted(services.ChainLifecycleEvent) { d.deletedCount++ }

func TestRuleModule_LifecycleListener_BaseDefault(t *testing.T) {
	m, _ := setupRuleModule(t)
	if err := m.Start(context.Background()); err != nil {
		t.Fatal(err)
	}

	listener := &deleteOnlyListener{}
	m.AddLifecycleListener(listener)

	chainDef := `{
		"ruleChain": {"id": "base-test", "name": "Base Test"},
		"metadata": {"nodes": [], "connections": []}
	}`
	if err := m.SaveAndLoad("admin", "base-test", []byte(chainDef)); err != nil {
		t.Fatal(err)
	}
	// SaveAndLoad 不该触发 OnDeleted
	if listener.deletedCount != 0 {
		t.Errorf("deleteOnlyListener should not fire on SaveAndLoad, got %d", listener.deletedCount)
	}

	if err := m.Delete("admin", "base-test"); err != nil {
		t.Fatal(err)
	}
	if listener.deletedCount != 1 {
		t.Errorf("deleteOnlyListener should fire on Delete, got %d", listener.deletedCount)
	}
}

// TestRuleModule_LifecycleListener_PanicSafe 验证监听器 panic 不会中断 Deploy
type panickingListener struct {
	services.BaseChainLifecycleListener
}

func (p *panickingListener) OnDeployed(services.ChainLifecycleEvent) { panic("intentional") }
func (p *panickingListener) OnSaved(services.ChainLifecycleEvent)    { panic("intentional") }

func TestRuleModule_LifecycleListener_PanicSafe(t *testing.T) {
	m, _ := setupRuleModule(t)
	if err := m.Start(context.Background()); err != nil {
		t.Fatal(err)
	}

	m.AddLifecycleListener(&panickingListener{})

	chainDef := `{
		"ruleChain": {"id": "panic-test", "name": "Panic Test"},
		"metadata": {"nodes": [], "connections": []}
	}`
	// SaveAndLoad 应该成功，尽管 OnSaved/OnDeployed 都 panic
	if err := m.SaveAndLoad("admin", "panic-test", []byte(chainDef)); err != nil {
		t.Fatalf("SaveAndLoad should succeed despite listener panic, got: %v", err)
	}
}

// TestRuleModule_CategoryFilter 验证 category 过滤工作正常
// （category 通过 AdditionalInfo["category"] 持久化，filestore 已支持过滤）
func TestRuleModule_CategoryFilter(t *testing.T) {
	m, _ := setupRuleModule(t)
	if err := m.Start(context.Background()); err != nil {
		t.Fatal(err)
	}

	chains := []struct {
		id       string
		category string
	}{
		{"chain-timer-1", "timer"},
		{"chain-timer-2", "timer"},
		{"chain-api-1", "api"},
		{"chain-mqtt-1", "mqtt"},
	}
	for _, c := range chains {
		def := `{
			"ruleChain": {
				"id": "` + c.id + `",
				"name": "` + c.id + `",
				"additionalInfo": {"category": "` + c.category + `"}
			},
			"metadata": {"nodes": [], "connections": []}
		}`
		if err := m.SaveAndLoad("admin", c.id, []byte(def)); err != nil {
			t.Fatalf("SaveAndLoad %s: %v", c.id, err)
		}
	}

	// 过滤 timer 分类
	timerChains, total, err := m.List("admin", "", nil, nil, "timer", 0, 0)
	if err != nil {
		t.Fatalf("List timer: %v", err)
	}
	if total != 2 {
		t.Errorf("timer category total = %d, want 2", total)
	}
	for _, c := range timerChains {
		cat, _ := c.RuleChain.GetAdditionalInfo(constants.KeyCategory)
		if cat != "timer" {
			t.Errorf("returned chain %s has category %v, want timer", c.RuleChain.ID, cat)
		}
	}

	// 过滤 api 分类
	_, apiTotal, err := m.List("admin", "", nil, nil, "api", 0, 0)
	if err != nil {
		t.Fatalf("List api: %v", err)
	}
	if apiTotal != 1 {
		t.Errorf("api category total = %d, want 1", apiTotal)
	}

	// 不过滤
	_, allTotal, err := m.List("admin", "", nil, nil, "", 0, 0)
	if err != nil {
		t.Fatalf("List all: %v", err)
	}
	if allTotal != 4 {
		t.Errorf("all category total = %d, want 4", allTotal)
	}
}

// 编译时接口检查
var _ services.ChainCatalog = (*Module)(nil)
var _ services.ChainStatsProvider = (*Module)(nil)
var _ services.ChainExecutor = (*Module)(nil)
var _ services.RuleAdminService = (*Module)(nil)

// 删除链后调试数据应随链清理。
func TestRuleModule_Delete_ClearsDebugData(t *testing.T) {
	m, _ := setupRuleModule(t)
	if err := m.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := m.SaveAndLoad("admin", "race-chain", []byte(raceChainDef)); err != nil {
		t.Fatal(err)
	}
	runlog.DefaultDebugDataStore.Add("admin", "race-chain", "n1", map[string]interface{}{"ts": int64(1)})

	if err := m.Delete("admin", "race-chain"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if got := runlog.DefaultDebugDataStore.GetPage("admin", "race-chain", "n1", 1, 20); got["total"].(int) != 0 {
		t.Errorf("debug data total after delete = %v, want 0", got["total"])
	}
}

// 并发生命周期操作（部署/下线/保存/删除交错）后，store 与 pool 状态必须一致：
// 已下线的链不出现在池中、已删除的链不复活。
func TestRuleModule_ConcurrentOps_ConsistentState(t *testing.T) {
	m, _ := setupRuleModule(t)
	if err := m.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := m.SaveAndLoad("admin", "con-chain", []byte(raceChainDef)); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(3)
		go func() { defer wg.Done(); _ = m.Deploy("admin", "con-chain") }()
		go func() { defer wg.Done(); _ = m.Undeploy("admin", "con-chain") }()
		go func() { defer wg.Done(); _ = m.SaveConfiguration("admin", "con-chain", "k", i) }()
	}
	wg.Wait()

	check := func() {
		def, err := m.Get("admin", "con-chain")
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		var parsed struct {
			RuleChain struct {
				Disabled bool `json:"disabled"`
			} `json:"ruleChain"`
		}
		if err := json.Unmarshal(def, &parsed); err != nil {
			t.Fatal(err)
		}
		_, inPool := m.GetEngine("admin", "con-chain")
		if parsed.RuleChain.Disabled && inPool {
			t.Error("undeployed chain still running in pool")
		}
	}
	check()

	// 删除与保存竞争：终态要么两处都有、要么两处都无
	wg = sync.WaitGroup{}
	wg.Add(2)
	go func() { defer wg.Done(); _ = m.Delete("admin", "con-chain") }()
	go func() { defer wg.Done(); _ = m.SaveAndLoad("admin", "con-chain", []byte(raceChainDef)) }()
	wg.Wait()

	chains, total, err := m.List("admin", "", nil, nil, "", 100, 1)
	if err != nil {
		t.Fatal(err)
	}
	inStore := false
	for _, c := range chains {
		if c.RuleChain.ID == "con-chain" {
			inStore = true
		}
	}
	_, inPool := m.GetEngine("admin", "con-chain")
	if !inStore && inPool && total >= 0 {
		// 已删除（store 无）却仍在池中运行 = 幽灵引擎；若保存方胜出则两者皆有，合法
		t.Error("deleted chain still running in pool (ghost engine)")
	}
	_ = total
}

// probeEndpoint 记录 Start 次数的测试端点：构建过程若启动端点，计数就会增加
type probeEndpoint struct {
	impl.BaseEndpoint
}

var (
	probeEndpointStarts int32
	probeEndpointOnce   sync.Once
)

func (e *probeEndpoint) Type() string                              { return "endpoint/counting-probe" }
func (e *probeEndpoint) New() types.Node                           { return &probeEndpoint{} }
func (e *probeEndpoint) Id() string                                { return "counting-probe" }
func (e *probeEndpoint) Destroy()                                  {}
func (e *probeEndpoint) Start() error                              { atomic.AddInt32(&probeEndpointStarts, 1); return nil }
func (e *probeEndpoint) RemoveRouter(string, ...interface{}) error { return nil }
func (e *probeEndpoint) AddRouter(endpointapi.Router, ...interface{}) (string, error) {
	return "", nil
}

func (e *probeEndpoint) Init(ruleConfig types.Config, _ types.Configuration) error {
	e.Logger = ruleConfig.Logger
	return nil
}

func registerProbeEndpoint() {
	probeEndpointOnce.Do(func() { _ = rulegoendpoint.Registry.Register(&probeEndpoint{}) })
}

// probeEndpointDsl 带计数端点的链；withNode 时附一个节点，供试跑验证链路执行
func probeEndpointDsl(chainId, endpointId string, withNode bool) []byte {
	nodes := "[]"
	if withNode {
		nodes = `[{"id": "n1", "type": "jsTransform", "name": "transform",
			"configuration": {"jsScript": "metadata.tryRan='true'; return {'msg':msg,'metadata':metadata,'msgType':msgType};"}}]`
	}
	return []byte(fmt.Sprintf(`{
		"ruleChain": {"id": %q, "name": "probe", "root": true},
		"metadata": {
			"nodes": %s,
			"connections": [],
			"endpoints": [{"id": %q, "type": "endpoint/counting-probe"}]
		}
	}`, chainId, nodes, endpointId))
}

// 校验构建不得启动端点：关闭端点后，计数端点一次都不会 Start
func TestValidateChainBuild_DoesNotStartEndpoints(t *testing.T) {
	registerProbeEndpoint()
	def := probeEndpointDsl("validate-ep-chain", "validate-ep", false)
	cfg := rulegoengine.NewConfig()

	// 对照：端点启用时构建会启动端点
	control, err := rulegoengine.NewRuleEngine("validate-ep-control", def, types.WithConfig(cfg))
	if err != nil {
		t.Fatalf("control build: %v", err)
	}
	control.Stop(context.Background())
	if got := atomic.LoadInt32(&probeEndpointStarts); got != 1 {
		t.Fatalf("control build start count = %d, want 1", got)
	}
	atomic.StoreInt32(&probeEndpointStarts, 0)

	if err := validateChainBuild(def, cfg); err != nil {
		t.Fatalf("validateChainBuild: %v", err)
	}
	if err := validateInstanceBuild(def, model.ChainInstance{Key: "g1"}, cfg); err != nil {
		t.Fatalf("validateInstanceBuild: %v", err)
	}
	if got := atomic.LoadInt32(&probeEndpointStarts); got != 0 {
		t.Errorf("validation started endpoints %d times, want 0", got)
	}
}

// 试跑不得启动端点：链路照常执行，计数端点不被 Start
func TestTryRun_DoesNotStartEndpoints(t *testing.T) {
	m := startModule(t)
	registerProbeEndpoint()
	ue, err := m.getUserEngine("admin")
	if err != nil {
		t.Fatal(err)
	}
	// 直接落存储但不部署：避免保存路径启动端点，试跑是唯一构建点
	def := probeEndpointDsl("try-ep-chain", "try-ep", true)
	if err := ue.RuleStore().Save("admin", "try-ep-chain", def); err != nil {
		t.Fatalf("RuleStore.Save: %v", err)
	}
	atomic.StoreInt32(&probeEndpointStarts, 0)

	msg := types.NewMsg(0, "TEST", types.JSON, types.NewMetadata(), "{}")
	out, err := m.TryRun("admin", "try-ep-chain", nil, msg)
	if err != nil {
		t.Fatalf("TryRun: %v", err)
	}
	if out.Metadata.GetValue("tryRan") != "true" {
		t.Errorf("chain did not run: %+v", out.Metadata)
	}
	if got := atomic.LoadInt32(&probeEndpointStarts); got != 0 {
		t.Errorf("TryRun started endpoints %d times, want 0", got)
	}
}

// 新建链接受提交的实例，但实例运行 id 已被别的链占用时必须拒绝；已有链沿用存储实例不检查
func TestSaveAndLoad_NewChainRejectsInstanceIdConflict(t *testing.T) {
	m := startModule(t)
	plain := func(id string) []byte {
		return []byte(fmt.Sprintf(`{"ruleChain": {"id": %q, "name": %q}, "metadata": {"nodes": [], "connections": []}}`, id, id))
	}

	// 新建链 id 不允许带 @（实例运行 id 保留分隔符）
	if err := m.SaveAndLoad("admin", "new@g1", plain("new@g1")); err == nil ||
		!strings.Contains(err.Error(), "@ is reserved") {
		t.Fatalf("new chain id with @ should be rejected, err = %v", err)
	}

	// 先把目标实例运行 id 落成一条历史普通链（直接写存储，绕过新建校验）
	ue, err := m.getUserEngine("admin")
	if err != nil {
		t.Fatal(err)
	}
	if err := ue.RuleStore().Save("admin", "tpl@g1", plain("tpl@g1")); err != nil {
		t.Fatalf("seed legacy chain tpl@g1: %v", err)
	}
	conflicting := `{
		"ruleChain": {"id": "tpl", "name": "tpl", "additionalInfo": {"instances": [{"key": "g1", "enabled": true}]}},
		"metadata": {"nodes": [], "connections": []}
	}`
	err = m.SaveAndLoad("admin", "tpl", []byte(conflicting))
	if err == nil || !strings.Contains(err.Error(), "conflicts with existing rule chain") {
		t.Errorf("new chain with occupied instance id: err = %v, want conflict", err)
	}

	// 已有链：提交的实例不作数，即使撞上同名历史链也不拦截
	if err := ue.RuleStore().Save("admin", "other@g1", plain("other@g1")); err != nil {
		t.Fatalf("seed legacy chain other@g1: %v", err)
	}
	if err := m.SaveAndLoad("admin", "other", plain("other")); err != nil {
		t.Fatalf("SaveAndLoad(other): %v", err)
	}
	withInstance := `{
		"ruleChain": {"id": "other", "name": "other", "additionalInfo": {"instances": [{"key": "g1", "enabled": true}]}},
		"metadata": {"nodes": [], "connections": []}
	}`
	if err := m.SaveAndLoad("admin", "other", []byte(withInstance)); err != nil {
		t.Fatalf("existing chain must keep stored instances: %v", err)
	}
	if insts := storedInstances(t, m, "other"); len(insts) != 0 {
		t.Errorf("submitted instances must not be applied to an existing chain: %+v", insts)
	}
}
