package config

import (
	"strings"

	"github.com/rulego/rulego/api/types"
)

// Config 应用配置，通过 INI 文件加载
type Config struct {
	// ConfigFile 配置文件路径（非 INI 字段）
	ConfigFile string `ini:"-"`
	// Locker 分布式锁（程序化注入字段，非 INI 配置）。注入后随用户引擎下发
	Locker types.Locker `ini:"-"`
	// DataDir 数据目录
	DataDir string `ini:"data_dir"`
	// LogFile 日志文件路径，为空则仅输出到控制台
	LogFile string `ini:"log_file"`
	// LogLevel 日志级别：debug/info/warn/error，默认 info
	LogLevel string `ini:"log_level"`
	// LogMaxSize 单个日志文件最大大小（MB），默认 100
	LogMaxSize int `ini:"log_max_size"`
	// LogMaxBackups 保留的旧日志文件最大数量，默认 30
	LogMaxBackups int `ini:"log_max_backups"`
	// LogMaxAge 保留旧日志文件的最大天数，默认 7
	LogMaxAge int `ini:"log_max_age"`
	// CmdWhiteList shell命令白名单，多个用逗号分隔
	CmdWhiteList string `ini:"cmd_white_list"`
	// CmdMode shell命令安全模式：allow(白名单模式) 或 deny(黑名单模式)，默认 allow
	CmdMode string `ini:"cmd_mode"`
	// CmdDenyList shell命令黑名单，多个用逗号分隔
	CmdDenyList string `ini:"cmd_deny_list"`
	// CmdDenyArgs 拒绝的命令参数模式，多个用逗号分隔
	CmdDenyArgs string `ini:"cmd_deny_args"`
	// FilePathWhiteList 允许操作的文件路径白名单
	FilePathWhiteList string `ini:"file_path_white_list"`
	// LoadLuaLibs 是否加载lua库
	LoadLuaLibs string `ini:"load_lua_libs"`
	// Server http服务器地址
	Server string `ini:"server"`
	// BasePath API路由基础路径前缀，例如 /rulego。用于嵌入式模式避免路由冲突
	BasePath string `ini:"base_path"`
	// DefaultUsername 默认用户名
	DefaultUsername string `ini:"default_username"`
	// Debug 是否把节点调试日志打印到日志文件
	Debug bool `ini:"debug"`
	// MaxNodeLogSize 最大节点日志大小
	MaxNodeLogSize int `ini:"max_node_log_size"`
	// ResourceMapping 静态文件路径映射
	ResourceMapping string `ini:"resource_mapping"`
	// DisableGzip 关闭内置 gzip（静态资源与 JSON API），默认开启。
	// 前置 nginx 已开启压缩时可置 true；两层同时开启不出错，仅多耗一层 CPU。
	DisableGzip bool `ini:"disable_gzip"`
	// Global 全局自定义配置
	Global types.Properties `ini:"global"`
	// GlobalFileBase Global 在 data/config.json 运行时覆盖合并前的文件值快照，
	// 供「恢复文件值」回退；仅运行期使用，不从 ini 加载
	GlobalFileBase types.Properties `ini:"-"`
	// NodePoolFile 节点池文件
	NodePoolFile string `ini:"node_pool_file"`
	// RunLogMode 运行记录级别：off（不记录，默认）/ summary（摘要）/ detail（完整节点日志）
	// 替代原 save_run_log。链级 additionalInfo.runLogMode 可覆盖此全局配置。
	RunLogMode string `ini:"run_log_mode"`
	// RunLogStoreType 运行日志存储类型：bbolt（默认）或 file（JSON Lines）
	RunLogStoreType string `ini:"run_log_store_type"`
	// RunLogRetentionCount 每条规则链保留最近 N 条运行记录，0 表示不限制。默认 500
	RunLogRetentionCount int `ini:"run_log_retention_count"`
	// RunLogRetentionDays 保留最近 N 天运行记录，0 表示不限制。默认 7
	RunLogRetentionDays int `ini:"run_log_retention_days"`
	// RuleVersionRetentionCount 每条规则链保留最近 N 个版本记录（手动版本与回滚），0 表示不限制。默认 50
	RuleVersionRetentionCount int `ini:"rule_version_retention_count"`
	// RuleVersionDraftRetention 每条规则链保留最近 N 条草稿自动快照（保存草稿的兜底回退点），
	// 0 表示不写草稿快照（已有的不清除）。默认 5
	RuleVersionDraftRetention int `ini:"rule_version_draft_retention"`
	// RuleVersionDisable 关闭规则链历史版本（不快照、不注册端点）。disable 式命名
	// 保证 bool 零值即默认开启，嵌入方不走 DefaultConfig 也不会拿到相反默认
	RuleVersionDisable bool `ini:"rule_version_disable"`
	// ScriptMaxExecutionTime 脚本最大执行时间（毫秒）
	ScriptMaxExecutionTime int `ini:"script_max_execution_time"`
	// MsgMaxHops 单条消息在引擎内允许经过的最大节点跳数（含子链），超限消息以
	// Failure 终止并返回 ErrMsgHopBudgetExceeded。兜底 while 条件恒真、链成环、
	// 子链递归等消息不终止场景。0 或负数表示不限制
	MsgMaxHops int64 `ini:"msg_max_hops"`
	// WorkerPoolMaxWorkers 每用户引擎工作协程池上限。池满后新任务在调用方
	// 协程同步执行形成背压，goroutine 总量有上界。0 或负数表示不限制
	WorkerPoolMaxWorkers int `ini:"worker_pool_max_workers"`
	// EndpointEnabled 是否启用endpoint
	EndpointEnabled *bool `ini:"endpoint_enabled"`
	// EngineOptions 嵌入宿主追加的引擎选项，应用到每个用户引擎的规则配置，经
	// app.WithEngineOptions 注入。先于服务端自身的配置应用：endpoint、locker、
	// 调试回调这些由服务端接管的项宿主覆盖不了。不从 ini 加载
	EngineOptions []types.Option `ini:"-" json:"-"`
	// SecretKey 密钥
	SecretKey *string `ini:"secret_key"`
	// EventBusChainId 核心规则链Id
	EventBusChainId string `ini:"event_bus_chain_id"`
	// CategoryFolderEnabled 是否按分类文件夹组织规则链
	CategoryFolderEnabled *bool `ini:"category_folder_enabled"`
	// RequireAuth api访问是否需要验证
	RequireAuth bool `ini:"require_auth"`
	// DisableLocalAuth 禁用 rulego-server 自身的登录/用户管理路由（/api/v1/login、/users*）。
	// 嵌入模式使用：认证完全由宿主通过 app.WithAuthenticator 注入的 SPI 承担，
	// 本地账号体系（config Users / UserStore）随之关闭，避免默认口令/双账号体系泄露面。
	DisableLocalAuth bool `ini:"disable_local_auth"`
	// JwtSecretKey jwt密钥
	JwtSecretKey string `ini:"jwt_secret_key"`
	// JwtExpireTime jwt过期时间（毫秒）
	JwtExpireTime int `ini:"jwt_expire_time"`
	// JwtIssuer jwt签发者
	JwtIssuer string `ini:"jwt_issuer"`
	// Users 用户列表
	Users types.Properties `ini:"users"`
	// Pprof pprof配置
	Pprof PprofConfig `ini:"pprof"`
	// MarketplaceBaseUrl 组件市场根地址
	MarketplaceBaseUrl string `ini:"marketplace_base_url"`
	// MarketplaceLocalDir 本地规则链市场目录，优先级低于 MarketplaceBaseUrl
	MarketplaceLocalDir string `ini:"marketplace_local_dir"`
	// ShareHttpServer 是否默认HTTP服务设置成共享节点
	ShareHttpServer bool `ini:"share_http_server"`
	// AllowCors 是否允许跨域，默认 true（向后兼容）
	AllowCors bool `ini:"allow_cors"`
	// CorsOrigins 管理 API 与 MCP 端点的跨源白名单（逗号分隔，如 https://editor.example.com）。
	// 同源请求恒放行；留空 = 不允许任何跨源浏览器访问；`*` 显式恢复旧的全放行行为（不建议）。
	// 业务链路由不受此配置影响。
	CorsOrigins string `ini:"cors_origins"`
	// LoginMaxAttempts 每个 IP 在 LoginWindowSeconds 窗口期内允许的登录尝试次数，超过返回 429。
	// 0 表示使用默认值（10）；负数表示关闭登录限流。
	// 反向代理/NAT 场景多个用户共享同一出口 IP 时可调大或置负关闭。
	LoginMaxAttempts int `ini:"login_max_attempts"`
	// LoginWindowSeconds 登录限流的滑动窗口（秒）。0 表示使用默认值（60）
	LoginWindowSeconds int `ini:"login_window_seconds"`
	// ChatMaxRequests 每个用户在 ChatWindowSeconds 窗口期内允许的 AI 聊天直通调用次数，
	// 超过返回 429。0 表示使用默认值（60）；负数表示关闭。
	// 直通端点逐次消耗上游 LLM 配额，需要兜底；免鉴权部署下匿名请求共享默认租户配额
	ChatMaxRequests int `ini:"chat_max_requests"`
	// ChatWindowSeconds 聊天直通限流的滑动窗口（秒）。0 表示使用默认值（60）
	ChatWindowSeconds int `ini:"chat_window_seconds"`
	// ReadTimeout HTTP 读超时（秒），默认 30
	ReadTimeout int `ini:"read_timeout"`
	// WriteTimeout HTTP 写超时（秒），默认 300（AI 聊天需要较长超时）
	WriteTimeout int `ini:"write_timeout"`
	// MaxBodySize 请求体最大大小（MB），默认 10
	MaxBodySize int `ini:"max_body_size"`
	// MCP MCP配置
	MCP MCPConfig `ini:"mcp"`
	// AISecurity AI 工具安全策略配置
	AISecurity AISecurityConfig `ini:"ai_security"`
	// SkillPath 技能存储路径
	SkillPath string `ini:"skill_path"`
	// AuditEnable 是否启用管理面操作审计（登录、用户管理、链生命周期等，不记数据面）。
	// 关闭后不记录；审计文件在 <data_dir>/audit/ 按天分文件
	AuditEnable bool `ini:"audit_enable"`
	// AuditRetentionDays 审计日志保留天数，超期整文件删除。0 取默认 90
	AuditRetentionDays int `ini:"audit_retention_days"`
	// AuditMaxSizeMB 审计日志总量上限（MB），超限从最旧文件删（当天活跃文件除外）。0 取默认 200
	AuditMaxSizeMB int `ini:"audit_max_size_mb"`
	// UserNamePasswordMap 用户名和密码映射（运行期生成）
	UserNamePasswordMap types.Properties `ini:"-"`
	// ApiKeyUserNameMap API key和用户名映射（运行期生成）
	ApiKeyUserNameMap types.Properties `ini:"-"`
}

// SyncDerivedGlobals keeps selected top-level config values available through
// ${global.xxx} expressions used by AI agents and templates.
func (c *Config) SyncDerivedGlobals() {
	if c.Global == nil {
		c.Global = types.Properties{}
	}
	if c.SkillPath != "" {
		c.Global["skill_path"] = c.SkillPath
	}
}

// PprofConfig pprof 配置
type PprofConfig struct {
	Enable bool   `ini:"enable"`
	Addr   string `ini:"addr"`
}

// MCPConfig MCP 配置
type MCPConfig struct {
	Enable bool `ini:"enable"`
	// Groups MCP 端点分组配置，key 为组名，value 为工具列表（逗号分隔）
	// 支持语法：* 表示全部，-prefix* 表示排除，rules/components/chains 表示工具类别
	Groups map[string]string `ini:"-"`
}

// AISecurityConfig AI 工具安全策略配置
type AISecurityConfig struct {
	// Enable 是否启用工具安全拦截，默认 false
	Enable bool `ini:"enable"`
	// Mode 拦截模式：deny（黑名单，命中则拦截）或 allow（白名单，不在列表则拦截）
	Mode string `ini:"mode"`
	// DenyTools 黑名单模式下拦截的工具名称列表（逗号分隔，支持 * 通配符）
	DenyTools string `ini:"deny_tools"`
	// AllowTools 白名单模式下允许的工具名称列表（逗号分隔，支持 * 通配符）
	AllowTools string `ini:"allow_tools"`
	// DeniedTypes 拦截的工具类型（逗号分隔）：builtin, mcp, rulechain, subagent
	DeniedTypes string `ini:"denied_types"`
	// CmdDenyExtra bash 工具额外命令黑名单（逗号分隔，在工具自身安全检查之上追加）
	CmdDenyExtra string `ini:"cmd_deny_extra"`
	// AllowPaths 文件路径白名单（逗号分隔），read/write/edit 工具只能访问这些路径及其子路径
	// 为空则不限制。优先级低于 DenyPaths
	AllowPaths string `ini:"allow_paths"`
	// DenyPaths 文件路径黑名单（逗号分隔），禁止访问这些路径及其子路径
	// 优先级高于 AllowPaths。适合保护部署目录等敏感路径
	DenyPaths string `ini:"deny_paths"`
}

// InitUserMap 根据 Users 配置生成用户名-密码映射和 API Key-用户名映射
func (c *Config) InitUserMap() {
	if c.Users != nil {
		c.UserNamePasswordMap = types.Properties{}
		for username, passwordAndApiKey := range c.Users {
			c.UserNamePasswordMap[strings.TrimSpace(username)] = strings.TrimSpace(strings.Split(passwordAndApiKey, ",")[0])
		}
		c.ApiKeyUserNameMap = types.Properties{}
		for username, passwordAndApiKey := range c.Users {
			params := strings.Split(passwordAndApiKey, ",")
			// 空 key 不进映射：否则 "admin," 会把空串认证成 admin
			if len(params) > 1 && strings.TrimSpace(params[1]) != "" {
				c.ApiKeyUserNameMap[strings.TrimSpace(params[1])] = strings.TrimSpace(username)
			}
		}
	}
}

// CheckUserExists 检查用户是否在配置的内置账号里
func (c *Config) CheckUserExists(username string) bool {
	if c.UserNamePasswordMap == nil {
		return false
	}
	_, ok := c.UserNamePasswordMap[username]
	return ok
}

// CheckPassword 检查密码
func (c *Config) CheckPassword(username, password string) bool {
	if c.UserNamePasswordMap == nil {
		return false
	}
	return c.UserNamePasswordMap[username] == password
}

// GetUsernameByApiKey 通过ApiKey获取用户名
func (c *Config) GetUsernameByApiKey(apikey string) string {
	if c.ApiKeyUserNameMap == nil {
		return ""
	}
	return c.ApiKeyUserNameMap[apikey]
}

// GetApiKeyByUsername 通过用户名获取ApiKey
func (c *Config) GetApiKeyByUsername(username string) string {
	if c.UserNamePasswordMap == nil {
		return ""
	}
	for apikey, u := range c.ApiKeyUserNameMap {
		if u == username {
			return apikey
		}
	}
	return ""
}

// CorsOriginList 解析 cors_origins 逗号分隔白名单，去空白去空项。
func (c *Config) CorsOriginList() []string {
	if c.CorsOrigins == "" {
		return nil
	}
	parts := strings.Split(c.CorsOrigins, ",")
	list := make([]string, 0, len(parts))
	for _, p := range parts {
		if v := strings.TrimSpace(p); v != "" {
			list = append(list, v)
		}
	}
	return list
}

// DefaultConfig 返回默认配置
func DefaultConfig() Config {
	cfg := Config{
		DataDir:                   "./data",
		SkillPath:                 "./skills",
		CmdWhiteList:              "cp,scp,mvn,npm,yarn,git,make,cmake,docker,kubectl,helm,ansible,puppet,pytest,python,python3,pip,go,java,dotnet,gcc,g++,ctest",
		CmdMode:                   "allow",
		FilePathWhiteList:         "/tmp",
		LoadLuaLibs:               "true",
		Server:                    ":9090",
		DefaultUsername:           "admin",
		MaxNodeLogSize:            40,
		RunLogRetentionCount:      500,
		RunLogRetentionDays:       7,
		RuleVersionRetentionCount: 50,
		RuleVersionDraftRetention: 5,
		MsgMaxHops:                10000,
		WorkerPoolMaxWorkers:      5000,
		ResourceMapping:           "/editor/*filepath=./editor,/images/*filepath=./editor/images",
		// 无可用默认值：留空由 ResolveSecurityDefaults 启动时生成并持久化（公开常量等同泄露）
		JwtSecretKey:       "",
		JwtExpireTime:      43200000,
		JwtIssuer:          "rulego.cc",
		ShareHttpServer:    false,
		AllowCors:          true,
		LoginMaxAttempts:   10,
		LoginWindowSeconds: 60,
		ChatMaxRequests:    60,
		ChatWindowSeconds:  60,
		ReadTimeout:        30,
		WriteTimeout:       300,
		MaxBodySize:        10,
		LogLevel:           "info",
		LogMaxSize:         100,
		LogMaxBackups:      30,
		LogMaxAge:          7,
		AuditEnable:        true,
		AuditRetentionDays: 90,
		AuditMaxSizeMB:     200,
		Users: types.Properties{
			// key 槽位留空：ResolveSecurityDefaults 首启生成随机 key 并持久化（公开固定 key 等同泄露）
			"admin": "admin,",
		},
		Pprof: PprofConfig{
			Enable: false,
			Addr:   "0.0.0.0:6060",
		},
		MCP: MCPConfig{
			Enable: true,
		},
	}
	cfg.SyncDerivedGlobals()
	return cfg
}
