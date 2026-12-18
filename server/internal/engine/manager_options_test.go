package engine

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/rulego/rulego/api/types"
	"github.com/rulego/rulego/server/config"
	"github.com/rulego/rulego/server/internal/store/filestore"
)

type nopStateProvider struct{}

func (nopStateProvider) Get(context.Context, types.StateQuery) map[string]any { return nil }

// 宿主经 config.EngineOptions 注入的选项应用到每个用户引擎的规则配置；
// 服务端接管的项后赋值，宿主覆盖不了；出错的选项不影响其余选项
func TestHostEngineOptionsApplied(t *testing.T) {
	tmpDir := t.TempDir()
	cfg := &config.Config{DataDir: tmpDir, DefaultUsername: "admin"}
	endpointOff := false
	cfg.EndpointEnabled = &endpointOff
	failing := types.Option(func(*types.Config) error { return errors.New("boom") })
	cfg.EngineOptions = []types.Option{
		types.WithStateScope("extra", nopStateProvider{}),
		// 服务端配置显式关闭 endpoint，宿主选项不该把它改回去
		types.WithEndpointEnabled(true),
		types.WithScriptMaxExecutionTime(time.Second),
		failing,
	}
	logger := types.DefaultLogger()
	mgr := NewManager(cfg, logger, filestore.NewFileStoreProvider(*cfg, logger))

	ue, err := mgr.GetOrCreate("admin")
	if err != nil {
		t.Fatalf("GetOrCreate: %v", err)
	}
	ruleConfig := ue.RuleConfig()
	if _, ok := ruleConfig.StateScopes["extra"]; !ok {
		t.Error("host option WithStateScope must reach the user engine rule config")
	}
	if ruleConfig.EndpointEnabled {
		t.Error("server EndpointEnabled=false must win over the host option")
	}
	if ruleConfig.ScriptMaxExecutionTime != time.Second {
		t.Errorf("ScriptMaxExecutionTime = %v, want 1s from the host option", ruleConfig.ScriptMaxExecutionTime)
	}
	if ruleConfig.OnDebug == nil {
		t.Error("server-managed OnDebug must stay installed")
	}
}
