package runlog

import (
	"context"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/rulego/rulego/api/types"
	"github.com/rulego/rulego/server/app"
	"github.com/rulego/rulego/server/config"
	"github.com/rulego/rulego/server/internal/runlogutil"
	"github.com/rulego/rulego/server/model"
	"github.com/rulego/rulego/server/services"
	"github.com/rulego/rulego/server/store"
	"github.com/rulego/rulego/utils/json"
)

const (
	ModuleName = "runlog"
	Priority   = 45
)

// Module runlog 模块：注册运行日志服务与调试数据服务。
// 运行日志的写入路径——引擎 OnRuleChainCompleted 回调经 RunLogService 落库；
// 调试数据（双击节点查看）走 store.DebugDataStore + WebSocket 推送，不经本模块的持久化。
type Module struct {
	cfg    *config.Config
	logger types.Logger
	asyncW *asyncRunLogWriter
}

func New() *Module {
	return &Module{}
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
	// 调试数据每节点缓存上限，配置缺省回退 60
	DefaultDebugDataStore = newDebugDataService(m.debugBackend(storeProvider), m.cfg.MaxNodeLogSize)
	var isChain func(username, chainID string) bool
	if mgr, err := app.GetAs[services.EngineManager](ctx.Container, services.KeyEngineManager); err == nil {
		isChain = func(username, chainID string) bool {
			ue, ok := mgr.Get(username)
			if !ok {
				return false
			}
			_, err := ue.RuleStore().Get(username, chainID)
			return err == nil
		}
	}
	m.initDefaultService(storeProvider, isChain)
	if err := ctx.Container.Register(services.KeyRunLogService, services.RunLogService(defaultRunLogService)); err != nil {
		return err
	}
	return nil
}

func (m *Module) Start(_ context.Context) error {
	if m.asyncW != nil {
		m.asyncW.Start()
	}
	return nil
}
func (m *Module) Stop(_ context.Context) error {
	if m.asyncW != nil {
		m.asyncW.Stop()
	}
	return nil
}

// debugBackend 宿主 StoreProvider 实现了 store.DebugDataStoreProvider 就用它的
// （多副本共享），否则回退进程内存。
func (m *Module) debugBackend(provider store.StoreProvider) store.DebugDataStore {
	p, ok := provider.(store.DebugDataStoreProvider)
	if !ok {
		return newMemoryDebugStore()
	}
	backend, err := p.GetDebugDataStore()
	if err != nil {
		m.logger.Errorf("init debug data store error: %s", err.Error())
		return newMemoryDebugStore()
	}
	if backend == nil {
		m.logger.Errorf("debug data store provider returned nil, fallback to memory")
		return newMemoryDebugStore()
	}
	return backend
}

func (m *Module) initDefaultService(storeProvider store.StoreProvider, isChain func(username, chainID string) bool) {
	s, err := storeProvider.GetRunLogStore()
	if err != nil {
		m.logger.Errorf("init run log store error: %s", err.Error())
	} else {
		// Off 级根本不写日志，无需异步队列，直接走底层 store（实际不会被调用）
		if runlogutil.ParseLevel(m.cfg.RunLogMode) == runlogutil.LevelOff {
			defaultRunLogService = &runLogServiceImpl{
				cfg:     m.cfg,
				logger:  m.logger,
				store:   s,
				isChain: isChain,
			}
			return
		}
		// 非 Off 级套异步队列，避免回调路径阻塞规则链执行
		m.asyncW = newAsyncRunLogWriter(s, m.logger)
		defaultRunLogService = &runLogServiceImpl{
			cfg:     m.cfg,
			logger:  m.logger,
			store:   m.asyncW,
			isChain: isChain,
		}
	}
}

var defaultRunLogService services.RunLogService

// DefaultDebugDataStore 调试数据服务（节点双击查看 + WebSocket 推送的来源）。
// Module.Init 按宿主注入替换后端，默认进程内存。
var DefaultDebugDataStore = newDebugDataService(newMemoryDebugStore(), 0)

// runLogMsgSummaryMax 消息摘要（msgData）的最大字节数；完整内容在 detail 级的 Logs 里
const runLogMsgSummaryMax = 512

// truncateSummary 按 UTF-8 边界截断，避免把多字节字符切成乱码
func truncateSummary(s string) string {
	if len(s) <= runLogMsgSummaryMax {
		return s
	}
	cut := runLogMsgSummaryMax
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

type runLogServiceImpl struct {
	cfg        *config.Config
	logger     types.Logger
	store      store.RunLogStore
	isChain    func(username, chainID string) bool
	chainCache sync.Map
}

// chainExists 带缓存判断 id 是否为真实链，避免实例运行完成时每次查存储
func (s *runLogServiceImpl) chainExists(username, chainID string) bool {
	if s.isChain == nil {
		return false
	}
	key := username + "\x00" + chainID
	if v, ok := s.chainCache.Load(key); ok {
		return v.(bool)
	}
	exists := s.isChain(username, chainID)
	s.chainCache.Store(key, exists)
	return exists
}

func (s *runLogServiceImpl) SaveRunLog(username string, ctx types.RuleContext, snapshot types.RuleChainRunSnapshot, level runlogutil.Level, triggerSource string) error {
	snapshot.Id = time.Now().Format("20060102150405000") + "_" + snapshot.Id

	// 成败推导：detail 级 snapshot.Logs 非空，直接扫节点错误；
	// summary 级不收集节点日志，回退到 ctx.GetErr()。
	success := true
	var errorMsg string
	var errorNode string
	if len(snapshot.Logs) > 0 {
		for _, l := range snapshot.Logs {
			if l.Err != "" {
				success = false
				errorMsg = l.Err
				errorNode = l.Id
				break
			}
		}
	} else if ctx != nil {
		if err := ctx.GetErr(); err != nil {
			success = false
			errorMsg = err.Error()
		}
	}

	// 实例运行的引擎 id 是 链id@键：按引擎 id 落库，实例执行就进不了链的运行记录列表
	//（按链 id 查询）。拆回链 id 归档，键记入 InstanceKey；存储中确有同名链时不拆，
	// 兼容历史含 @ 的链 id
	chainId := snapshot.RuleChain.RuleChain.ID
	instanceKey := ""
	if owner, key, ok := model.SplitInstanceId(chainId); ok {
		if !s.chainExists(username, chainId) {
			chainId = owner
			instanceKey = key
		}
	}
	event := model.Event{
		Id:            snapshot.Id,
		ChainId:       chainId,
		ChainName:     snapshot.RuleChain.RuleChain.Name,
		StartTs:       snapshot.StartTs,
		EndTs:         snapshot.EndTs,
		DurationMs:    snapshot.EndTs - snapshot.StartTs,
		Success:       success,
		ErrorMsg:      errorMsg,
		ErrorNode:     errorNode,
		TriggerSource: triggerSource,
		InstanceKey:   instanceKey,
		Level:         level.String(),
	}
	// EndTs 未赋值等异常下差值为负，钳为 0 保证非负
	if event.DurationMs < 0 {
		event.DurationMs = 0
	}
	// 逐节点日志只在 detail 级序列化，summary 级保持零开销
	if level == runlogutil.LevelDetail {
		logsBytes, err := json.Marshal(snapshot.Logs)
		if err != nil {
			s.logger.Errorf("SaveRunLog marshal logs error: %v", err)
			return err
		}
		event.Logs = logsBytes
	}
	// 消息摘要统一取链的出口消息（所有级别一致；detail 级的完整
	// 入口/出口消息在每个节点的 Logs 里，前端自行取用）
	if ctx != nil {
		out := ctx.GetOut()
		event.MsgType = out.Type
		event.MsgData = truncateSummary(out.GetData())
	}
	return s.store.Save(username, event)
}

func (s *runLogServiceImpl) List(username, chainId string, startTime, endTime time.Time, size, page int) ([]model.Event, int, error) {
	return s.store.List(username, chainId, startTime, endTime, size, page)
}

func (s *runLogServiceImpl) Get(username, logId string) (model.Event, error) {
	return s.store.Get(username, logId)
}

func (s *runLogServiceImpl) Delete(username, logId string) error {
	return s.store.Delete(username, logId)
}

func (s *runLogServiceImpl) DeleteByChainId(username, chainId string) error {
	return s.store.DeleteByChainId(username, chainId)
}
