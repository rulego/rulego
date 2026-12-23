// Package store 定义存储层接口，具体实现由 internal/store 提供。
package store

import (
	"errors"
	"os"
	"time"

	"github.com/rulego/rulego/api/types"
	"github.com/rulego/rulego/server/model"
)

// ErrRunLogNotFound Get 未命中时返回的可识别错误（endpoint 据此映射 404）
var ErrRunLogNotFound = errors.New("run log not found")

// ErrRuleVersionNotFound Get 未命中时返回的可识别错误（endpoint 据此映射 404）
var ErrRuleVersionNotFound = errors.New("rule version not found")

// ErrRuleChainNotFound 自定义 RuleStore 表示链不存在时返回的错误。内置文件存储
// 返回 os.ErrNotExist，两种 server 都认，见 IsRuleChainNotFound。
var ErrRuleChainNotFound = errors.New("rule chain not found")

// IsRuleChainNotFound 判断 RuleStore 返回的错误是否表示链不存在
func IsRuleChainNotFound(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, ErrRuleChainNotFound)
}

// RuleStore 规则链存储接口
type RuleStore interface {
	// Save 保存规则链定义
	Save(username, chainId string, def []byte) error
	// Get 获取规则链原始 JSON 数据。链不存在时返回 os.ErrNotExist 或
	// ErrRuleChainNotFound：/rules/:id/base 的新建分支、404 映射都据此判断
	Get(username, chainId string) ([]byte, error)
	// GetAsRuleChain 获取规则链结构体
	GetAsRuleChain(username, chainId string) (types.RuleChain, error)
	// List 列出规则链（面向前端 UI）：关键字搜索、root/disabled 过滤、category 过滤、分页排序。
	// 会过滤 SystemAgent 链；启动加载请用 AllChains。
	List(username, keywords string, root *bool, disabled *bool, category string, size, page int) ([]types.RuleChain, int, error)
	// AllChains 一次性返回指定用户下所有规则链的 ID 和原始 DSL（含 SystemAgent）。
	// 用于启动加载，避免逐条 Get 产生的 N+1 查询。
	// 单条链读取失败会被跳过（不中断整体），顺序未定义。
	AllChains(username string) (map[string][]byte, error)
	// Delete 删除规则链
	Delete(username, chainId string) error
}

// RuleStats 规则链摘要统计。口径与 RuleStore.List 一致：不含 SystemAgent，
// Categories 仅统计非空分类（去首尾空白）。
type RuleStats struct {
	Total      int
	Disabled   int
	Root       int
	Sub        int
	Categories map[string]int
}

// RuleStatsProvider 是 RuleStore 的可选扩展：直接从索引统计摘要，
// 避免拉取全量链摘要构造列表。
type RuleStatsProvider interface {
	Stats(username string) (RuleStats, error)
}

// UserStore 用户存储接口
type UserStore interface {
	// CreateUser 创建或更新用户（按 username 覆盖）
	CreateUser(user model.User) error
	// ValidatePassword 验证密码。用户不存在或已停用时返回 false
	ValidatePassword(username, password string) bool
	// GetUser 获取单个用户，第二个返回值表示是否存在
	GetUser(username string) (model.User, bool)
	// GetUsernameByApiKey 通过 API Key 反查用户名，未命中返回空串
	GetUsernameByApiKey(apiKey string) string
	// Delete 删除用户
	Delete(username string) error
	// List 列出所有用户
	List() []model.User
}

// SettingStore 用户设置存储接口
type SettingStore interface {
	// Save 保存设置
	Save(key, value string) error
	// Get 获取设置值
	Get(key string) string
	// Delete 删除设置
	Delete(key string) error
	// Setting 获取完整的用户设置
	Setting() model.UserSetting
}

// RunLogStore 运行日志存储接口
type RunLogStore interface {
	// Save 保存运行日志
	Save(username string, event model.Event) error
	// List 列出运行日志，支持按 chainId 和时间范围过滤，分页
	List(username, chainId string, startTime, endTime time.Time, size, page int) ([]model.Event, int, error)
	// Get 获取单条运行日志
	Get(username, logId string) (model.Event, error)
	// Delete 删除运行日志
	Delete(username, logId string) error
	// DeleteByChainId 删除指定规则链的所有运行日志
	DeleteByChainId(username, chainId string) error
}

// AuditLogStore 管理面操作审计存储接口
type AuditLogStore interface {
	// Save 追加保存审计事件
	Save(event model.AuditEvent) error
	// List 按过滤条件倒序分页查询（最新的在前）
	List(filter model.AuditFilter) ([]model.AuditEvent, int64, error)
}

// AuditLogStoreProvider 可选扩展接口：宿主 StoreProvider 实现它即可接管审计存储
// （如落到宿主数据库）。不并入 StoreProvider——公开接口处于 v1 冻结期，新增方法
// 会破坏外部实现方；审计模块对 provider 做类型断言，未实现则用内置文件实现。
type AuditLogStoreProvider interface {
	GetAuditLogStore() (AuditLogStore, error)
}

// RuleVersionStore 规则链历史版本存储接口。List 不回传 Dsl（列表轻量），Get 才带全量 DSL
type RuleVersionStore interface {
	// Save 保存版本快照，并按保留上限裁掉最旧的版本（上限由实现方读取配置）
	Save(username string, v model.RuleVersion) error
	// List 按链倒序列出版本（最新在前），分页；返回值不含 Dsl
	List(username, chainId string, size, page int) ([]model.RuleVersion, int, error)
	// Get 获取单个版本（含 Dsl）
	Get(username, chainId, versionId string) (model.RuleVersion, error)
	// DeleteByChainId 删除指定规则链的全部版本（链删除时联动清理）
	DeleteByChainId(username, chainId string) error
}

// RuleVersionStoreProvider 可选扩展接口，语义同 AuditLogStoreProvider：
// 宿主实现它即可接管版本存储；rule 模块做类型断言，未实现则版本功能静默关闭。
type RuleVersionStoreProvider interface {
	GetRuleVersionStore() (RuleVersionStore, error)
}

// DebugDataStore 调试数据存储：每个 (username, chainId, nodeId) 只保留最近 maxSize 条。
// 排序、分页、聚合等查询语义由 server 负责，实现不管。
// 默认是进程内存，副本间互不可见；多副本部署由宿主 StoreProvider 实现
// DebugDataStoreProvider 注入共享实现。
type DebugDataStore interface {
	// Add 追加一条调试事件，超过 maxSize 丢最旧
	Add(username, chainId, nodeId string, data map[string]interface{}, maxSize int)
	// Buckets 返回 base 链下有数据的桶：base 自身与实例桶（base@键），桶名不重复
	Buckets(username, base string) []string
	// Items 返回指定桶、节点的全部条目，顺序不限（server 排序前会拷贝）
	Items(username, chainId, nodeId string) []map[string]interface{}
	// Clear 清空一个链桶；实例桶由 server 逐个清
	Clear(username, chainId string)
}

// DebugDataBus 调试事件的实时分发。DebugDataStore 的实现同时实现本接口即可接管
// WebSocket 推送（如 Redis pub/sub 跨副本扇出）；未实现时 server 用进程内总线。
type DebugDataBus interface {
	// Publish 向监听 (username, chainId) 的订阅者分发一条调试事件。在规则链执行
	// 回调里调用，实现应尽快返回
	Publish(username, chainId string, data map[string]interface{})
	// Subscribe 订阅一条链的实时调试事件。fn 在分发方 goroutine 内调用，不得阻塞，
	// 也不得调用返回的 stop；stop 幂等，返回后不再调用 fn
	Subscribe(username, chainId string, fn func(data map[string]interface{})) (stop func())
}

// DebugDataStoreProvider 可选扩展接口，语义同 AuditLogStoreProvider：
// runlog 模块对 provider 做类型断言，未实现则用进程内存，副本间调试数据互不可见。
// 返回值不得是包着 nil 指针的非 nil 接口。
type DebugDataStoreProvider interface {
	GetDebugDataStore() (DebugDataStore, error)
}

// ComponentStore 组件存储接口
type ComponentStore interface {
	// Save 保存组件定义
	Save(username, componentId string, def []byte) error
	// Get 获取组件定义
	Get(username, componentId string) ([]byte, error)
	// List 列出组件
	List(username, keywords string, size, page int) ([][]byte, int, error)
	// Delete 删除组件
	Delete(username, componentId string) error
}

// NodePoolStore 节点池存储接口
type NodePoolStore interface {
	// Save 保存节点池数据
	Save(data []byte) error
	// Get 获取节点池数据
	Get() ([]byte, error)
}

// LocaleStore 国际化存储接口
type LocaleStore interface {
	// Save 保存语言包
	Save(lang string, data []byte) error
	// Get 获取语言包
	Get(lang string) ([]byte, error)
	// List 列出所有语言
	List() ([]string, error)
}

// StoreProvider 存储提供者接口，用于创建和获取各类 Store 实例。
// 默认实现为 filestore.FileStoreProvider（基于文件的存储）。
// 用户可通过 app.WithStoreProvider 注入自定义实现（如数据库存储）。
type StoreProvider interface {
	// GetRuleStore 获取指定用户的规则链存储（per-user，带缓存）
	GetRuleStore(username string) (RuleStore, error)
	// GetSettingStore 获取指定用户的设置存储（per-user，带缓存）
	GetSettingStore(username string) (SettingStore, error)
	// GetComponentStore 获取指定用户的组件存储（per-user，带缓存）
	GetComponentStore(username string) (ComponentStore, error)
	// GetNodePoolStore 获取指定用户的节点池存储（per-user，带缓存）
	GetNodePoolStore(username string) (NodePoolStore, error)
	// GetUserStore 获取用户存储（全局单例）
	GetUserStore() (UserStore, error)
	// GetRunLogStore 获取运行日志存储（全局单例）
	GetRunLogStore() (RunLogStore, error)
}
