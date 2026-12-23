package iotpoint

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/rulego/rulego/api/types"
	"github.com/rulego/rulego/server/app"
	"github.com/rulego/rulego/server/config"
)

func newTestModule(t *testing.T, mutate func(*config.Config)) *Module {
	t.Helper()
	cfg := config.Config{DataDir: t.TempDir(), DefaultUsername: "admin"}
	if mutate != nil {
		mutate(&cfg)
	}
	m := New()
	if err := m.Init(&app.ModuleContext{Container: app.NewContainer(), Config: &cfg, Logger: types.DefaultLogger()}); err != nil {
		t.Fatalf("Init: %v", err)
	}
	return m
}

func TestListIncludesBuiltinsWithoutWritingGlobalDir(t *testing.T) {
	m := newTestModule(t, nil)
	list, err := m.List("admin", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != len(builtinTemplates()) {
		t.Fatalf("got %d templates, want %d builtins", len(list), len(builtinTemplates()))
	}
	globalDir := filepath.Join(m.cfg.DataDir, "iot", "point-templates")
	if _, err := os.Stat(globalDir); !os.IsNotExist(err) {
		t.Errorf("global point template dir should not be created, stat err=%v", err)
	}
}

func TestTemplatesAreIsolatedPerUser(t *testing.T) {
	m := newTestModule(t, nil)
	tpl := PointTemplate{
		Id:       "mine",
		Name:     "Mine",
		Protocol: "modbus",
		Points:   []map[string]interface{}{{"name": "p", "addr": "40001"}},
	}
	if err := m.Create("tenant-a", tpl); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if _, err := m.Get("tenant-b", "mine"); !os.IsNotExist(err) {
		t.Fatalf("tenant-b Get = %v, want not exist", err)
	}
	listB, err := m.List("tenant-b", "", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range listB {
		if item.Id == "mine" {
			t.Fatal("tenant-b must not see tenant-a template")
		}
	}
	if got, err := m.Get("tenant-a", "mine"); err != nil || got.Name != "Mine" {
		t.Fatalf("tenant-a Get = %+v, %v", got, err)
	}
}

func TestBuiltinUpdateOverrideAndDeleteProtection(t *testing.T) {
	m := newTestModule(t, nil)
	builtins := builtinTemplates()
	id := builtins[0].Id

	updated := builtins[0]
	updated.Name = "custom name"
	if err := m.Update("admin", id, updated); err != nil {
		t.Fatalf("Update builtin: %v", err)
	}
	got, err := m.Get("admin", id)
	if err != nil {
		t.Fatal(err)
	}
	if got.Name != "custom name" || !got.BuiltIn {
		t.Fatalf("updated builtin = %+v, want custom name and builtin=true", got)
	}
	if err := m.Delete("admin", id); err == nil || err.Error() != "builtin template cannot be deleted" {
		t.Fatalf("Delete builtin err = %v", err)
	}

	if err := m.Create("admin", PointTemplate{Id: id, Name: "dup"}); err == nil {
		t.Fatal("Create with builtin id should fail")
	}
	if err := m.Create("admin", PointTemplate{Id: "custom", Name: "Custom"}); err != nil {
		t.Fatalf("Create custom: %v", err)
	}
	if err := m.Delete("admin", "custom"); err != nil {
		t.Fatalf("Delete custom: %v", err)
	}
}

func TestMigrateLegacyTemplates(t *testing.T) {
	m := newTestModule(t, func(cfg *config.Config) {
		legacy := filepath.Join(cfg.DataDir, "iot", "point-templates")
		if err := os.MkdirAll(legacy, 0o755); err != nil {
			t.Fatal(err)
		}
		for _, user := range []string{"tenant-a", "tenant-b"} {
			if err := os.MkdirAll(filepath.Join(cfg.DataDir, "workflows", user), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		custom := PointTemplate{Id: "legacy-custom", Name: "Legacy", Points: []map[string]interface{}{}}
		b, _ := json.Marshal(custom)
		if err := os.WriteFile(filepath.Join(legacy, "legacy-custom.json"), b, 0o644); err != nil {
			t.Fatal(err)
		}
		builtin := builtinTemplates()[0]
		b, _ = json.Marshal(builtin)
		if err := os.WriteFile(filepath.Join(legacy, builtin.Id+".json"), b, 0o644); err != nil {
			t.Fatal(err)
		}
	})
	for _, user := range []string{"admin", "tenant-a", "tenant-b"} {
		if _, err := m.Get(user, "legacy-custom"); err != nil {
			t.Fatalf("legacy custom template should migrate to %s: %v", user, err)
		}
	}
}
