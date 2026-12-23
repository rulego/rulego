package services

import (
	"github.com/rulego/rulego"
	"github.com/rulego/rulego/api/types"
	"github.com/rulego/rulego/server/store"
)

// UserEngine 用户级规则引擎接口
type UserEngine interface {
	Pool() *rulego.RuleGo
	RuleConfig() types.Config
	RuleStore() store.RuleStore
	GetEngine(chainId string) (types.RuleEngine, bool)
	SetMainChainId(chainId string) error
	Username() string
	SaveSetting(key, value string) error
	GetSetting(key string) string
}

// InstanceUserEngine 实例能力的可选扩展接口。实现方支持多实例时同时实现本接口，
// 调用方按类型断言使用，避免给 UserEngine 增加方法破坏外部实现。
type InstanceUserEngine interface {
	// ReconcileInstances 对齐链的运行态：链在线时以关闭端点的默认执行器常驻池里，
	// 未下线且 enabled 的实例运行，其余移出池；reload 里的实例若在运行则重建。
	// 返回部署失败的实例
	ReconcileInstances(chainId string, def []byte, reload map[string]bool) map[string]error
	// StopChain 把链本身与它的全部实例移出引擎池
	StopChain(chainId string)
}

// EngineManager 多租户引擎管理器接口
type EngineManager interface {
	GetOrCreate(username string) (UserEngine, error)
	Get(username string) (UserEngine, bool)
	InitUserEngines() error
	// Remove 移除并停止指定用户的引擎，用户不存在时返回 nil（幂等）
	Remove(username string) error
	Stop()
	// PropagateGlobal 推送新 global 表到所有用户引擎并精准重载引用了变更键的
	// 规则链与共享节点（全局配置热更新）
	PropagateGlobal(newGlobal map[string]string, changedKeys []string) GlobalReloadResult
}

// GlobalReloadResult 全局配置热更新的重载结果
type GlobalReloadResult struct {
	ReloadedChains []string          `json:"reloadedChains"`
	FailedChains   map[string]string `json:"failedChains"`
	ReloadedNodes  []string          `json:"reloadedNodes"`
	FailedNodes    map[string]string `json:"failedNodes"`
}
