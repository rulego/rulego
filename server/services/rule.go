package services

import (
	"github.com/rulego/rulego/api/types"
	"github.com/rulego/rulego/server/model"
)

// ChainCatalog 规则链目录服务接口，供其他模块（如 mcp）使用
type ChainCatalog interface {
	List(username, keywords string, root *bool, disabled *bool, category string, size, page int) ([]types.RuleChain, int, error)
	Get(username, chainId string) ([]byte, error)
	GetAsRuleChain(username, chainId string) (types.RuleChain, error)
}

// ChainStats 规则链摘要统计。口径同 ChainCatalog.List：不含 SystemAgent，
// Categories 只统计非空分类（去首尾空白）。
type ChainStats struct {
	Total      int
	Deployed   int
	Disabled   int
	Root       int
	Sub        int
	Categories map[string]int
}

// ChainStatsProvider 是 ChainCatalog 的可选扩展：直接从存储统计摘要，
// 避免为统计接口拉取全量链摘要。
type ChainStatsProvider interface {
	ChainStats(username string) (ChainStats, error)
}

// ChainExecutor 规则链执行器接口
type ChainExecutor interface {
	Execute(username, chainId string, msg types.RuleMsg, opts ...types.RuleContextOption) error
	ExecuteAndWait(username, chainId string, msg types.RuleMsg, opts ...types.RuleContextOption) error
}

// ChainLifecycleEvent 链生命周期事件。
type ChainLifecycleEvent struct {
	Username string // 链所属用户（多租户模型下即 username）
	ChainId  string
	DSL      []byte // 事件发生时的链定义 JSON
}

// ChainLifecycleListener 链生命周期监听器，供嵌入式宿主感知链变更。
// 监听器应幂等且非阻塞；panic 由调用方捕获，不影响主流程。
type ChainLifecycleListener interface {
	// OnSaved 链保存到存储后触发（涵盖创建和更新）。
	OnSaved(event ChainLifecycleEvent)
	// OnDeployed 链部署到引擎池后触发。
	OnDeployed(event ChainLifecycleEvent)
	// OnUndeployed 链从引擎池移除后触发。
	OnUndeployed(event ChainLifecycleEvent)
	// OnDeleted 链从存储永久删除后触发。
	OnDeleted(event ChainLifecycleEvent)
}

// InstanceService 规则链多实例管理服务。实例参数内嵌链 DSL 的 additionalInfo.instances，
// 运行 id 为 链id@key；各方法的语义见 rule 模块 instances.go
type InstanceService interface {
	ListInstances(username, chainId string) ([]model.ChainInstanceStatus, error)
	// ListInstancesPaged 分页实例列表：page 从 1 计，size<=0 不分页返回全部（单页上限
	// model.MaxInstancePageSize）；keywords 对键/名不区分大小写包含匹配。
	// 结果带过滤后总数与全量口径的 runningTotal/stoppedTotal，详见 model.InstanceListResult
	ListInstancesPaged(username, chainId string, page, size int, keywords string) (model.InstanceListResult, error)
	CreateInstance(username, chainId string, inst model.ChainInstance) error
	// CreateInstances 批量新增实例，整批生效或整批拒绝，不改变链的上线状态
	CreateInstances(username, chainId string, instances []model.ChainInstance) error
	UpdateInstance(username, chainId, key string, inst model.ChainInstance) error
	DeleteInstance(username, chainId, key string) error
	OperateInstance(username, chainId, key, opType string) error
	// TryRun 用一组临时变量试跑一次（不落库不进引擎池），返回链路末端消息
	TryRun(username, chainId string, vars map[string]string, msg types.RuleMsg) (types.RuleMsg, error)
}

// BaseChainLifecycleListener 全部事件的空实现，嵌入后只覆盖关心的方法即可。
type BaseChainLifecycleListener struct{}

func (BaseChainLifecycleListener) OnSaved(ChainLifecycleEvent)      {}
func (BaseChainLifecycleListener) OnDeployed(ChainLifecycleEvent)   {}
func (BaseChainLifecycleListener) OnUndeployed(ChainLifecycleEvent) {}
func (BaseChainLifecycleListener) OnDeleted(ChainLifecycleEvent)    {}

// RuleAdminService 规则链管理服务接口
type RuleAdminService interface {
	SaveAndLoad(username, chainId string, def []byte) error
	Deploy(username, chainId string) error
	Undeploy(username, chainId string) error
	Delete(username, chainId string) error
	SaveBaseInfo(username, chainId string, baseInfo types.RuleChainBaseInfo) error
	SaveConfiguration(username, chainId string, key string, configuration interface{}) error
	SetMainChainId(username, chainId string) error
	GetEngine(username, chainId string) (types.RuleEngine, bool)
	GetRuleConfig(username string) types.Config
	GetSetting(username, key string) string
	// AddLifecycleListener 注册链生命周期监听器，须在 App.Start() 之前调用。
	AddLifecycleListener(listener ChainLifecycleListener)
}

// RuleVersionService 规则链版本历史服务：保存快照（手动版本/草稿自动快照），可回滚到任意快照。
// 仅在版本存储可用时注册到容器；未注册表示宿主未提供版本存储。
type RuleVersionService interface {
	// ListVersions 按链倒序列出版本（最新在前），分页；返回值不含 DSL
	ListVersions(username, chainId string, size, page int) ([]model.RuleVersion, int, error)
	// GetVersion 获取单个版本（含 DSL）
	GetVersion(username, chainId, versionId string) (model.RuleVersion, error)
	// SaveVersion 保存并把本次保存记为手动版本；版本功能关闭时等价于普通保存
	SaveVersion(username, chainId string, def []byte) error
	// RollbackVersion 回滚到指定版本：以该版本 DSL 重新走保存（保存即部署语义）
	RollbackVersion(username, chainId, versionId string) error
}
