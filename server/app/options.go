package app

import (
	"github.com/rulego/rulego/api/types"
	"github.com/rulego/rulego/server/config"
	"github.com/rulego/rulego/server/services"
	"github.com/rulego/rulego/server/store"
)

// Option 应用配置选项函数类型
// Option is the application configuration option function type
type Option func(*Options)

// Options 应用配置选项集合
// Options contains all application configuration options
type Options struct {
	// ConfigFile 配置文件路径
	// ConfigFile is the path to the configuration file
	ConfigFile string

	// Config 编程式配置。非 nil 时优先于 ConfigFile 和默认配置使用。
	// Config is a programmatic config. When non-nil, takes precedence over ConfigFile and defaults.
	Config *config.Config

	// TypesLogger 日志器，实现 types.Logger 接口
	// 可用于注入应用层日志框架（如 Zap、Logrus 等）
	// TypesLogger is the types.Logger instance for the application
	// Can be used to inject application-level logging frameworks (e.g., Zap, Logrus)
	TypesLogger types.Logger

	// Modules 需要加载的模块列表
	// Modules is the list of modules to load
	Modules []Module

	// ModuleOverrides 按名称覆盖模块列表，用 WithModuleOverride 添加
	// ModuleOverrides is the list of modules to override by name, added via WithModuleOverride
	ModuleOverrides []Module

	// Hooks 生命周期钩子列表
	// Hooks is the list of lifecycle hooks
	Hooks []Hook

	// DisableTransport 禁用默认传输层（用于嵌入式模式）
	// DisableTransport disables the default transport layer (for embedded mode)
	DisableTransport bool

	// Global 自定义全局配置，嵌入模式下注入，与配置文件 [global] 合并（注入值覆盖文件值）
	// Global is custom global config for embedded mode, merged with [global] section from config file (injected values override file values)
	Global types.Properties

	// EngineOptions 宿主追加的引擎选项，应用到每个用户引擎的规则配置（如注册表达式作用域）。
	// 先于服务端自身的配置应用，宿主覆盖不了服务端接管的项
	// EngineOptions are host-provided engine options applied to every user engine's
	// rule config (e.g. registering an expression scope). They run before the
	// server's own settings, so hosts cannot override what the server manages.
	EngineOptions []types.Option

	// StoreProvider 自定义存储提供者，用于注入数据库等自定义存储实现
	// StoreProvider is a custom store provider for injecting custom storage implementations (e.g., database-backed)
	StoreProvider store.StoreProvider

	// Authenticator 宿主自定义认证器（Init 前注册进容器，优先于 user 模块默认实现）。
	// 嵌入模式下由宿主把自身身份体系翻译为 rulego-server 的 UserContext。
	// Authenticator is a host-provided authenticator, registered into the container
	// before module Init, taking precedence over the user module default.
	Authenticator services.Authenticator

	// Authorizer 宿主自定义授权器（Init 前注册进容器，优先于 user 模块默认实现）。
	// Authorizer is a host-provided authorizer, registered into the container
	// before module Init, taking precedence over the user module default.
	Authorizer services.Authorizer

	// AutoMkdir 是否在 Init 时自动创建数据目录（默认 true）。
	// 嵌入模式下可通过 WithoutAutoMkdir() 禁用。
	// AutoMkdir controls whether Init auto-creates data directories (default true).
	// Disable with WithoutAutoMkdir() in embedded mode.
	AutoMkdir bool

	// SkipAutoSecrets 跳过自动生成/持久化默认密钥（需同时注入自定义 Authenticator）
	SkipAutoSecrets bool

	// ChatLimiterKey 自定义聊天直通限流键；nil 时按 UserContext.Username 限流
	ChatLimiterKey services.ChatLimiterKeyFunc
}

// DefaultOptions 返回默认配置选项
// DefaultOptions returns the default configuration options
func DefaultOptions() Options {
	return Options{
		AutoMkdir: true,
	}
}

// WithConfig 设置编程式配置，优先于 ConfigFile 和默认配置。
// 适合嵌入模式：宿主直接构造 config.Config 注入，无需写配置文件。
// 传入的 Config 会被 InitUserMap/Global 合并处理；Global 选项的值仍会覆盖 Config.Global。
func WithConfig(cfg *config.Config) Option {
	return func(o *Options) {
		o.Config = cfg
	}
}

// WithConfigFile 设置配置文件路径
// WithConfigFile sets the configuration file path
func WithConfigFile(path string) Option {
	return func(o *Options) {
		o.ConfigFile = path
	}
}

// WithTypesLogger 设置日志器，实现 types.Logger 接口
// 可用于对接应用层日志框架（如 Zap、Logrus 等）
// WithTypesLogger sets the types.Logger for the application
// Use this to integrate with application-level logging frameworks (e.g., Zap, Logrus)
func WithTypesLogger(l types.Logger) Option {
	return func(o *Options) {
		o.TypesLogger = l
	}
}

// WithModules 设置需要加载的模块
// WithModules sets the modules to load
func WithModules(modules ...Module) Option {
	return func(o *Options) {
		o.Modules = append(o.Modules, modules...)
	}
}

// WithHooks 设置生命周期钩子
// WithHooks sets the lifecycle hooks
func WithHooks(hooks ...Hook) Option {
	return func(o *Options) {
		o.Hooks = append(o.Hooks, hooks...)
	}
}

// WithGlobal 注入自定义全局配置，与配置文件 [global] 合并（注入值覆盖文件值）
// WithGlobal injects custom global config, merged with [global] section from config file (injected values override file values)
func WithGlobal(global types.Properties) Option {
	return func(o *Options) {
		if o.Global == nil {
			o.Global = make(types.Properties, len(global))
		}
		for k, v := range global {
			o.Global[k] = v
		}
	}
}

// WithEngineOptions 追加应用到每个用户引擎规则配置的引擎选项，先于服务端自身的配置应用
// WithEngineOptions appends engine options applied to every user engine's rule
// config, before the server's own settings
func WithEngineOptions(opts ...types.Option) Option {
	return func(o *Options) {
		o.EngineOptions = append(o.EngineOptions, opts...)
	}
}

// WithTransportDisabled 禁用默认传输层（嵌入式模式）
// WithTransportDisabled disables the default transport layer (embedded mode)
func WithTransportDisabled() Option {
	return func(o *Options) {
		o.DisableTransport = true
	}
}

// WithModuleOverride 按名称覆盖已注册的模块。
// 在 Init 阶段，如果 ModuleOverrides 中的模块 Name() 与 Modules 中的某个模块匹配，
// 则用前者替换后者；如果没有匹配到，Init 将返回错误。
//
// 用法：
//
//	application := app.New(
//	    app.WithConfigFile("config.conf"),
//	    app.WithModules(bootstrap.DefaultModules()...),
//	    app.WithModuleOverride(&MyRuleModule{}),  // 覆盖 Name() == "rule" 的模块
//	)
//
// WithModuleOverride overrides a registered module by name.
// During Init, if a module in ModuleOverrides has the same Name() as one in Modules,
// it replaces it. If no match is found, Init returns an error.
func WithModuleOverride(module Module) Option {
	return func(o *Options) {
		o.ModuleOverrides = append(o.ModuleOverrides, module)
	}
}

// WithStoreProvider 设置自定义存储提供者，允许用户注入数据库等自定义存储实现。
// 如果不设置，默认使用基于文件的存储实现。
//
// 用法：
//
//	application := app.New(
//	    app.WithConfigFile("config.conf"),
//	    app.WithStoreProvider(&MyDbStoreProvider{db: myDb}),
//	    app.WithModules(user.New(), rule.New(), node.New(), runlog.New()),
//	)
//
// WithStoreProvider sets a custom store provider, allowing users to inject
// database-backed or other custom store implementations.
// If not set, the default file-based store is used.
func WithStoreProvider(provider store.StoreProvider) Option {
	return func(o *Options) {
		o.StoreProvider = provider
	}
}

// WithoutAutoMkdir 禁用 Init 时自动创建数据目录。
// 嵌入模式下使用，当宿主系统自行管理目录结构时调用。
// WithoutAutoMkdir disables auto-creation of data directories during Init.
// Use in embedded mode when the host manages its own directory structure.
func WithoutAutoMkdir() Option {
	return func(o *Options) {
		o.AutoMkdir = false
	}
}

// WithoutAutoSecrets 跳过 JWT secret/API Key 的自动生成与 secrets.json 读写。
// 仅与 WithAuthenticator 一起使用，且宿主需自行禁用本地登录与静态账号。
func WithoutAutoSecrets() Option {
	return func(o *Options) {
		o.SkipAutoSecrets = true
	}
}

// WithAuthenticator 注入宿主自定义认证器。
// 在模块 Init 前注册进容器（键 services.KeyAuthenticator），优先于 user 模块的
// 默认实现——user 模块检测到已注册时会跳过默认认证器。
// 适合嵌入模式：宿主把自身 JWT/会话翻译为 *model.UserContext（Username 即数据分区键）。
//
// WithAuthenticator injects a host-provided authenticator.
// It is registered into the container (key services.KeyAuthenticator) before module
// Init, taking precedence over the user module default, which skips itself when present.
func WithAuthenticator(a services.Authenticator) Option {
	return func(o *Options) {
		o.Authenticator = a
	}
}

// WithAuthorizer 注入宿主自定义授权器，注册时机与优先级同 WithAuthenticator。
// WithAuthorizer injects a host-provided authorizer; registration order and
// precedence are the same as WithAuthenticator.
func WithAuthorizer(a services.Authorizer) Option {
	return func(o *Options) {
		o.Authorizer = a
	}
}

// WithChatLimiterKey 自定义聊天直通限流键，便于多租户宿主按真实用户而不是分区名限流。
func WithChatLimiterKey(fn services.ChatLimiterKeyFunc) Option {
	return func(o *Options) {
		o.ChatLimiterKey = fn
	}
}
