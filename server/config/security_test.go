package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// noticeRecorder 收集解析告警便于断言
type noticeRecorder struct {
	msgs []string
}

func (n *noticeRecorder) noticef(format string, args ...interface{}) {
	n.msgs = append(n.msgs, format)
	_ = args
}

func (n *noticeRecorder) contains(substr string) bool {
	for _, m := range n.msgs {
		if strings.Contains(m, substr) {
			return true
		}
	}
	return false
}

// readSecrets 解析 secrets.json 便于断言
func readSecrets(t *testing.T, dataDir string) generatedSecrets {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dataDir, "secrets.json"))
	if err != nil {
		t.Fatal(err)
	}
	var s generatedSecrets
	if err := json.Unmarshal(data, &s); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestResolveSecurityDefaults_JwtSecretGenerated(t *testing.T) {
	dataDir := t.TempDir()
	cfg := DefaultConfig()
	cfg.DataDir = dataDir

	n := &noticeRecorder{}
	if err := cfg.ResolveSecurityDefaults(n.noticef); err != nil {
		t.Fatal(err)
	}
	if cfg.JwtSecretKey == "" {
		t.Fatal("secret should be generated")
	}
	if len(cfg.JwtSecretKey) != 64 {
		t.Errorf("secret length = %d, want 64 (32 bytes hex)", len(cfg.JwtSecretKey))
	}
	if !n.contains("no jwt secret configured") {
		t.Errorf("notice missing generation hint, got %v", n.msgs)
	}
	// 持久化文件已写入且重启复用
	s := readSecrets(t, dataDir)
	if s.JWTSecret != cfg.JwtSecretKey {
		t.Error("persisted secret mismatch")
	}
	cfg2 := DefaultConfig()
	cfg2.DataDir = dataDir
	if err := cfg2.ResolveSecurityDefaults(nil); err != nil {
		t.Fatal(err)
	}
	if cfg2.JwtSecretKey != cfg.JwtSecretKey {
		t.Error("secret should be reused across restarts")
	}
}

func TestResolveSecurityDefaults_JwtSecretRotated(t *testing.T) {
	cfg := DefaultConfig()
	cfg.DataDir = t.TempDir()
	cfg.JwtSecretKey = DeprecatedJwtSecretKey

	n := &noticeRecorder{}
	if err := cfg.ResolveSecurityDefaults(n.noticef); err != nil {
		t.Fatal(err)
	}
	if cfg.JwtSecretKey == DeprecatedJwtSecretKey {
		t.Error("published default secret must be rotated")
	}
	if !n.contains("publicly known default") {
		t.Errorf("notice missing rotation warning, got %v", n.msgs)
	}
}

func TestResolveSecurityDefaults_ExplicitValuesUntouched(t *testing.T) {
	dataDir := t.TempDir()
	cfg := DefaultConfig()
	cfg.DataDir = dataDir
	cfg.Server = "127.0.0.1:9090" // 回环绑定，屏蔽绑定告警（与本测试无关）
	cfg.JwtSecretKey = "my-own-secret"
	cfg.Users = map[string]string{"admin": "admin,my-own-key"}

	n := &noticeRecorder{}
	if err := cfg.ResolveSecurityDefaults(n.noticef); err != nil {
		t.Fatal(err)
	}
	if cfg.JwtSecretKey != "my-own-secret" {
		t.Errorf("explicit secret must stay, got %q", cfg.JwtSecretKey)
	}
	if cfg.Users["admin"] != "admin,my-own-key" {
		t.Errorf("explicit key must stay, got %q", cfg.Users["admin"])
	}
	if _, err := os.Stat(filepath.Join(dataDir, "secrets.json")); !os.IsNotExist(err) {
		t.Error("no secrets file should be created when everything is explicit")
	}
	if len(n.msgs) != 0 {
		t.Errorf("no notices expected for explicit values, got %v", n.msgs)
	}
}

func TestResolveSecurityDefaults_ApiKeyLifecycle(t *testing.T) {
	dataDir := t.TempDir()

	// 空 key 槽位 → 生成；公开默认 key → 轮换；显式 key → 不动；无槽位 → 不生成
	var deprecatedKey string
	for k := range deprecatedApiKeys {
		deprecatedKey = k
		break
	}
	cfg := DefaultConfig()
	cfg.DataDir = dataDir
	cfg.Users = map[string]string{
		"admin":  "admin,",
		"user01": "user01," + deprecatedKey,
		"user02": "user02,my-own-key",
		"user03": "user03",
	}
	n := &noticeRecorder{}
	if err := cfg.ResolveSecurityDefaults(n.noticef); err != nil {
		t.Fatal(err)
	}

	adminKey := strings.SplitN(cfg.Users["admin"], ",", 2)[1]
	if adminKey == "" || len(adminKey) != 32 {
		t.Errorf("admin key should be generated (32 hex), got %q", adminKey)
	}
	user01Key := strings.SplitN(cfg.Users["user01"], ",", 2)[1]
	if deprecatedApiKeys[user01Key] || user01Key == "" {
		t.Errorf("published default key must be rotated, got %q", user01Key)
	}
	if cfg.Users["user02"] != "user02,my-own-key" {
		t.Errorf("explicit key must stay, got %q", cfg.Users["user02"])
	}
	if cfg.Users["user03"] != "user03" {
		t.Errorf("no key slot must stay untouched, got %q", cfg.Users["user03"])
	}
	if !n.contains("publicly known default") {
		t.Errorf("rotation notice missing, got %v", n.msgs)
	}
	// 映射重建：生成 key 可反查用户名，空串不可认证
	if got := cfg.GetUsernameByApiKey(adminKey); got != "admin" {
		t.Errorf("GetUsernameByApiKey(generated) = %q, want admin", got)
	}
	if got := cfg.GetUsernameByApiKey("my-own-key"); got != "user02" {
		t.Errorf("GetUsernameByApiKey(explicit) = %q, want user02", got)
	}
	if got := cfg.GetUsernameByApiKey(""); got != "" {
		t.Errorf("empty key must not authenticate anyone, got %q", got)
	}

	// 重启复用
	cfg2 := DefaultConfig()
	cfg2.DataDir = dataDir
	cfg2.Users = map[string]string{"admin": "admin,", "user01": "user01,"}
	if err := cfg2.ResolveSecurityDefaults(nil); err != nil {
		t.Fatal(err)
	}
	if strings.SplitN(cfg2.Users["admin"], ",", 2)[1] != adminKey {
		t.Error("admin key should be reused across restarts")
	}

	// 账号删除/改显式后 api_keys 残行清理，jwt_secret 保留（文件不删）
	cfg3 := DefaultConfig()
	cfg3.DataDir = dataDir
	cfg3.Users = map[string]string{"user02": "user02,my-own-key"}
	if err := cfg3.ResolveSecurityDefaults(nil); err != nil {
		t.Fatal(err)
	}
	s := readSecrets(t, dataDir)
	if len(s.APIKeys) != 0 {
		t.Errorf("stale api_keys should be pruned, got %v", s.APIKeys)
	}
	if s.JWTSecret == "" {
		t.Error("jwt_secret should be kept in the same file")
	}
}

func TestWarnInsecureBinding(t *testing.T) {
	cases := []struct {
		name   string
		server string
		auth   bool
		want   bool
	}{
		{"public bind warns", ":9090", false, true},
		{"wildcard bind warns", "0.0.0.0:9090", false, true},
		{"lan ip warns", "192.168.1.5:9090", false, true},
		{"loopback quiet", "127.0.0.1:9090", false, false},
		{"localhost quiet", "localhost:9090", false, false},
		{"auth enabled quiet", ":9090", true, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.Server = c.server
			cfg.RequireAuth = c.auth
			n := &noticeRecorder{}
			cfg.warnInsecureBinding(n.noticef)
			if got := n.contains("non-loopback bind"); got != c.want {
				t.Errorf("warning = %v, want %v (notices: %v)", got, c.want, n.msgs)
			}
		})
	}
}

func TestCorsOriginList(t *testing.T) {
	cfg := &Config{}
	if cfg.CorsOriginList() != nil {
		t.Error("empty config should return nil list")
	}
	cfg.CorsOrigins = " https://a.com , ,https://b.com:8080,"
	list := cfg.CorsOriginList()
	if len(list) != 2 || list[0] != "https://a.com" || list[1] != "https://b.com:8080" {
		t.Errorf("list = %v, want trimmed two entries", list)
	}
}
