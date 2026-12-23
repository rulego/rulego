package rule

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/rulego/rulego"
	"github.com/rulego/rulego/api/types"
	rulegoengine "github.com/rulego/rulego/engine"
	"github.com/rulego/rulego/server/app"
	"github.com/rulego/rulego/server/config"
	"github.com/rulego/rulego/server/internal/constants"
	"github.com/rulego/rulego/server/internal/engine"
	"github.com/rulego/rulego/server/internal/modules/runlog"
	"github.com/rulego/rulego/server/model"
	"github.com/rulego/rulego/server/services"
	"github.com/rulego/rulego/server/store"
	"github.com/rulego/rulego/utils/json"
	"github.com/rulego/rulego/utils/maps"
	"github.com/rulego/rulego/utils/str"
)

const (
	ModuleName = "rule"
	Priority   = 30
)

// Module rule 业务模块
type Module struct {
	cfg                *config.Config
	logger             types.Logger
	engine             *engine.Manager
	lifecycleListeners []services.ChainLifecycleListener
	listenersMu        sync.RWMutex
	// versions 版本历史存储，nil 表示版本功能关闭（宿主未提供存储）
	versions store.RuleVersionStore
	// verPending 回滚/保存版本给随后的保存快照打来源标记，见 version.go
	verSrcMu   sync.Mutex
	verPending map[string]string
	// opLocks 按 (username, chainId) 分条串行化生命周期操作（Save/Deploy/Undeploy/Delete），
	// 防止并发交错产生「已删链被复活」「停链未落盘」等存储态与内存态背离；
	// 分条免清理，条内冲突概率 1/256 可忽略
	opLocks [256]sync.Mutex
}

// New 创建 rule 模块
func New() *Module {
	return &Module{}
}

// lockChainOp 对同一条链的生命周期操作加锁，返回解锁函数。
// sync.Mutex 不可重入：SaveAndLoad 持锁期间须调用 deployLocked/undeployLocked，
// 新增内部调用若再进公共方法会自死锁。
func (m *Module) lockChainOp(username, chainId string) func() {
	var h uint32 = 2166136261
	for i := 0; i < len(username); i++ {
		h ^= uint32(username[i])
		h *= 16777619
	}
	h ^= '/'
	for i := 0; i < len(chainId); i++ {
		h ^= uint32(chainId[i])
		h *= 16777619
	}
	l := &m.opLocks[h%256]
	l.Lock()
	return l.Unlock
}

func (m *Module) Name() string  { return ModuleName }
func (m *Module) Priority() int { return Priority }

func (m *Module) Init(ctx *app.ModuleContext) error {
	m.cfg = ctx.Config
	m.logger = ctx.Logger

	storeProvider, err := app.GetAs[store.StoreProvider](ctx.Container, "store.provider")
	if err != nil {
		return err
	}

	m.engine = engine.NewManager(m.cfg, m.logger, storeProvider)
	// 注入服务容器，供全局 OnRuleChainCompleted 回调懒取 RunLogService（覆盖所有触发源）
	m.engine.SetContainer(ctx.Container)

	if err := ctx.Container.Register(services.KeyRuleCatalog, services.ChainCatalog(m)); err != nil {
		return err
	}
	if err := ctx.Container.Register(services.KeyRuleExecutor, services.ChainExecutor(m)); err != nil {
		return err
	}
	if err := ctx.Container.Register(services.KeyRuleManager, services.RuleAdminService(m)); err != nil {
		return err
	}
	if err := ctx.Container.Register(services.KeyRuleInstanceService, services.InstanceService(m)); err != nil {
		return err
	}
	if err := ctx.Container.Register(services.KeyEngineManager, services.EngineManager(m.engine)); err != nil {
		return err
	}

	// 版本历史：存储可用时挂快照监听并注册服务；不可用则静默跳过
	m.initVersioning(storeProvider)
	if m.versions != nil {
		if err := ctx.Container.Register(services.KeyRuleVersionService, services.RuleVersionService(m)); err != nil {
			return err
		}
	}

	return nil
}

func (m *Module) Start(_ context.Context) error {
	if err := m.engine.InitUserEngines(); err != nil {
		return err
	}
	return m.deploySystemAgents()
}

func (m *Module) Stop(_ context.Context) error {
	m.engine.Stop()
	return nil
}

func (m *Module) getUserEngine(username string) (services.UserEngine, error) {
	return m.engine.GetOrCreate(username)
}

// ChainCatalog 实现

// List 规则链列表。带实例的链在 additionalInfo.instances 带实例摘要（含实时运行状态），
// 列表本身只返回链，一条链一行
func (m *Module) List(username, keywords string, root *bool, disabled *bool, category string, size, page int) ([]types.RuleChain, int, error) {
	ue, err := m.getUserEngine(username)
	if err != nil {
		return nil, 0, err
	}
	list, total, err := ue.RuleStore().List(username, keywords, root, disabled, category, size, page)
	if err != nil {
		return nil, 0, err
	}
	for i := range list {
		m.fillInstanceRunning(ue, &list[i])
	}
	return list, total, nil
}

// ChainStats 实现可选接口 services.ChainStatsProvider：优先走存储索引统计，
// 自定义存储无统计扩展时回退到列表扫描（上限与端点全量上限一致）。
func (m *Module) ChainStats(username string) (services.ChainStats, error) {
	ue, err := m.getUserEngine(username)
	if err != nil {
		return services.ChainStats{}, err
	}
	if provider, ok := ue.RuleStore().(store.RuleStatsProvider); ok {
		st, err := provider.Stats(username)
		if err != nil {
			return services.ChainStats{}, err
		}
		return services.ChainStats{
			Total:      st.Total,
			Deployed:   st.Total - st.Disabled,
			Disabled:   st.Disabled,
			Root:       st.Root,
			Sub:        st.Sub,
			Categories: st.Categories,
		}, nil
	}
	list, total, err := ue.RuleStore().List(username, "", nil, nil, "", 10000, 1)
	if err != nil {
		return services.ChainStats{}, err
	}
	out := services.ChainStats{Total: total, Categories: make(map[string]int)}
	for _, c := range list {
		if c.RuleChain.Disabled {
			out.Disabled++
		} else {
			out.Deployed++
		}
		if c.RuleChain.Root {
			out.Root++
		} else {
			out.Sub++
		}
		if cat, ok := c.RuleChain.GetAdditionalInfo(constants.KeyCategory); ok {
			if category := strings.TrimSpace(str.ToString(cat)); category != "" {
				out.Categories[category]++
			}
		}
	}
	return out, nil
}

// fillInstanceRunning 链摘要里的实例摘要来自索引，只有启停标记，这里补上实时运行状态。
// 直接复制切片再改，避免 JSON 往返以及写到索引共享的底层数组。
func (m *Module) fillInstanceRunning(ue services.UserEngine, summary *types.RuleChain) {
	raw, ok := summary.RuleChain.AdditionalInfo[constants.KeyInstances]
	if !ok {
		return
	}
	var metas []model.InstanceMeta
	switch v := raw.(type) {
	case []model.InstanceMeta:
		metas = append([]model.InstanceMeta(nil), v...)
	default:
		b, err := json.Marshal(raw)
		if err != nil {
			return
		}
		if json.Unmarshal(b, &metas) != nil {
			return
		}
	}
	for i := range metas {
		_, metas[i].Running = ue.GetEngine(model.InstanceId(summary.RuleChain.ID, metas[i].Key))
	}
	summary.RuleChain.AdditionalInfo[constants.KeyInstances] = metas
}

// Get 取链的 DSL。传实例运行 id（链id@key）时返回实例的完整 DSL：
// id 已归一、参数已合并。id 本身是一条链时优先按链返回（链 id 可含实例连接符）
func (m *Module) Get(username, chainId string) ([]byte, error) {
	ue, err := m.getUserEngine(username)
	if err != nil {
		return nil, err
	}
	def, err := ue.RuleStore().Get(username, chainId)
	if err == nil {
		return def, nil
	}
	if chainId, key, ok := model.SplitInstanceId(chainId); ok {
		chainDef, err := ue.RuleStore().Get(username, chainId)
		if err != nil {
			return nil, err
		}
		var chain types.RuleChain
		if err := json.Unmarshal(chainDef, &chain); err != nil {
			return nil, err
		}
		inst, ok := model.FindInstance(model.ParseInstances(&chain), key)
		if !ok {
			return nil, os.ErrNotExist
		}
		return model.ExpandInstanceDSL(chainDef, inst, model.InstanceId(chainId, key))
	}
	return nil, err
}

func (m *Module) GetAsRuleChain(username, chainId string) (types.RuleChain, error) {
	ue, err := m.getUserEngine(username)
	if err != nil {
		return types.RuleChain{}, err
	}
	return ue.RuleStore().GetAsRuleChain(username, chainId)
}

// ChainExecutor 实现

func (m *Module) Execute(username, chainId string, msg types.RuleMsg, opts ...types.RuleContextOption) error {
	ue, err := m.getUserEngine(username)
	if err != nil {
		return err
	}
	if e, ok := ue.GetEngine(chainId); ok {
		e.OnMsg(msg, opts...)
		return nil
	}
	// 当前用户 pool 未找到时，仅系统智能体允许回退到 DefaultUsername 的 pool 执行（避免访问他人私有链）
	// 注：纯匿名免登陆请求 username 已是 DefaultUsername，不会进入此分支
	if username != m.cfg.DefaultUsername {
		defaultUe, err := m.getUserEngine(m.cfg.DefaultUsername)
		if err != nil {
			return err
		}
		if e, ok := defaultUe.GetEngine(chainId); ok {
			if m.isSystemAgentEngine(e) {
				e.OnMsg(msg, opts...)
				return nil
			}
		}
	}
	return fmt.Errorf("chain not found: %s", chainId)
}

func (m *Module) ExecuteAndWait(username, chainId string, msg types.RuleMsg, opts ...types.RuleContextOption) error {
	ue, err := m.getUserEngine(username)
	if err != nil {
		return err
	}
	if e, ok := ue.GetEngine(chainId); ok {
		e.OnMsgAndWait(msg, opts...)
		return nil
	}
	// 当前用户 pool 未找到时，仅系统智能体允许回退到 DefaultUsername 的 pool 执行（避免访问他人私有链）
	// 注：纯匿名免登陆请求 username 已是 DefaultUsername，不会进入此分支
	if username != m.cfg.DefaultUsername {
		defaultUe, err := m.getUserEngine(m.cfg.DefaultUsername)
		if err != nil {
			return err
		}
		if e, ok := defaultUe.GetEngine(chainId); ok {
			if m.isSystemAgentEngine(e) {
				e.OnMsgAndWait(msg, opts...)
				return nil
			}
		}
	}
	return fmt.Errorf("chain not found: %s", chainId)
}

// RuleAdminService 实现

func (m *Module) SaveAndLoad(username, chainId string, def []byte) error {
	// 实例运行 id 不能当链保存：实例的逻辑在所属链上改，存进来会多出一条与实例同名的链
	if owner, key, ok := m.resolveInstance(username, chainId); ok {
		return fmt.Errorf("%s is an instance (key %s) of rule chain %s, edit the chain instead", chainId, key, owner)
	}
	unlock := m.lockChainOp(username, chainId)
	defer unlock()
	ue, err := m.getUserEngine(username)
	if err != nil {
		return err
	}
	var ruleChain types.RuleChain
	if err := json.Unmarshal(def, &ruleChain); err != nil {
		return err
	}
	// 链 ID 统一为存储键 chainId；@ 预留给实例运行 id，新建链禁止携带
	stored, storedErr := ue.RuleStore().GetAsRuleChain(username, chainId)
	storeExists := storedErr == nil
	if !storeExists && strings.Contains(chainId, "@") {
		return errors.New("invalid rule chain id: @ is reserved for instances")
	}
	ruleChain.RuleChain.ID = chainId
	// 实例只经实例管理接口修改。已有链沿用存储里的实例，提交内容里的同名键不作数：
	// 编辑器整包回写带的是打开那一刻的实例，照单全收会把期间的实例变更回退。
	// 只有新建的链（导入、复制）才接受提交的实例
	if storeExists {
		if instances := model.ParseInstances(&stored); len(instances) > 0 {
			model.SetInstances(&ruleChain, instances)
		} else if raw, ok := ruleChain.RuleChain.AdditionalInfo[constants.KeyInstances]; ok && isInstanceListValue(raw) {
			delete(ruleChain.RuleChain.AdditionalInfo, constants.KeyInstances)
		}
	} else if err := rejectChainConflicts(ue, username, chainId, model.ParseInstances(&ruleChain), nil); err != nil {
		return err
	}
	// systemAgent 标记只由服务端管理：DefaultUsername 命名空间按磁盘目录注入
	// （磁盘模板本身不带标记，不能依赖提交方传入）；其他命名空间一律剥离，
	// 防止伪装系统智能体
	if m.isSystemAgentID(username, chainId) {
		if ruleChain.RuleChain.AdditionalInfo == nil {
			ruleChain.RuleChain.AdditionalInfo = make(map[string]interface{})
		}
		ruleChain.RuleChain.AdditionalInfo[constants.KeySystemAgent] = true
	} else if ue.Username() != m.cfg.DefaultUsername && ruleChain.RuleChain.AdditionalInfo != nil {
		delete(ruleChain.RuleChain.AdditionalInfo, constants.KeySystemAgent)
	}
	// 系统智能体不更新最后操作规则链ID
	if !m.isSystemAgent(ruleChain) {
		_ = ue.SaveSetting(constants.SettingKeyLatestChainId, chainId)
	}
	m.fillAdditionalInfo(ue, &ruleChain)
	b, err := json.Marshal(ruleChain)
	if err != nil {
		return err
	}
	// 落库前校验：结构/节点类型始终检查；完整构建（Init/端点）仅对上线链执行
	if err = validateChainStructure(b, ue.RuleConfig()); err != nil {
		return fmt.Errorf("validate chain: %w", err)
	}
	if err = validateChainForDeploy(b, &ruleChain, ue.RuleConfig()); err != nil {
		return err
	}
	if err = ue.RuleStore().Save(username, chainId, b); err != nil {
		return err
	}
	m.fireSaved(username, chainId, b)
	if ruleChain.RuleChain.Disabled {
		return m.undeployLocked(username, chainId)
	}
	return m.deployLocked(username, chainId, false)
}

// isInstanceListValue 判断提交的 additionalInfo.instances 是否形如实例数组（含实例字段），
// 非实例形态的同名自定义键保留原样
func isInstanceListValue(raw interface{}) bool {
	b, err := json.Marshal(raw)
	if err != nil {
		return false
	}
	var items []map[string]interface{}
	if json.Unmarshal(b, &items) != nil {
		return false
	}
	for _, item := range items {
		for _, field := range []string{"key", "name", "enabled", "vars"} {
			if _, ok := item[field]; ok {
				return true
			}
		}
	}
	return false
}

// validateChainStructure 校验 DSL 可解析、节点类型已注册，不执行节点 Init
func validateChainStructure(def []byte, cfg types.Config) error {
	var ruleChain types.RuleChain
	if err := json.Unmarshal(def, &ruleChain); err != nil {
		return err
	}
	reg := cfg.ComponentsRegistry
	if reg == nil {
		reg = rulegoengine.Registry
	}
	for _, node := range ruleChain.Metadata.Nodes {
		if node == nil || node.Type == "" {
			return errors.New("node type is empty")
		}
		if _, err := reg.NewNode(node.Type); err != nil {
			return fmt.Errorf("component not found: %s", node.Type)
		}
	}
	return nil
}

// validateChainForDeploy 校验将上线的链：disabled 草稿只做实例配置校验，
// 上线链再完整构建链与启用的实例
func validateChainForDeploy(def []byte, ruleChain *types.RuleChain, cfg types.Config) error {
	instances := model.ParseInstances(ruleChain)
	if len(instances) > 0 {
		if err := model.ValidateInstances(ruleChain, instances); err != nil {
			return fmt.Errorf("validate instances: %w", err)
		}
	}
	if ruleChain.RuleChain.Disabled {
		return nil
	}
	if err := validateChainBuild(def, cfg); err != nil {
		return fmt.Errorf("validate chain: %w", err)
	}
	for _, inst := range instances {
		if !inst.Enabled {
			continue
		}
		if err := validateInstanceBuild(def, inst, cfg); err != nil {
			return fmt.Errorf("validate instance %s: %w", inst.Key, err)
		}
	}
	return nil
}

// validateChainBuild 用不入池的独立引擎实例完整构建 DSL：节点注册与 Init。
// 构建前关闭端点：校验只验证节点注册与 Init，不启动端点（端口/订阅/定时器）。
// 校验副本把 disabled 归一为 false：引擎 initChain 按设计拒绝禁用链，而市场安装/
// 新建不上线等路径存的就是 disabled DSL——校验的是图结构不是上线意图。
// 归一仅作用于校验副本，落库内容保持原样。
func validateChainBuild(def []byte, cfg types.Config) error {
	cfg.EndpointEnabled = false
	var probe types.RuleChain
	if err := json.Unmarshal(def, &probe); err != nil {
		return err
	}
	if probe.RuleChain.Disabled {
		probe.RuleChain.Disabled = false
		var err error
		if def, err = json.Marshal(probe); err != nil {
			return err
		}
	}
	eng, err := rulegoengine.NewRuleEngine("validate-chain-build", def, rulego.WithConfig(cfg))
	if err != nil {
		return err
	}
	eng.Stop(context.Background())
	return nil
}

// validateInstanceBuild 用 WithVars 把链定义和一组实例参数完整构建一遍（不入池）：
// 引用到的变量缺值、节点未注册、Init 失败都在此暴露；同样关闭端点，不产生运行副作用
func validateInstanceBuild(chainDsl []byte, inst model.ChainInstance, cfg types.Config) error {
	def, err := model.InstanceDefinition(chainDsl)
	if err != nil {
		return err
	}
	cfg.EndpointEnabled = false
	eng, err := rulegoengine.NewRuleEngine("validate-instance-build", def, rulego.WithConfig(cfg), types.WithVars(inst.Vars))
	if err != nil {
		return err
	}
	eng.Stop(context.Background())
	return nil
}

func (m *Module) Deploy(username, chainId string) error {
	// 执行、状态这些运行期接口都认实例运行 id，启停保持一致：传实例 id 就是启停该实例
	if owner, key, ok := m.resolveInstance(username, chainId); ok {
		return m.OperateInstance(username, owner, key, "start")
	}
	unlock := m.lockChainOp(username, chainId)
	defer unlock()
	return m.deployLocked(username, chainId, true)
}

// deployLocked 部署/重载链；validate=false 用于 SaveAndLoad 已在落库前完成校验的场景
func (m *Module) deployLocked(username, chainId string, validate bool) error {
	ue, err := m.getUserEngine(username)
	if err != nil {
		return err
	}
	def, err := ue.RuleStore().Get(username, chainId)
	if err != nil {
		return err
	}
	var ruleChain types.RuleChain
	if err = json.Unmarshal(def, &ruleChain); err != nil {
		return err
	}
	ruleChain.RuleChain.Disabled = false
	def, err = json.Marshal(ruleChain)
	if err != nil {
		return err
	}
	if validate {
		if err = validateChainStructure(def, ue.RuleConfig()); err != nil {
			return fmt.Errorf("validate chain: %w", err)
		}
		if err = validateChainForDeploy(def, &ruleChain, ue.RuleConfig()); err != nil {
			return err
		}
	}
	if model.HasInstances(&ruleChain) {
		// 带实例的链：对齐运行态（默认执行器 + 实例）。保存/部署全量重建在跑的实例——
		// 模板（链 DSL）变了要让新逻辑对每个实例生效，只动参数才走实例接口的精准重建
		err = m.refreshInstances(ue, chainId, def)
	} else if ruleEngine, ok := ue.GetEngine(chainId); ok {
		err = ruleEngine.ReloadSelf(def)
	} else {
		_, err = ue.Pool().New(chainId, def, rulego.WithConfig(ue.RuleConfig()))
	}
	m.saveRuleChain(ue, ruleChain, err)
	if err == nil {
		m.fireDeployed(username, chainId, def)
	}
	return err
}

func (m *Module) Undeploy(username, chainId string) error {
	if owner, key, ok := m.resolveInstance(username, chainId); ok {
		return m.OperateInstance(username, owner, key, "stop")
	}
	unlock := m.lockChainOp(username, chainId)
	defer unlock()
	return m.undeployLocked(username, chainId)
}

func (m *Module) undeployLocked(username, chainId string) error {
	// 下线会把链移出引擎池，内置智能体禁止下线
	if m.isSystemAgentID(username, chainId) {
		return errors.New("系统内置智能体不允许下线")
	}
	ue, err := m.getUserEngine(username)
	if err != nil {
		return err
	}
	def, err := ue.RuleStore().Get(username, chainId)
	if err != nil {
		return err
	}
	var ruleChain types.RuleChain
	if err = json.Unmarshal(def, &ruleChain); err != nil {
		return err
	}
	// 实例的 enabled 标记保留，重新部署时恢复同一组实例
	stopChain(ue, chainId)
	ruleChain.RuleChain.Disabled = true
	b, err := json.Marshal(ruleChain)
	if err != nil {
		return err
	}
	if err = ue.RuleStore().Save(username, chainId, b); err != nil {
		return err
	}
	m.fireUndeployed(username, chainId, b)
	return nil
}

// AddLifecycleListener 注册链生命周期监听器（线程安全），须在 App.Start() 之前调用。
func (m *Module) AddLifecycleListener(listener services.ChainLifecycleListener) {
	m.listenersMu.Lock()
	defer m.listenersMu.Unlock()
	m.lifecycleListeners = append(m.lifecycleListeners, listener)
}

func (m *Module) fireDeployed(username, chainId string, dsl []byte) {
	m.broadcast(services.ChainLifecycleEvent{Username: username, ChainId: chainId, DSL: dsl},
		func(l services.ChainLifecycleListener, e services.ChainLifecycleEvent) { l.OnDeployed(e) })
}

func (m *Module) fireUndeployed(username, chainId string, dsl []byte) {
	m.broadcast(services.ChainLifecycleEvent{Username: username, ChainId: chainId, DSL: dsl},
		func(l services.ChainLifecycleListener, e services.ChainLifecycleEvent) { l.OnUndeployed(e) })
}

func (m *Module) fireSaved(username, chainId string, dsl []byte) {
	m.broadcast(services.ChainLifecycleEvent{Username: username, ChainId: chainId, DSL: dsl},
		func(l services.ChainLifecycleListener, e services.ChainLifecycleEvent) { l.OnSaved(e) })
}

func (m *Module) fireDeleted(username, chainId string, dsl []byte) {
	m.broadcast(services.ChainLifecycleEvent{Username: username, ChainId: chainId, DSL: dsl},
		func(l services.ChainLifecycleListener, e services.ChainLifecycleEvent) { l.OnDeleted(e) })
}

// broadcast 向所有监听器派发事件，单个监听器 panic 不影响其他。
func (m *Module) broadcast(event services.ChainLifecycleEvent, invoke func(services.ChainLifecycleListener, services.ChainLifecycleEvent)) {
	for _, l := range m.snapshotListeners() {
		m.safeNotify(l, func(l services.ChainLifecycleListener) { invoke(l, event) })
	}
}

func (m *Module) snapshotListeners() []services.ChainLifecycleListener {
	m.listenersMu.RLock()
	defer m.listenersMu.RUnlock()
	snapshot := make([]services.ChainLifecycleListener, len(m.lifecycleListeners))
	copy(snapshot, m.lifecycleListeners)
	return snapshot
}

// safeNotify 调用单个监听器，捕获 panic 避免影响其他监听器或主流程。
func (m *Module) safeNotify(l services.ChainLifecycleListener, invoke func(services.ChainLifecycleListener)) {
	defer func() {
		if r := recover(); r != nil {
			m.logger.Errorf("chain lifecycle listener panic: %v", r)
		}
	}()
	invoke(l)
}

func (m *Module) Delete(username, chainId string) error {
	unlock := m.lockChainOp(username, chainId)
	defer unlock()
	ue, err := m.getUserEngine(username)
	if err != nil {
		return err
	}
	chain, err := ue.RuleStore().GetAsRuleChain(username, chainId)
	if err != nil {
		return err
	}
	if m.isSystemAgent(chain) || m.isSystemAgentID(username, chainId) {
		return fmt.Errorf("系统内置智能体不允许删除")
	}
	// 实例随链文件一起删除，运行中的实例与调试数据一并清理
	stopChain(ue, chainId)
	for _, inst := range model.ParseInstances(&chain) {
		runlog.DefaultDebugDataStore.Clear(username, model.InstanceId(chainId, inst.Key))
	}
	if err = ue.RuleStore().Delete(username, chainId); err != nil {
		return err
	}
	// 链已删除，调试数据不再有意义，随链清理避免内存滞留
	runlog.DefaultDebugDataStore.Clear(username, chainId)
	m.fireDeleted(username, chainId, nil)
	return nil
}

// rejectInstance 实例运行 id 不能当链 id 用：实例的基础信息和配置随所属链，
// 单独保存会多出一条与实例同名的链
func (m *Module) rejectInstance(username, chainId string) error {
	if _, _, ok := m.resolveInstance(username, chainId); ok {
		return fmt.Errorf("%s is an instance, change it through the instance API of its rule chain", chainId)
	}
	return nil
}

func (m *Module) SaveBaseInfo(username, chainId string, baseInfo types.RuleChainBaseInfo) error {
	if chainId == "" {
		return errors.New("chainId is empty")
	}
	if err := m.rejectInstance(username, chainId); err != nil {
		return err
	}
	unlock := m.lockChainOp(username, chainId)
	defer unlock()
	// 保护服务端字段：禁止通过基础信息注入 systemAgent 标记（否则任意链可伪装为不可删除的系统智能体）
	if baseInfo.AdditionalInfo != nil {
		delete(baseInfo.AdditionalInfo, constants.KeySystemAgent)
	}
	ue, err := m.getUserEngine(username)
	if err != nil {
		return err
	}
	_ = ue.SaveSetting(constants.SettingKeyLatestChainId, chainId)
	// 带实例的链只能改存储 DSL：池里按链 id 常驻的默认执行器拿的是剥掉实例数组的定义，
	// 在它的快照上改会把实例洗掉
	ruleEngine, ok := ue.GetEngine(chainId)
	if ok && !storedChainInstanced(ue, username, chainId) {
		// 在 DSL 快照的副本上修改：直接改运行中引擎的 Definition 会与消息执行路径
		// 并发读写 AdditionalInfo map，触发进程级 fatal（不可 recover）
		def, err := snapshotDefinition(ruleEngine)
		if err != nil {
			return err
		}
		m.applyBaseInfo(def, chainId, baseInfo)
		m.fillAdditionalInfo(ue, def)
		defBytes, err := json.Marshal(def)
		if err != nil {
			return err
		}
		if err := ruleEngine.ReloadSelf(defBytes); err != nil {
			return err
		}
		formatted, err := json.Format(defBytes)
		if err != nil {
			return err
		}
		return ue.RuleStore().Save(username, chainId, formatted)
	}
	// 引擎未命中不等于链不存在：已下线的链不在引擎池里。
	// 存储已有该链时在存储 DSL 副本上合并基础信息，保持下线状态，不重新上线
	if stored, err := ue.RuleStore().Get(username, chainId); err == nil {
		var def types.RuleChain
		if err := json.Unmarshal(stored, &def); err != nil {
			return err
		}
		m.applyBaseInfo(&def, chainId, baseInfo)
		m.fillAdditionalInfo(ue, &def)
		defBytes, err := json.Marshal(def)
		if err != nil {
			return err
		}
		formatted, err := json.Format(defBytes)
		if err != nil {
			return err
		}
		if err := ue.RuleStore().Save(username, chainId, formatted); err != nil {
			return err
		}
		// 带实例的链：变更要重建运行中的实例才生效
		return m.refreshInstances(ue, chainId, formatted)
	} else if !store.IsRuleChainNotFound(err) {
		// 其他错误不能当“链不存在”往下新建：读库瞬时失败时新建会把已有链覆盖成空链
		return err
	}
	def := types.RuleChain{RuleChain: baseInfo}
	// 新建链不允许带 @（预留给实例运行 id）
	if strings.Contains(chainId, "@") {
		return errors.New("invalid rule chain id: @ is reserved for instances")
	}
	def.RuleChain.ID = chainId
	m.fillAdditionalInfo(ue, &def)
	defBytes, err := json.Marshal(def)
	if err != nil {
		return err
	}
	if err := ue.RuleStore().Save(username, chainId, defBytes); err != nil {
		return err
	}
	// 旧客户端不带 disabled（false）时保持建即部署；显式 disabled=true 只落库不上线
	if !def.RuleChain.Disabled {
		if _, err := ue.Pool().New(chainId, defBytes, rulego.WithConfig(ue.RuleConfig())); err != nil {
			if delErr := ue.RuleStore().Delete(username, chainId); delErr != nil {
				m.logger.Errorf("rollback newly created chain %s after deploy failure: %v", chainId, delErr)
			}
			return err
		}
	}
	return nil
}

// applyBaseInfo 把基础信息合并进链定义：保留定义里已有的 systemAgent 标记
// （系统智能体编辑后仍保持受保护），其余字段以提交的 baseInfo 为准。
// 实例只经实例管理接口修改，始终沿用链里现存的
func (m *Module) applyBaseInfo(def *types.RuleChain, chainId string, baseInfo types.RuleChainBaseInfo) {
	sysAgent, _ := def.RuleChain.GetAdditionalInfo(constants.KeySystemAgent)
	oldInstances := model.ParseInstances(def)
	def.RuleChain.AdditionalInfo = baseInfo.AdditionalInfo
	if def.RuleChain.AdditionalInfo == nil {
		def.RuleChain.AdditionalInfo = make(map[string]interface{})
	}
	if sysAgent != nil {
		def.RuleChain.AdditionalInfo[constants.KeySystemAgent] = sysAgent
	}
	model.SetInstances(def, oldInstances)
	// Keep the chain ID aligned with the storage key.
	def.RuleChain.ID = chainId
	def.RuleChain.Name = baseInfo.Name
	def.RuleChain.Root = baseInfo.Root
	def.RuleChain.DebugMode = baseInfo.DebugMode
	_ = maps.Map2Struct(baseInfo.Configuration, &def.RuleChain.Configuration)
}

func (m *Module) SaveConfiguration(username, chainId string, key string, configuration interface{}) error {
	if chainId == "" {
		return errors.New("chainId is empty")
	}
	if err := m.rejectInstance(username, chainId); err != nil {
		return err
	}
	unlock := m.lockChainOp(username, chainId)
	defer unlock()
	ue, err := m.getUserEngine(username)
	if err != nil {
		return err
	}
	_ = ue.SaveSetting(constants.SettingKeyLatestChainId, chainId)
	// 带实例的链只能改存储 DSL，原因同 SaveBaseInfo
	ruleEngine, ok := ue.GetEngine(chainId)
	if !ok || storedChainInstanced(ue, username, chainId) {
		if err := m.saveConfigurationToStore(ue, username, chainId, key, configuration); err != nil {
			return err
		}
		// 带实例的链：变更要重建运行中的实例才生效
		stored, err := ue.RuleStore().Get(username, chainId)
		if err != nil {
			return err
		}
		return m.refreshInstances(ue, chainId, stored)
	}
	self, err := snapshotDefinition(ruleEngine)
	if err != nil {
		return err
	}
	if self.RuleChain.Configuration == nil {
		self.RuleChain.Configuration = make(types.Configuration)
	}
	self.RuleChain.Configuration[key] = configuration
	m.fillAdditionalInfo(ue, self)
	defBytes, err := json.Marshal(self)
	if err != nil {
		return err
	}
	if err := ruleEngine.ReloadSelf(defBytes); err != nil {
		return err
	}
	formatted, err := json.Format(defBytes)
	if err != nil {
		return err
	}
	return ue.RuleStore().Save(username, chainId, formatted)
}

// saveConfigurationToStore 在存储 DSL 副本上落链配置，保持链的上线状态：已下线的链
// 不在引擎池，直接改存储，避免「改个变量把链改没/悄悄上线」；带实例的链只能走这里
func (m *Module) saveConfigurationToStore(ue services.UserEngine, username, chainId, key string, configuration interface{}) error {
	stored, err := ue.RuleStore().Get(username, chainId)
	if err != nil {
		if store.IsRuleChainNotFound(err) {
			return errors.New("chain not found: " + chainId)
		}
		return err
	}
	var self types.RuleChain
	if err := json.Unmarshal(stored, &self); err != nil {
		return err
	}
	if self.RuleChain.Configuration == nil {
		self.RuleChain.Configuration = make(types.Configuration)
	}
	self.RuleChain.Configuration[key] = configuration
	m.fillAdditionalInfo(ue, &self)
	defBytes, err := json.Marshal(self)
	if err != nil {
		return err
	}
	formatted, err := json.Format(defBytes)
	if err != nil {
		return err
	}
	return ue.RuleStore().Save(username, chainId, formatted)
}

// snapshotDefinition 从引擎 DSL 快照反序列化出可安全修改的定义副本。
func snapshotDefinition(ruleEngine types.RuleEngine) (*types.RuleChain, error) {
	var def types.RuleChain
	if err := json.Unmarshal(ruleEngine.DSL(), &def); err != nil {
		return nil, err
	}
	return &def, nil
}

func (m *Module) SetMainChainId(username, chainId string) error {
	ue, err := m.getUserEngine(username)
	if err != nil {
		return err
	}
	return ue.SetMainChainId(chainId)
}

func (m *Module) GetEngine(username, chainId string) (types.RuleEngine, bool) {
	ue, ok := m.engine.Get(username)
	if !ok {
		return nil, false
	}
	return ue.GetEngine(chainId)
}

func (m *Module) GetRuleConfig(username string) types.Config {
	ue, ok := m.engine.Get(username)
	if !ok {
		return types.Config{}
	}
	return ue.RuleConfig()
}

func (m *Module) GetSetting(username, key string) string {
	ue, ok := m.engine.Get(username)
	if !ok {
		return ""
	}
	return ue.GetSetting(key)
}

func (m *Module) ComponentService(username string) services.UserEngine {
	ue, ok := m.engine.Get(username)
	if !ok {
		return nil
	}
	return ue
}

// EngineManager 返回引擎管理器
func (m *Module) EngineManager() services.EngineManager {
	return m.engine
}

func (m *Module) MCPService(username string) interface{} {
	return (*mcpServiceStub)(nil)
}

// mcpServiceStub 占位实现，由 with_ai 构建标签下的真实实现替换
type mcpServiceStub struct{}

func (s *mcpServiceStub) Name() string { return "mcp (not enabled)" }

func (m *Module) fillAdditionalInfo(ue services.UserEngine, def *types.RuleChain) {
	if def.RuleChain.AdditionalInfo == nil {
		def.RuleChain.AdditionalInfo = make(map[string]interface{})
	}
	def.RuleChain.AdditionalInfo[constants.KeyUsername] = ue.Username()
	nowStr := time.Now().Format("2006/01/02 15:04:05")
	if _, ok := def.RuleChain.AdditionalInfo["createTime"]; !ok {
		def.RuleChain.AdditionalInfo["createTime"] = nowStr
	}
	def.RuleChain.AdditionalInfo["updateTime"] = nowStr
}

func (m *Module) isSystemAgent(ruleChain types.RuleChain) bool {
	if v, ok := ruleChain.RuleChain.GetAdditionalInfo(constants.KeySystemAgent); ok {
		if b, ok := v.(bool); ok && b {
			return true
		}
	}
	return false
}

// isSystemAgentID 以磁盘目录（dataDir/system/agents/<chainId>）判定内置智能体。
// 磁盘模板不带 systemAgent 标记，标记会随链重装落库而丢失，保护判定须以目录为准。
func (m *Module) isSystemAgentID(username, chainId string) bool {
	if username != m.cfg.DefaultUsername || chainId == "" || strings.ContainsAny(chainId, `/\`) {
		return false
	}
	_, err := os.Stat(filepath.Join(m.cfg.DataDir, constants.DirSystemAgents, chainId))
	return err == nil
}

// isSystemAgentEngine 判断引擎对应的规则链是否为系统智能体。
// 用于跨用户执行回退的鉴权：仅系统智能体（部署在 DefaultUsername 名下的共享链）
// 允许被其他用户执行，避免访问 admin 的私有链。
// 注：纯匿名免登陆请求 username 已是 DefaultUsername，不会进入调用此方法的回退分支。
func (m *Module) isSystemAgentEngine(e types.RuleEngine) bool {
	if e == nil {
		return false
	}
	if def := e.RootRuleChainCtx().Definition(); def != nil {
		if v, ok := def.RuleChain.GetAdditionalInfo(constants.KeySystemAgent); ok {
			if b, ok := v.(bool); ok {
				return b
			}
		}
	}
	return false
}

func (m *Module) saveRuleChain(ue services.UserEngine, ruleChain types.RuleChain, whenErr error) {
	if whenErr != nil {
		ruleChain.RuleChain.PutAdditionalInfo(constants.AddiKeyMessage, whenErr.Error())
	}
	if def, err := json.Marshal(ruleChain); err == nil {
		_ = ue.RuleStore().Save(ue.Username(), ruleChain.RuleChain.ID, def)
	}
}
