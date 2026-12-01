package config

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
)

// 已随源码公开的旧默认凭证，命中即视为未配置并轮换为随机值：
// 公开的 JWT secret 可被离线伪造任意用户 token，公开的 apiKey 可直接冒用身份。
// deprecatedApiKeys 一并收录 config.conf 注释里的示例 key（照抄示例同样中招）。
const (
	DeprecatedJwtSecretKey = "r6G7qZ8xk9P0y1Q2w3E4r5T6y7U8i9O0pL7z8x9CvBnM3k2l1"
)

var deprecatedApiKeys = map[string]bool{
	"2af255ea5618467d914c67a8beeca31d": true, // 原 admin 默认 key
	"2af255ea5618467d914c67a8beeca51c": true, // 原 config.conf 的 user01 示例 key
}

// secretsFileName 自动生成秘密的持久化文件（DataDir 下，0600）。
// 只收启动时生成的值；运维显式配置的值不入内。
const secretsFileName = "secrets.json"

// generatedSecrets 需跨重启稳定的自动生成秘密。
// APIKeys 恒等于本轮仍需生成 key 的账号集合，账号删除或改回显式 key 即清理。
type generatedSecrets struct {
	JWTSecret string            `json:"jwt_secret,omitempty"`
	APIKeys   map[string]string `json:"api_keys,omitempty"`
}

// NoticeFn 面向运维的告警输出，可直接写启动日志。
type NoticeFn func(format string, args ...interface{})

// ResolveSecurityDefaults 配置加载后、启动前调用一次：为空或命中公开常量的
// JWT secret / 内置账号 apiKey 加载或生成随机值并持久化；显式配置的值不动。
// 另对 require_auth=false 且非回环绑定告警。
func (c *Config) ResolveSecurityDefaults(noticef NoticeFn) error {
	if c == nil {
		return nil
	}
	logf := noticef
	if logf == nil {
		logf = func(string, ...interface{}) {}
	}
	path := c.secretsFilePath()
	secrets, err := loadGeneratedSecrets(path)
	if err != nil {
		return fmt.Errorf("resolve security defaults: %w", err)
	}
	// 浅拷贝即可：下方只替换 secrets 的字段/map 引用，不原地改 map
	original := *secrets
	if err := c.resolveJwtSecret(secrets, logf); err != nil {
		return err
	}
	if err := c.resolveApiKeys(secrets, logf); err != nil {
		return err
	}
	if err := saveGeneratedSecrets(path, secrets, &original); err != nil {
		return fmt.Errorf("resolve security defaults: %w", err)
	}
	c.warnInsecureBinding(logf)
	return nil
}

// resolveJwtSecret 空值/公开常量 → 复用或生成随机密钥。
func (c *Config) resolveJwtSecret(secrets *generatedSecrets, logf NoticeFn) error {
	if c.JwtSecretKey != "" && c.JwtSecretKey != DeprecatedJwtSecretKey {
		return nil
	}
	switch {
	case c.JwtSecretKey == DeprecatedJwtSecretKey:
		logf("[security] jwt_secret_key is the publicly known default; rotated to a generated secret persisted at %s (all existing JWTs become invalid)", c.secretsFilePath())
	case secrets.JWTSecret == "":
		logf("[security] no jwt secret configured; generated one persisted at %s", c.secretsFilePath())
	}
	if secrets.JWTSecret == "" {
		v, err := randomToken(32)
		if err != nil {
			return fmt.Errorf("resolve jwt secret: %w", err)
		}
		secrets.JWTSecret = v
	}
	c.JwtSecretKey = secrets.JWTSecret
	return nil
}

// resolveApiKeys 仅处理带 key 槽位（含逗号）且值为空/公开常量的账号；
// 只有密码没有 key 槽位视为刻意不配静态 key，不生成。
func (c *Config) resolveApiKeys(secrets *generatedSecrets, logf NoticeFn) error {
	keep := make(map[string]string)
	generated := 0
	for username, entry := range c.Users {
		parts := strings.SplitN(entry, ",", 2)
		if len(parts) < 2 {
			continue
		}
		key := strings.TrimSpace(parts[1])
		if key != "" && !deprecatedApiKeys[key] {
			continue
		}
		if deprecatedApiKeys[key] {
			logf("[security] api key of user %q is a publicly known default; rotated to a generated key persisted at %s", username, c.secretsFilePath())
		}
		newKey := secrets.APIKeys[username]
		if newKey == "" {
			v, err := randomToken(16)
			if err != nil {
				return fmt.Errorf("resolve api keys: %w", err)
			}
			newKey = v
			generated++
		}
		keep[username] = newKey
		c.Users[username] = strings.TrimSpace(parts[0]) + "," + newKey
	}
	if generated > 0 {
		logf("[security] generated api keys for %d config user(s), persisted at %s", generated, c.secretsFilePath())
	}
	// api_keys 恒等于本轮仍需生成的账号集合，空集清空该节（残行清理）
	if len(keep) > 0 {
		secrets.APIKeys = keep
	} else {
		secrets.APIKeys = nil
	}
	// Users 已改写，重建 apiKey→用户名映射
	c.InitUserMap()
	return nil
}

// warnInsecureBinding 免认证时管理面对匿名开放是既定设计，但非回环绑定意味着
// 任意网络可达方都可匿名管理，须让运维知情。
func (c *Config) warnInsecureBinding(logf NoticeFn) {
	if c.RequireAuth {
		return
	}
	host, _, err := net.SplitHostPort(c.Server)
	if err != nil {
		host = c.Server
	}
	if host == "localhost" {
		return
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return
	}
	logf("[security] require_auth=false with a non-loopback bind (%s): the management API is reachable anonymously; set require_auth=true or bind to 127.0.0.1 if this is not intended", c.Server)
}

// secretsFilePath 自动生成秘密的持久化路径，DataDir 为空回退 ./data。
func (c *Config) secretsFilePath() string {
	if c.DataDir == "" {
		return filepath.Join("./data", secretsFileName)
	}
	return filepath.Join(c.DataDir, secretsFileName)
}

// loadGeneratedSecrets 读取持久化秘密；文件缺失视为空集合。
func loadGeneratedSecrets(path string) (*generatedSecrets, error) {
	s := &generatedSecrets{}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return s, nil
		}
		return nil, err
	}
	if err := json.Unmarshal(data, s); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	return s, nil
}

// saveGeneratedSecrets 与加载时的快照一致则跳过写盘，有变化才写回（0600）。
func saveGeneratedSecrets(path string, s, original *generatedSecrets) error {
	if s.JWTSecret == original.JWTSecret && sameStringMap(s.APIKeys, original.APIKeys) {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	// 临时文件 + rename：写一半被杀不会留下半截 JSON（解析失败会拒启）
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func sameStringMap(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

func randomToken(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}
