package constants

import (
	"strings"

	"github.com/rulego/rulego/server/utils"
)

const (
	DirWorkflows          = "workflows"
	DirPublic             = "public"
	DirWorkflowsRun       = "runs"
	DirWorkflowsRule      = "rules"
	DirWorkflowsComponent = "components"
	// DirSystem 系统级数据目录
	DirSystem = "system"
	// DirSystemAgents 系统级内置智能体目录
	DirSystemAgents = "system/agents"
	// DirAudit 管理面操作审计目录（平台级，不进用户命名空间）
	DirAudit      = "audit"
	FileNameIndex = "index"
)

const (
	KeyMsgType           = "msgType"
	KeyMsgId             = "msgId"
	KeyChainId           = "chainId"
	KeyNodeId            = "nodeId"
	KeyUsername          = "username"
	KeyClientId          = "clientId"
	KeyKeywords          = "keywords"
	KeyId                = "id"
	KeyLang              = "lang"
	KeyRoot              = "root"
	KeyDisabled          = "disabled"
	KeySize              = "size"
	KeyPage              = "page"
	KeyType              = "type"
	KeyWorkDir           = "workDir"
	KeyUpdateTime        = "updateTime"
	KeyCategory          = "category"
	KeySystemAgent       = "systemAgent"
	KeyFilePathWhitelist = "filePathWhitelist"
)

// 查询参数名
const (
	ParamMsgId             = "_msgId"
	ParamHeadersToMetadata = "_headersToMetadata"
	ParamOnlyNodeId        = "_onlyNodeId"
	ParamFromNodeId        = "_fromNodeId"
	ParamTargetNodePath    = "_targetNodePath"
	ParamRootChainId       = "_rootChainId"
	// ParamTriggerSource 运行日志的触发来源，由 endpoint 写入消息 metadata，
	// OnRuleChainCompleted 回调读取后记入运行日志。
	ParamTriggerSource = "_triggerSource"
)

// 元数据键
const (
	MetaApiKey   = "apiKey"
	MetaStream   = "stream"
	MetaDebugKey = "debug_"
)

// 路由路径
const (
	PathHealth = "/health"
	PathEditor = "/editor/"
	PathLogin  = "/login"
	PathApi    = "/api/"
)

// 认证相关
const (
	BearerPrefix = "Bearer "
)

// ServerVersion 服务端版本号默认值，仅本地/未注入构建使用
const ServerVersion = "1.1.1"

// BuildVersion 由发布流水线经 -ldflags -X 注入真实 tag
var BuildVersion string

// CurrentVersion 返回生效版本号：优先注入值，否则回退默认值
func CurrentVersion() string {
	if BuildVersion != "" {
		return BuildVersion
	}
	return ServerVersion
}

// 权限资源名（authWithPermission 的 resource 入参）
const (
	ResourceRule        = "rule"
	ResourceLog         = "log"
	ResourceUser        = "user"
	ResourceAudit       = "audit"
	ResourceConfig      = "config"
	ResourceComponent   = "component"
	ResourceIot         = "iot"
	ResourceSkill       = "skill"
	ResourceLocale      = "locale"
	ResourceMarketplace = "marketplace"
)

// 消息类型
const (
	MsgTypeChatCompletions = "chat.completions"
)

// 容器中的服务名
const (
	SvcRuleCatalog       = "module.rule.catalog"
	SvcRuleExecutor      = "module.rule.executor"
	SvcRuleManager       = "module.rule.manager"
	SvcRuleEngineManager = "module.rule.engine_manager"
	SvcNodeService       = "module.node.service"
	SvcRunLogService     = "module.runlog.service"
	SvcLocaleService     = "module.locale.service"
	SvcMarketplaceSvc    = "module.marketplace.service"
	SvcMcpService        = "module.mcp.service"
	SvcConfigService     = "module.system.settings"
)

const (
	SettingKeyLatestChainId = "latestChainId"
	SettingKeyMainChainId   = "mainChainId"
)

const (
	RuleChainFileSuffix = ".json"
	RunLogFileSuffix    = ".jsonl"
	RunLogDbFile        = "runlog.db"
	RuleVersionDbFile   = "rule_versions.db"
)

const (
	AddiKeyMessage = "message"
	// AddiKeyDescription 规则链描述（列表摘要 additionalInfo 字段）
	AddiKeyDescription = "description"
)

// 链 additionalInfo 里的多实例相关键：instances 是实例参数（唯一事实源），params 是变量声明（标签/类型/必填），
// varKeys 是链声明过的变量键列表（列表摘要用，标记可按组实例化的模板链）
const (
	KeyInstances = "instances"
	KeyParams    = "params"
	KeyVarKeys   = "varKeys"
)

const (
	LoadLuaLibs = "load_lua_libs"
)

const (
	KeyInMessage = "inMessage"
	KeyBody      = "body"
)

// IsValidId 严格校验资源 ID（REST/MCP 入口防线）：非空、长度 ≤256、不含路径分隔符与点号。
func IsValidId(id string) bool {
	return IsSafeId(id) && !strings.Contains(id, ".")
}

// IsSafeId 宽松校验（store 层兜底）：拒绝路径分隔符与 ".." 段；允许点号以兼容历史数据。
// 规则单一事实源在公开的 server/utils.IsSafeId，嵌入方与内置实现共用
func IsSafeId(id string) bool {
	return utils.IsSafeId(id)
}
