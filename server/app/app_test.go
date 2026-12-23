package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/rulego/rulego/server/config"
	"github.com/rulego/rulego/server/model"
)

// 安全默认值解析失败（secrets.json 不可读/写）时 Init 必须中止启动，而非带空 JWT secret 降级运行。
func TestInitFailsWhenSecretsUnresolvable(t *testing.T) {
	dataDir := t.TempDir()
	// 把 secrets.json 造成目录，强制读/写失败
	if err := os.MkdirAll(filepath.Join(dataDir, "secrets.json"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultConfig()
	cfg.DataDir = dataDir
	cfg.Server = "127.0.0.1:0"

	application := New(WithConfig(&cfg))
	if err := application.Init(); err == nil {
		t.Fatal("Init should fail when security defaults cannot be resolved")
	}
}

func TestNewApp(t *testing.T) {
	app := New()
	if app == nil {
		t.Fatal("New() returned nil")
	}
	if app.Container() == nil {
		t.Error("Container() should not be nil")
	}
}

func TestNewAppWithConfig(t *testing.T) {
	app := New(WithConfigFile("nonexistent.conf"))
	if app == nil {
		t.Fatal("New() returned nil")
	}
}

func TestContainer(t *testing.T) {
	app := New()
	container := app.Container()

	container.Register("test.key", "test-value")
	val, err := GetAs[string](container, "test.key")
	if err != nil {
		t.Fatal(err)
	}
	if val != "test-value" {
		t.Errorf("GetAs = %q, want test-value", val)
	}
}

func TestContainerGetAsWrongType(t *testing.T) {
	app := New()
	container := app.Container()

	container.Register("test.key", "string-value")
	_, err := GetAs[int](container, "test.key")
	if err == nil {
		t.Error("GetAs with wrong type should return error")
	}
}

func TestModuleInterface(t *testing.T) {
	m := &testModule{name: "test", priority: 10}
	if m.Name() != "test" {
		t.Errorf("Name = %q, want test", m.Name())
	}
	if m.Priority() != 10 {
		t.Errorf("Priority = %d, want 10", m.Priority())
	}
}

type testModule struct {
	name     string
	priority int
}

func (m *testModule) Name() string                  { return m.name }
func (m *testModule) Priority() int                 { return m.priority }
func (m *testModule) Init(ctx *ModuleContext) error { return nil }
func (m *testModule) Start(_ context.Context) error { return nil }
func (m *testModule) Stop(_ context.Context) error  { return nil }

func TestAppInitWithDefaultConfig(t *testing.T) {
	app := New(WithModules(&testModule{name: "test", priority: 10}))
	if err := app.Init(); err != nil {
		t.Fatal(err)
	}
	cfg := app.Config()
	if cfg == nil {
		t.Fatal("Config() should not be nil after Init()")
	}
	if cfg.DataDir != "./data" {
		t.Errorf("DataDir = %q, want ./data", cfg.DataDir)
	}

	// Verify core services in container
	container := app.Container()
	if _, err := GetAs[*config.Config](container, "core.config"); err != nil {
		t.Errorf("core.config not found: %v", err)
	}
}

func TestAppStopWithoutStart(t *testing.T) {
	app := New(WithModules(&testModule{name: "test", priority: 10}))
	if err := app.Init(); err != nil {
		t.Fatal(err)
	}
	// Stop should work even without Start
	if err := app.Stop(); err != nil {
		t.Fatal(err)
	}
}

type stubAuthenticator struct{}

func (stubAuthenticator) Authenticate(string) (*model.UserContext, error) {
	return nil, errors.New("not used")
}

func TestWithoutAutoSecretsSkipsSecretsFile(t *testing.T) {
	dataDir := t.TempDir()
	// secrets.json 是目录，若尝试读写会失败
	if err := os.MkdirAll(filepath.Join(dataDir, "secrets.json"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultConfig()
	cfg.DataDir = dataDir
	cfg.Server = "127.0.0.1:0"

	application := New(
		WithConfig(&cfg),
		WithModules(&testModule{name: "test", priority: 10}),
		WithAuthenticator(stubAuthenticator{}),
		WithoutAutoSecrets(),
	)
	if err := application.Init(); err != nil {
		t.Fatalf("Init with WithoutAutoSecrets should succeed: %v", err)
	}
	if application.Config().JwtSecretKey != "" {
		t.Errorf("JwtSecretKey = %q, want empty when auto secrets disabled", application.Config().JwtSecretKey)
	}
	if !application.Config().DisableLocalAuth {
		t.Error("DisableLocalAuth should be forced true when WithoutAutoSecrets takes effect")
	}
}

func TestWithoutAutoSecretsIgnoredWithoutCustomAuthenticator(t *testing.T) {
	dataDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dataDir, "secrets.json"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultConfig()
	cfg.DataDir = dataDir
	cfg.Server = "127.0.0.1:0"

	application := New(
		WithConfig(&cfg),
		WithModules(&testModule{name: "test", priority: 10}),
		WithoutAutoSecrets(),
	)
	if err := application.Init(); err == nil {
		t.Fatal("Init should still resolve secrets without a custom authenticator")
	}
}
