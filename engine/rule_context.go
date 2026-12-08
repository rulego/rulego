/*
 * Copyright 2025 The RuleGo Authors.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package engine

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rulego/rulego/api/types"
	"github.com/rulego/rulego/utils/cache"
)

// Ensuring DefaultRuleContext implements types.RuleContext interface.
var _ types.RuleContext = (*DefaultRuleContext)(nil)

// GetEnv 获取环境变量和元数据
func (ctx *DefaultRuleContext) getEnv(msg types.RuleMsg, useMetadata bool, nodeIds ...string) map[string]interface{} {
	// 预分配合适大小的map，减少扩容开销
	capacity := 9 // 基础字段数量：id, ts, data, msgType, dataType, msg, metadata
	if msg.Metadata != nil && useMetadata {
		// 估算metadata的键值对数量
		capacity += 8 // 常见metadata数量的估计值
	}

	evn := make(map[string]interface{}, capacity)

	if ctx.Config().Properties != nil {
		evn[types.Global] = ctx.Config().Properties.Values()
	}
	if ctx.ruleChainCtx != nil {
		evn[types.Vars] = ctx.ruleChainCtx.vars
	}

	// 设置基础字段
	evn[types.IdKey] = msg.Id
	evn[types.TsKey] = msg.Ts
	evn[types.DataKey] = msg.GetData()
	evn[types.MsgTypeKey] = msg.Type
	evn[types.DataTypeKey] = msg.DataType

	// 优化JSON数据处理
	if msg.DataType == types.JSON {
		if jsonData, err := msg.GetJsonData(); err == nil {
			evn[types.MsgKey] = jsonData
		} else {
			evn[types.MsgKey] = msg.GetData()
		}
	} else {
		evn[types.MsgKey] = msg.GetData()
	}

	// 处理metadata - 使用零拷贝ForEach优化
	if msg.Metadata != nil {
		if useMetadata {
			// 使用零拷贝ForEach将metadata键值对添加到环境变量中
			msg.Metadata.ForEach(func(k, v string) bool {
				evn[k] = v
				return true // continue iteration
			})
		}
		evn[types.MetadataKey] = msg.Metadata.GetReadOnlyValues()
	}

	return evn
}

// GetEnv 获取环境变量和元数据，支持跨节点取值
// msg: 当前消息
// useMetadata: 是否包含metadata
// 返回包含跨节点数据的上下文map，格式为 nodeId.msg.xx 和 nodeId.metadata.xx
func (ctx *DefaultRuleContext) GetEnv(msg types.RuleMsg, useMetadata bool) map[string]interface{} {
	// 获取基础环境变量和metadata
	baseContext := ctx.getEnv(msg, useMetadata)

	if ctx.nodeOutputCache == nil {
		return baseContext
	}

	// 确定需要访问的节点ID列表
	var targetNodeIds []string
	// 自动获取当前节点的依赖节点ID列表
	if ctx.ruleChainCtx != nil {
		currentNodeId := ctx.GetSelfId()
		targetNodeIds = ctx.ruleChainCtx.GetNodeDependencies(currentNodeId)
	}

	// 为每个节点ID添加跨节点数据
	for _, nodeId := range targetNodeIds {
		if nodeMsg, found := ctx.nodeOutputCache.GetNodeRuleMsg(nodeId); found {
			baseContext[nodeId] = ctx.getEnv(nodeMsg, false)
		}
	}

	return baseContext
}

// ContextObserver tracks the execution state of nodes in the rule chain.
type ContextObserver struct {
	// Map of executed nodes
	executedNodes sync.Map
	// Map of input messages for each node
	nodeInMsgList map[string][]types.WrapperMsg
	// Map of callbacks for node completion events
	nodeDoneEvent map[string]joinNodeCallback
	// Set of join nodes that have fired in this run
	firedJoins map[string]struct{}
	// 是否注册过 join 完成事件，未注册时 executedNode 跳过加锁检查
	hasJoinEvents int32
	// activeJoins 续流未结清的 join 数。续流不计入祖先的 waitingCount（到达即结清），
	// 祖先计数归零时续流可能尚未发出，完成回调须等它归零
	activeJoins int32
	// heldCompletions 因 activeJoins>0 暂扣的完成回调，归零时触发
	heldCompletions []*DefaultRuleContext
	sync.RWMutex
}

// joinArrivalState join 节点收到一条消息后的处理结果
type joinArrivalState int

const (
	// joinArrivalFirst 首条消息：注册完成回调，调用方阻塞等待触发
	joinArrivalFirst joinArrivalState = iota
	// joinArrivalWaiting 后续消息：并入等待列表，join 尚未触发
	joinArrivalWaiting
	// joinArrivalDropped join 已触发完成，本条消息被丢弃
	joinArrivalDropped
)

// addInMsg 记录到达 join 的消息并推进触发判定，首条消息同时完成回调注册。
// 注册必须在锁内完成：首条消息登记与注册之间若存在窗口，并发到达的第二条
// 消息会因查不到完成事件而误判为"已触发"被丢弃。
func (c *ContextObserver) addInMsg(joinNodeId, fromId, lcaNodeId string,
	expectedFromIds map[string]struct{}, joinAncestors map[string][]string, msg types.RuleMsg, errStr string,
	callback func([]types.WrapperMsg)) joinArrivalState {
	c.Lock()
	defer c.Unlock()
	if c.nodeInMsgList == nil {
		c.nodeInMsgList = make(map[string][]types.WrapperMsg)
	}
	if c.nodeDoneEvent == nil {
		c.nodeDoneEvent = make(map[string]joinNodeCallback)
	}
	if _, registered := c.nodeDoneEvent[joinNodeId]; !registered {
		if _, hasList := c.nodeInMsgList[joinNodeId]; hasList {
			//列表已存在而完成事件已被消费：join 已触发过
			return joinArrivalDropped
		}
	}
	c.nodeInMsgList[joinNodeId] = append(c.nodeInMsgList[joinNodeId], types.WrapperMsg{
		Msg:    msg,
		Err:    errStr,
		NodeId: fromId,
	})
	item, registered := c.nodeDoneEvent[joinNodeId]
	if !registered {
		item = joinNodeCallback{
			lcaNodeId:       lcaNodeId,
			joinNodeId:      joinNodeId,
			expectedFromIds: expectedFromIds,
			joinAncestors:   joinAncestors,
			callback:        callback,
		}
		c.nodeDoneEvent[joinNodeId] = item
		atomic.StoreInt32(&c.hasJoinEvents, 1)
	}
	if c.joinReady(joinNodeId, item) {
		c.fireLocked(joinNodeId, item)
	}
	if !registered {
		return joinArrivalFirst
	}
	return joinArrivalWaiting
}

// getInMsgList retrieves the list of input messages for a specific join node.
func (c *ContextObserver) getInMsgList(joinNodeId string) []types.WrapperMsg {
	if c.nodeInMsgList == nil {
		return nil
	}
	c.RLock()
	defer c.RUnlock()
	return c.nodeInMsgList[joinNodeId]
}

// checkNodesDone checks if all specified nodes have completed execution.
func (c *ContextObserver) checkNodesDone(nodeIds ...string) bool {
	for _, nodeId := range nodeIds {
		if _, ok := c.executedNodes.Load(nodeId); !ok {
			return false
		}
	}
	return true
}

// joinReady 判定 join 是否满足放行条件：
//  1. 全部前驱已送达——不连入本节点的分支不参与等待；
//  2. LCA 子树已排空，且未送达的前驱都不在其他 join 下游——
//     条件分支未执行的前驱靠这一条放行，不必等到超时。
func (c *ContextObserver) joinReady(joinNodeId string, item joinNodeCallback) bool {
	if len(item.expectedFromIds) > 0 && c.allExpectedDelivered(joinNodeId, item.expectedFromIds) {
		return true
	}
	if item.lcaNodeId == "" || !c.checkNodesDone(item.lcaNodeId) {
		return false
	}
	delivered := c.deliveredFromIds(joinNodeId)
	for id := range item.expectedFromIds {
		if _, ok := delivered[id]; ok {
			continue
		}
		for _, ancestorJoin := range item.joinAncestors[id] {
			if c.joinLive(ancestorJoin) {
				return false
			}
		}
	}
	return true
}

// joinLive join 是否仍可能产生续流：已收到消息仍在等待触发，或已触发/已超时
// 但子树（含超时后的 Failure 续流）尚未排空。续流对祖先计数不可见（到达即
// 结清），子树排空前不能判死，executedNodes 即排空标记。从未收到消息的
// join 说明其所在分支未执行，不会再向下游投递，不阻塞 LCA 排空兜底。
// 须持有写锁调用。
func (c *ContextObserver) joinLive(joinNodeId string) bool {
	if _, drained := c.executedNodes.Load(joinNodeId); drained {
		return false
	}
	if _, fired := c.firedJoins[joinNodeId]; fired {
		return true
	}
	_, pending := c.nodeDoneEvent[joinNodeId]
	return pending
}

// allExpectedDelivered join 的前驱是否全部送达
func (c *ContextObserver) allExpectedDelivered(joinNodeId string, expected map[string]struct{}) bool {
	delivered := c.deliveredFromIds(joinNodeId)
	for id := range expected {
		if _, ok := delivered[id]; ok {
			continue
		}
		return false
	}
	return true
}

// deliveredFromIds 已送达消息的去重来源节点集合
func (c *ContextObserver) deliveredFromIds(joinNodeId string) map[string]struct{} {
	list := c.nodeInMsgList[joinNodeId]
	delivered := make(map[string]struct{}, len(list))
	for _, w := range list {
		if w.NodeId != "" {
			delivered[w.NodeId] = struct{}{}
		}
	}
	return delivered
}

// markTrue 预装箱的 bool 值，供 sync.Map Store 复用，避免每次装箱分配
var markTrue interface{} = true

// executedNode marks a node as executed and checks for any completed join nodes.
func (c *ContextObserver) executedNode(nodeId string) {
	// 去重：同一节点跨消息只记录一次，避免重复 Store 的分配开销
	if _, ok := c.executedNodes.Load(nodeId); !ok {
		c.executedNodes.Store(nodeId, markTrue)
	}
	// 无 join 事件的链没有可触发的回调，跳过加锁检查
	if atomic.LoadInt32(&c.hasJoinEvents) == 1 {
		c.checkAndTrigger()
	}
}

// checkAndTrigger checks for completed join nodes and triggers their callbacks.
func (c *ContextObserver) checkAndTrigger() {
	c.Lock()
	defer c.Unlock()

	if c.nodeDoneEvent != nil {
		for joinNodeId, item := range c.nodeDoneEvent {
			if c.joinReady(joinNodeId, item) {
				c.fireLocked(joinNodeId, item)
			}
		}
	}
}

// fireLocked 触发 join 完成回调并消费完成事件，须持有写锁调用。
// 回调在锁内同步执行。
func (c *ContextObserver) fireLocked(joinNodeId string, item joinNodeCallback) {
	delete(c.nodeDoneEvent, joinNodeId)
	if c.firedJoins == nil {
		c.firedJoins = make(map[string]struct{})
	}
	c.firedJoins[joinNodeId] = struct{}{}
	msgList := c.nodeInMsgList[joinNodeId]
	if msgList == nil {
		msgList = []types.WrapperMsg{}
	}
	item.callback(msgList)
}

// continuationStarted join 续流开始，activeJoins 加一
func (c *ContextObserver) continuationStarted() {
	c.Lock()
	c.activeJoins++
	c.Unlock()
}

// holdCompletion 有 join 续流未结清时扣住完成回调，返回 true 表示已扣住
func (c *ContextObserver) holdCompletion(ctx *DefaultRuleContext) bool {
	c.Lock()
	defer c.Unlock()
	if c.activeJoins == 0 {
		return false
	}
	c.heldCompletions = append(c.heldCompletions, ctx)
	return true
}

// continuationSettled join 续流结清，activeJoins 减一；归零时触发扣住的完成回调
func (c *ContextObserver) continuationSettled() {
	c.Lock()
	c.activeJoins--
	var held []*DefaultRuleContext
	if c.activeJoins <= 0 {
		held, c.heldCompletions = c.heldCompletions, nil
	}
	c.Unlock()
	for _, ctx := range held {
		ctx.onAllNodeCompleted()
	}
}

// joinNodeCallback represents a callback function for when a join node completes.
type joinNodeCallback struct {
	lcaNodeId  string //joinNodeId 节点最近共同祖先节点
	joinNodeId string
	//expectedFromIds join 的全部前驱节点，前驱到齐即放行，不再等待 LCA 子树排空
	expectedFromIds map[string]struct{}
	//joinAncestors 前驱节点 -> 其祖先链上的 join 节点列表。
	//join 吞入消息后择机再发出，分支计数看不见这段续流；LCA 排空时若
	//这些 join 仍可能产生续流，对应前驱不能按"条件分支未执行"提前放行
	joinAncestors map[string][]string
	callback      func([]types.WrapperMsg)
}

// DefaultRuleContext is the default context for message processing in the rule engine.
type DefaultRuleContext struct {
	// Context for sharing semaphores and data across different components.
	context context.Context
	// Configuration settings for the rule engine.
	config types.Config
	// Context of the root rule chain.
	ruleChainCtx *RuleChainCtx
	// Context of the previous node.
	from types.NodeCtx
	// Context of the current node.
	self types.NodeCtx
	// Indicates if this is the first node in the chain.
	isFirst bool
	// Goroutine pool for concurrent execution.
	pool types.Pool
	// Callback function for when the rule chain branch processing ends.
	onEnd types.OnEndFunc
	// Count of child nodes that have not yet completed execution.
	waitingCount int32
	// joinArrivalSettled 标记本上下文到父节点的边已在 TellCollect 到达时提前
	// 结清。本子树（join 续流）完成后的向上传递只能通知，不得再扣减父链计数
	joinArrivalSettled int32
	// settlePending 置 1 表示 join 续流的传播（完成，或到达下游 join）曾在本上下文因
	// waitingCount>0 停下（有分支边未结清）。之后边结清路径把计数归零时据此补触发完成块。
	// 没有它，续流传播与最后到达分支的结清交错时两条路径都不会触发完成回调：
	// 传播侧停在计数>0，结清侧（childDoneWithoutCallback）按设计不触发完成
	settlePending int32
	// joinContinuation 本上下文是否发出了 join 的续流（只有首条到达的上下文会发出）：
	// 0 否，1 在飞，2 已结清（子计数归零）
	joinContinuation int32
	// Parent rule context.
	parentRuleCtx *DefaultRuleContext
	// Event that triggers once when all child nodes have completed, executed only once.
	onAllNodeCompleted func()
	// Indicates if the onAllNodeCompleted function has been executed.
	onAllNodeCompletedDone int32
	// Pool for sub-rule chains.
	ruleChainPool types.RuleEnginePool
	// Indicates whether to skip executing child nodes, default is false.
	skipTellNext bool
	// syncWait marks OnMsgAndWait (synchronous wait) processing. Single-child
	// hops then run inline on the caller goroutine instead of crossing the
	// worker pool; fan-out, stream and async OnMsg still dispatch to the pool.
	// syncWait 标记 OnMsgAndWait 同步等待处理。此时单子节点跳转在调用方 goroutine
	// 内联执行，不再穿越协程池；扇出、stream 与异步 OnMsg 仍交池调度。
	syncWait bool
	// List of aspects.
	aspects types.AspectList
	// List of around aspects.
	aroundAspects []types.AroundAspect
	// List of before aspects.
	beforeAspects []types.BeforeAspect
	// List of after aspects.
	afterAspects []types.AfterAspect
	// Runtime snapshot for debugging and logging.
	runSnapshot *RunSnapshot
	// Observer for join nodes - 延迟初始化
	observer *ContextObserver
	// first node relationType
	relationTypes []string
	// OUT msg
	out types.RuleMsg
	// IN or OUT err
	err        error
	chainCache types.Cache
	// nodeOutputCache 节点输出缓存，用于跨节点取值
	nodeOutputCache *NodeOutputCache
	//该链是否有结束节点
	hasEndNode bool
	// restoreNodeInfo 恢复执行节点信息
	restoreNodeInfo *RestoreNodeInfo
	// debugModeOverride 运行时按消息覆盖调试模式，优先级高于链/节点 DSL 配置
	// 0=继承链或节点配置, 1=强制开启, -1=强制关闭
	debugModeOverride int32
}

// RestoreNodeInfo 恢复执行节点信息
type RestoreNodeInfo struct {
	// NodeRequests 恢复执行节点请求列表
	NodeRequests []types.NodeRequest
}

func (ctx *DefaultRuleContext) GlobalCache() types.Cache {
	return ctx.config.Cache
}

func (ctx *DefaultRuleContext) ChainCache() types.Cache {
	return ctx.chainCache
}

// GetNodeOutputCache 获取节点输出缓存
// GetNodeOutputCache returns the node output cache
func (ctx *DefaultRuleContext) GetNodeOutputCache() *NodeOutputCache {
	return ctx.nodeOutputCache
}

// NewRuleContext creates a new instance of the default rule engine message processing context.
func NewRuleContext(context context.Context, config types.Config, ruleChainCtx *RuleChainCtx, from types.NodeCtx, self types.NodeCtx, pool types.Pool, onEnd types.OnEndFunc, ruleChainPool types.RuleEnginePool) *DefaultRuleContext {
	var chainId string
	// Initialize aspects list.
	var aspects types.AspectList
	if ruleChainCtx != nil {
		aspects = ruleChainCtx.aspects
		chainId = ruleChainCtx.GetNodeId().Id
	}
	var aroundAspects []types.AroundAspect
	var beforeAspects []types.BeforeAspect
	var afterAspects []types.AfterAspect
	if len(aspects) == 0 {
		// If no aspects are defined, use built-in aspects.
		for _, builtinsAspect := range BuiltinsAspects {
			aspects = append(aspects, builtinsAspect.New())
		}
		aroundAspects, beforeAspects, afterAspects = aspects.GetNodeAspects()
	} else if na := ruleChainCtx.nodeAspectsCache; na != nil {
		aroundAspects, beforeAspects, afterAspects = na.around, na.before, na.after
	} else {
		aroundAspects, beforeAspects, afterAspects = aspects.GetNodeAspects()
	}
	var chainCache types.Cache
	if chainId != "" {
		chainCache = cache.NewNamespaceCache(config.Cache, chainId+types.NamespaceSeparator)
	}
	hasEndNode := false
	if ruleChainCtx != nil {
		hasEndNode = ruleChainCtx.HasEndNode()
	}
	// Return a new DefaultRuleContext populated with the provided parameters and aspects.
	return &DefaultRuleContext{
		context:         context,
		config:          config,
		ruleChainCtx:    ruleChainCtx,
		from:            from,
		self:            self,
		isFirst:         from == nil,
		pool:            pool,
		onEnd:           onEnd,
		ruleChainPool:   ruleChainPool,
		aspects:         aspects,
		aroundAspects:   aroundAspects,
		beforeAspects:   beforeAspects,
		afterAspects:    afterAspects,
		observer:        &ContextObserver{},
		chainCache:      chainCache,
		nodeOutputCache: &NodeOutputCache{},
		hasEndNode:      hasEndNode,
	}
}

// RunSnapshot holds the state and logs for a rule chain execution.
type RunSnapshot struct {
	// Unique identifier for the message being processed.
	msgId string
	// Context of the rule chain being executed.
	chainCtx *RuleChainCtx
	// Timestamp marking the start of execution.
	startTs int64
	// Callback function for when the rule chain execution is completed.
	onRuleChainCompletedFunc func(ctx types.RuleContext, snapshot types.RuleChainRunSnapshot)
	// Callback function for when a node execution is completed.
	onNodeCompletedFunc func(ctx types.RuleContext, nodeRunLog types.RuleNodeRunLog)
	// Logs for each node's execution.
	logs map[string]*types.RuleNodeRunLog
	// Custom debug callback function.
	onDebugCustomFunc func(ruleChainId string, flowType string, nodeId string, msg types.RuleMsg, relationType string, err error)
	// Lock for synchronizing access to logs.
	lock sync.RWMutex
	// collectDetail 为 true 时收集逐节点 in/out 消息（detail 级）。summary 级为 false，零开销。
	collectDetail bool
}

// NewRunSnapshot creates a new instance of RunSnapshot with the given parameters.
func NewRunSnapshot(msgId string, chainCtx *RuleChainCtx, startTs int64) *RunSnapshot {
	return &RunSnapshot{
		msgId:    msgId,
		chainCtx: chainCtx,
		startTs:  startTs,
	}
}

// needCollectRunSnapshot determines if there is a need to collect a snapshot of the rule chain execution.
func (r *RunSnapshot) needCollectRunSnapshot() bool {
	return r.collectDetail || r.onRuleChainCompletedFunc != nil || r.onNodeCompletedFunc != nil
}

// collectRunSnapshot collects a snapshot of the rule node's execution state.
func (r *RunSnapshot) collectRunSnapshot(ctx types.RuleContext, flowType string, nodeId string, msg types.RuleMsg, relationType string, err error) {
	if !r.needCollectRunSnapshot() {
		return
	}
	r.lock.Lock()
	// 惰性初始化：不收集运行日志的消息不分配 logs map
	if r.logs == nil {
		r.logs = make(map[string]*types.RuleNodeRunLog)
	}
	nodeLog, ok := r.logs[nodeId]
	if !ok {
		nodeLog = &types.RuleNodeRunLog{
			Id: nodeId,
		}
		r.logs[nodeId] = nodeLog
	}
	// If the flow type is 'In', update the log with the incoming message and timestamp.
	if flowType == types.In {
		nodeLog.InMsg = msg
		nodeLog.StartTs = time.Now().UnixMilli()
	}
	// If the flow type is 'Out', update the log with the outgoing message, relation type, and timestamp.
	var logCopy types.RuleNodeRunLog
	triggerCallback := false
	if flowType == types.Out {
		nodeLog.OutMsg = msg
		nodeLog.RelationType = relationType
		if err != nil {
			nodeLog.Err = err.Error()
		}
		nodeLog.EndTs = time.Now().UnixMilli()
		if r.onNodeCompletedFunc != nil {
			logCopy = *nodeLog
			triggerCallback = true
		}
	}
	// If the flow type is 'Log', append the log item to the node's log items.
	if flowType == types.Log {
		nodeLog.LogItems = append(nodeLog.LogItems, msg.GetData())
	}
	r.lock.Unlock()

	if triggerCallback {
		r.onNodeCompletedFunc(ctx, logCopy)
	}
}

// onDebugCustom invokes the custom debug function with the provided parameters.
func (r *RunSnapshot) onDebugCustom(ruleChainId string, flowType string, nodeId string, msg types.RuleMsg, relationType string, err error) {
	if r.onDebugCustomFunc != nil {
		r.onDebugCustomFunc(ruleChainId, flowType, nodeId, msg, relationType, err)
	}
}

// createRuleChainRunLog creates a log of the entire rule chain's execution.
func (r *RunSnapshot) createRuleChainRunLog(endTs int64) types.RuleChainRunSnapshot {
	// 完成回调触发时分支节点可能仍在写日志，读 logs 须持锁
	r.lock.RLock()
	logs := make([]types.RuleNodeRunLog, 0, len(r.logs))
	for _, item := range r.logs {
		logs = append(logs, *item)
	}
	r.lock.RUnlock()
	// Map iteration order is random, while consumers (run history, run diff)
	// read Logs as an execution timeline: sort by node start time. Entries
	// without an In flow (log-only) carry no StartTs and sort last; msg ts
	// and node id break ties so the order is deterministic.
	sort.SliceStable(logs, func(i, j int) bool {
		ti, tj := logs[i].StartTs, logs[j].StartTs
		if (ti == 0) != (tj == 0) {
			return tj == 0
		}
		if ti != tj {
			return ti < tj
		}
		if logs[i].InMsg.Ts != logs[j].InMsg.Ts {
			return logs[i].InMsg.Ts < logs[j].InMsg.Ts
		}
		return logs[i].Id < logs[j].Id
	})
	ruleChainRunLog := types.RuleChainRunSnapshot{
		RuleChain: *r.chainCtx.SelfDefinition,
		Id:        r.msgId,
		StartTs:   r.startTs,
		EndTs:     endTs,
		Logs:      logs,
	}
	return ruleChainRunLog

}

// onRuleChainCompleted 规则链执行完成时触发。per-call 优先，否则回退到 Config 级全局回调。
func (r *RunSnapshot) onRuleChainCompleted(ctx types.RuleContext) {
	if r.onRuleChainCompletedFunc != nil {
		r.onRuleChainCompletedFunc(ctx, r.createRuleChainRunLog(time.Now().UnixMilli()))
	} else if dc, ok := ctx.(*DefaultRuleContext); ok && dc.config.OnRuleChainCompleted != nil {
		dc.config.OnRuleChainCompleted(ctx, r.createRuleChainRunLog(time.Now().UnixMilli()))
	}
}

// NewNextNodeRuleContext creates a new instance of RuleContext for the next node in the rule engine.
// 预定义常用关系类型的单例 slice，避免重复分配
// Pre-defined singleton slices for common relation types to avoid repeated allocations
var (
	successRelationTypes = []string{types.Success}
	failureRelationTypes = []string{types.Failure}
	trueRelationTypes    = []string{types.True}
	falseRelationTypes   = []string{types.False}
)

// NewNextNodeRuleContext 创建下一个节点的规则上下文
// NewNextNodeRuleContext creates a rule context for the next node
func (ctx *DefaultRuleContext) NewNextNodeRuleContext(nextNode types.NodeCtx) *DefaultRuleContext {
	// Create a new context directly instead of using object pool to avoid data races
	// 但是复用不可变的共享状态以减少内存开销
	nextCtx := &DefaultRuleContext{
		config:        ctx.config,       // 共享配置，不可变
		ruleChainCtx:  ctx.ruleChainCtx, // 共享规则链上下文
		from:          ctx.self,
		self:          nextNode,
		pool:          ctx.pool, // 共享协程池
		onEnd:         ctx.onEnd,
		ruleChainPool: ctx.ruleChainPool, // 共享规则链池
		context:       ctx.context,       // 直接复用context，避免调用GetContext()
		parentRuleCtx: ctx,
		skipTellNext:  ctx.skipTellNext,
		syncWait:      ctx.syncWait,

		// 共享切面列表，它们在运行时不会改变
		aroundAspects: ctx.aroundAspects,
		beforeAspects: ctx.beforeAspects,
		afterAspects:  ctx.afterAspects,

		// 共享运行时状态
		runSnapshot: ctx.runSnapshot,
		// 子context共享observer
		observer:        ctx.observer, // 共享observer实例
		err:             ctx.err,
		chainCache:      ctx.chainCache,      // 共享缓存
		nodeOutputCache: ctx.nodeOutputCache, // 共享节点输出缓存

		hasEndNode: ctx.hasEndNode,
	}
	// 继承 debugModeOverride（1=强制开启, -1=强制关闭, 0=使用节点默认值）
	if v := atomic.LoadInt32(&ctx.debugModeOverride); v != 0 {
		atomic.StoreInt32(&nextCtx.debugModeOverride, v)
	}

	return nextCtx
}

func (ctx *DefaultRuleContext) TellSuccess(msg types.RuleMsg) {
	ctx.tell(msg, nil, types.Success)
}

func (ctx *DefaultRuleContext) TellFailure(msg types.RuleMsg, err error) {
	ctx.tell(msg, err, types.Failure)
}

func (ctx *DefaultRuleContext) TellNext(msg types.RuleMsg, relationTypes ...string) {
	ctx.tell(msg, nil, relationTypes...)
}

func (ctx *DefaultRuleContext) TellSelf(msg types.RuleMsg, delayMs int64) {
	time.AfterFunc(time.Millisecond*time.Duration(delayMs), func() {
		ctx.self.OnMsg(ctx, msg)
	})
}

func (ctx *DefaultRuleContext) TellNextOrElse(msg types.RuleMsg, defaultRelationType string, relationTypes ...string) {
	ctx.tellOrElse(msg, nil, defaultRelationType, relationTypes...)
}

func (ctx *DefaultRuleContext) TellCollect(msg types.RuleMsg, callback func(msgList []types.WrapperMsg)) bool {
	selfNodeId := ctx.GetSelfId()
	fromId := ""
	if ctx.from != nil {
		fromId = ctx.from.GetNodeId().Id
	}
	var errStr string
	if ctx.GetErr() != nil {
		errStr = ctx.GetErr().Error()
	}
	var lcaNodeId string
	var expectedFromIds map[string]struct{}
	var joinAncestors map[string][]string
	if ctx.ruleChainCtx != nil && ctx.self != nil {
		// 获取LCA节点
		if lcaNode, ok := ctx.ruleChainCtx.GetLCA(ctx.self.GetNodeId()); ok {
			lcaNodeId = lcaNode.Id
		}
		if parentIds, ok := ctx.ruleChainCtx.GetParentNodeIds(ctx.self.GetNodeId()); ok && len(parentIds) > 0 {
			expectedFromIds = make(map[string]struct{}, len(parentIds))
			for _, p := range parentIds {
				expectedFromIds[p.Id] = struct{}{}
			}
			joinAncestors = ctx.ruleChainCtx.JoinAncestors(selfNodeId, expectedFromIds)
		}
	}
	state := ctx.observer.addInMsg(selfNodeId, fromId, lcaNodeId, expectedFromIds, joinAncestors, msg, errStr, callback)
	if state == joinArrivalFirst {
		// 续流只由首条到达的上下文发出。须先于下面的到达结清：那是上游 join 续流的
		// 结清，后登记会让计数先减后加而瞬时归零
		ctx.beginJoinContinuation()
	}
	if state == joinArrivalDropped && ctx.config.Logger != nil {
		ctx.config.Logger.Warnf("join node %s already completed, message from %s dropped", selfNodeId, fromId)
	}
	//通知当前节点至共同祖先这分支链已经执行完。
	if ctx.parentRuleCtx != nil {
		ctx.parentRuleCtx.childDoneWithoutCallback()
		// 父边已结清，本子树（join 续流）完成后的向上传递改为通知，不再扣减
		atomic.StoreInt32(&ctx.joinArrivalSettled, 1)
	}
	// 注意：不调用 executedNode(fromId)
	// LCA节点应该通过 childDoneWithoutCallback 流程在 waitingCount 归零时被标记为完成
	// 而不是在这里立即标记。否则当 fork 节点直接连接到 join 节点时，
	// fork 会在所有子节点完成前就被标记为完成，导致 join 过早触发回调。
	return state == joinArrivalFirst
}

func (ctx *DefaultRuleContext) NewMsg(msgType string, metaData *types.Metadata, data string) types.RuleMsg {
	return types.NewMsg(0, msgType, types.JSON, metaData, data)
}

func (ctx *DefaultRuleContext) GetSelfId() string {
	if ctx.self == nil {
		return ""
	}
	return ctx.self.GetNodeId().Id
}

func (ctx *DefaultRuleContext) Self() types.NodeCtx {
	return ctx.self
}

func (ctx *DefaultRuleContext) From() types.NodeCtx {
	return ctx.from
}

func (ctx *DefaultRuleContext) RuleChain() types.NodeCtx {
	return ctx.ruleChainCtx
}

func (ctx *DefaultRuleContext) Config() types.Config {
	return ctx.config
}

func (ctx *DefaultRuleContext) SetEndFunc(onEndFunc types.OnEndFunc) types.RuleContext {
	ctx.onEnd = onEndFunc
	return ctx
}

func (ctx *DefaultRuleContext) GetEndFunc() types.OnEndFunc {
	return ctx.onEnd
}

func (ctx *DefaultRuleContext) SetContext(c context.Context) types.RuleContext {
	ctx.context = c
	return ctx
}

func (ctx *DefaultRuleContext) GetContext() context.Context {
	return ctx.context
}

func (ctx *DefaultRuleContext) SubmitTask(task func()) {
	if ctx.pool != nil {
		// 在提交任务前捕获需要的值，避免并发访问
		logger := ctx.config.Logger
		if err := ctx.pool.Submit(task); err != nil {
			logger.Warnf("SubmitTask error:%s, fallback to caller goroutine", err)
			// 池满时在调用方协程同步执行，不新增协程。等待型组件（while/join
			// 的 wg.Wait）的任务此刻已提交，同步执行当场满足等待条件，不会死锁。
			func() {
				defer func() {
					if e := recover(); e != nil {
						if logger != nil {
							logger.Errorf("SubmitTask panic:%v", e)
						}
					}
				}()
				task()
			}()
		}
	} else {
		go task()
	}
}

// TellFlow 执行子规则链，ruleChainId 规则链ID
// onEndFunc 子规则链链分支执行完的回调，并返回该链执行结果，如果同时触发多个分支链，则会调用多次
// onAllNodeCompleted 所以节点执行完触发，无结果返回
// 如果找不到规则链，并把消息通过`Failure`关系发送到下一个节点
func (ctx *DefaultRuleContext) TellFlow(ruleChainId string, msg types.RuleMsg, opts ...types.RuleContextOption) {
	if e, ok := ctx.GetRuleChainPool().Get(ruleChainId); ok {
		// 继承父链调试模式：父链调试时子链自动进入调试，使子链节点也产生调试日志
		if ctx.IsDebugMode() {
			opts = append([]types.RuleContextOption{types.WithDebugMode(true)}, opts...)
		}
		e.OnMsg(ctx.withCrossChainSource(msg), opts...)
	} else {
		ctx.TellFailure(msg, fmt.Errorf("ruleChain id=%s not found: %w", ruleChainId, types.ErrRuleChainNotFound))
	}
}

// withCrossChainSource 跨链前在消息副本的 metadata 记录调用方链 ID 与节点 ID。
// 单子节点路径传递的是同一消息实例，必须拷贝后再写键，否则会写穿调用方在途消息。
func (ctx *DefaultRuleContext) withCrossChainSource(msg types.RuleMsg) types.RuleMsg {
	msg = msg.Copy()
	if ctx.ruleChainCtx != nil {
		msg.Metadata.PutValue(types.KeyFromChainId, ctx.ruleChainCtx.Id.Id)
	}
	if nodeId := ctx.GetSelfId(); nodeId != "" {
		msg.Metadata.PutValue(types.KeyFromNodeId, nodeId)
	}
	return msg
}

// TellNode 从指定节点开始执行，如果 skipTellNext=true 则只执行当前节点，不通知下一个节点。
// onEnd 查看获得最终执行结果
// onAllNodeCompleted 所以节点执行完触发，无结果返回
func (ctx *DefaultRuleContext) TellNode(chanCtx context.Context, nodeId string, msg types.RuleMsg, skipTellNext bool, onEnd types.OnEndFunc, onAllNodeCompleted func()) {
	ctx.tellNode(chanCtx, nodeId, msg, skipTellNext, onEnd, onAllNodeCompleted, ctx.IsDebugMode())
}

// tellNode TellNode 的实现。debugMode 由调用方判定后传入：跨链执行时目标链
// 上下文不携带发起链的 debugModeOverride，须显式带过去，否则目标链节点不产生调试日志
func (ctx *DefaultRuleContext) tellNode(chanCtx context.Context, nodeId string, msg types.RuleMsg, skipTellNext bool, onEnd types.OnEndFunc, onAllNodeCompleted func(), debugMode bool) {
	startId := types.RuleNodeId{Id: nodeId}
	if nodeCtx, ok := ctx.ruleChainCtx.GetNodeById(startId); ok {
		rootCtxCopy := NewRuleContext(chanCtx, ctx.config, ctx.ruleChainCtx, nil, nodeCtx, ctx.pool, onEnd, ctx.ruleChainPool)
		rootCtxCopy.onAllNodeCompleted = onAllNodeCompleted
		if debugMode {
			rootCtxCopy.SetDebugMode(true)
		}
		//Whether to only execute the current node
		rootCtxCopy.skipTellNext = skipTellNext
		if skipTellNext {
			//如果只执行一个节点，则肯定没有结束节点（它本身就是结束节点）
			rootCtxCopy.hasEndNode = false
		} else if ctx.ruleChainCtx != nil {
			rootCtxCopy.hasEndNode = ctx.ruleChainCtx.HasEndDescendant(startId)
		}

		if ctx.GetNodeOutputCache() != nil {
			rootCtxCopy.nodeOutputCache = ctx.GetNodeOutputCache()
		}

		rootCtxCopy.tell(msg, nil, "")
	} else {
		if onEnd != nil {
			onEnd(ctx, msg, fmt.Errorf("node id=%s not found: %w", nodeId, types.ErrNodeNotFound), types.Failure)
		}
		if onAllNodeCompleted != nil {
			onAllNodeCompleted()
		}
	}
}

func (ctx *DefaultRuleContext) TellChainNode(chanCtx context.Context, ruleChainId, nodeId string, msg types.RuleMsg, skipTellNext bool, onEnd types.OnEndFunc, onAllNodeCompleted func()) {
	// Tell current chain node
	if ruleChainId == "" || (ctx.ruleChainCtx != nil && ctx.ruleChainCtx.Id.Id == ruleChainId) {
		ctx.TellNode(chanCtx, nodeId, msg, skipTellNext, onEnd, onAllNodeCompleted)
	} else {
		// Tell other chain node
		ctx.tellOtherChainNode(chanCtx, ruleChainId, nodeId, msg, skipTellNext, onEnd, onAllNodeCompleted)
	}
}

func (ctx *DefaultRuleContext) tellOtherChainNode(chanCtx context.Context, ruleChainId, nodeId string, msg types.RuleMsg, skipTellNext bool, onEnd types.OnEndFunc, onAllNodeCompleted func()) {
	if e, ok := ctx.GetRuleChainPool().Get(ruleChainId); ok {
		rootCtx := e.RootRuleContext()
		if rootCtx == nil {
			if onEnd != nil {
				onEnd(ctx, msg, fmt.Errorf("ruleChain id=%s root rule context is nil", ruleChainId), types.Failure)
			}
			if onAllNodeCompleted != nil {
				onAllNodeCompleted()
			}
			return
		}
		if target, ok := rootCtx.(*DefaultRuleContext); ok {
			target.tellNode(chanCtx, nodeId, ctx.withCrossChainSource(msg), skipTellNext, onEnd, onAllNodeCompleted, ctx.IsDebugMode())
			return
		}
		rootCtx.TellNode(chanCtx, nodeId, ctx.withCrossChainSource(msg), skipTellNext, onEnd, onAllNodeCompleted)
	} else {
		if onEnd != nil {
			onEnd(ctx, msg, fmt.Errorf("ruleChain id=%s not found: %w", ruleChainId, types.ErrRuleChainNotFound), types.Failure)
		}
		if onAllNodeCompleted != nil {
			onAllNodeCompleted()
		}
	}
}

// SetRuleChainPool 设置子规则链池
func (ctx *DefaultRuleContext) SetRuleChainPool(ruleChainPool types.RuleEnginePool) {
	ctx.ruleChainPool = ruleChainPool
}

// GetRuleChainPool 获取子规则链池
func (ctx *DefaultRuleContext) GetRuleChainPool() types.RuleEnginePool {
	if ctx.ruleChainPool == nil {
		return DefaultPool
	} else {
		return ctx.ruleChainPool
	}
}

// SetOnAllNodeCompleted 设置所有节点执行完回调
func (ctx *DefaultRuleContext) SetOnAllNodeCompleted(onAllNodeCompleted func()) {
	ctx.onAllNodeCompleted = onAllNodeCompleted
}

func (ctx *DefaultRuleContext) HasEndNode() bool {
	return ctx.hasEndNode
}

// wrapEndErr 给分支终止错误补充链与节点定位，跨链调用层层汇集后形成完整执行路径。
// 只包装结束回调收到的错误，不写回当前链的 metadata.errorMsg 与 ctx.err，链内取值语义不变；
// 跨链边界（flow/ref/DynamicNode 的 OnEnd 转发）会把包装后的错误带入父链，属预期行为
func (ctx *DefaultRuleContext) wrapEndErr(err error) error {
	if err == nil {
		return nil
	}
	chainId := ""
	if ctx.ruleChainCtx != nil {
		chainId = ctx.ruleChainCtx.Id.Id
	}
	return fmt.Errorf("chain=%s node=%s: %w", chainId, ctx.GetSelfId(), err)
}

// DoOnEnd  结束规则链分支执行，触发 OnEnd 回调函数
func (ctx *DefaultRuleContext) DoOnEnd(msg types.RuleMsg, err error, relationType string) {
	configOnEnd := ctx.config.OnEnd
	contextOnEnd := ctx.onEnd

	needsCopy := configOnEnd != nil || contextOnEnd != nil

	var msgToUse types.RuleMsg
	if needsCopy {
		// 拷贝msg
		msgToUse = msg.Copy()
		// 确保Metadata不为nil，避免空指针异常
		if msgToUse.Metadata == nil {
			msgToUse.SetMetadata(types.NewMetadata())
		}
	} else {
		msgToUse = msg
	}

	// 如果配置了结束节点，只有结束节点才能触发回调；如果没有配置结束节点，所有节点都可以触发
	isEndNode := ctx.self != nil && ctx.self.Type() == types.NodeTypeEnd
	if configOnEnd != nil || contextOnEnd != nil {
		if relationType == types.Stream {
			// 是否触发回调
			shouldTrigger := ctx.ruleChainCtx == nil || !ctx.HasEndNode() || isEndNode || (ctx.config.OnEndWithFailure && relationType == types.Failure)
			//全局回调
			//通过`Config.OnEnd`设置
			if configOnEnd != nil && shouldTrigger {
				configOnEnd(ctx, msgToUse, err, relationType)
			}
			// types.withOnEnd 设置的回调
			if contextOnEnd != nil && shouldTrigger {
				contextOnEnd(ctx, msgToUse, err, relationType)
			}
			if msg.GetMetadata().Has(types.KeyStreamStart) {
				ctx.childDone()
			}
		} else {
			ctx.SubmitTask(func() {
				// 是否触发回调
				shouldTrigger := ctx.ruleChainCtx == nil || !ctx.HasEndNode() || isEndNode || (ctx.config.OnEndWithFailure && relationType == types.Failure)
				//全局回调
				//通过`Config.OnEnd`设置
				if configOnEnd != nil && shouldTrigger {
					configOnEnd(ctx, msgToUse, err, relationType)
				}
				// types.withOnEnd 设置的回调
				if contextOnEnd != nil && shouldTrigger {
					contextOnEnd(ctx, msgToUse, err, relationType)
				}
				ctx.childDone()
			})
		}

	} else {
		ctx.childDone()
	}
	if isEndNode {
		// 执行AfterAop
		msg = ctx.executeAfterAop(msg, err, relationType)
	}
}

func (ctx *DefaultRuleContext) SetCallbackFunc(functionName string, f interface{}) {
	if ctx.runSnapshot != nil {
		switch functionName {
		case types.CallbackFuncOnRuleChainCompleted:
			if targetFunc, ok := f.(func(ctx types.RuleContext, snapshot types.RuleChainRunSnapshot)); ok {
				ctx.runSnapshot.onRuleChainCompletedFunc = targetFunc
			}
		case types.CallbackFuncOnNodeCompleted:
			if targetFunc, ok := f.(func(ctx types.RuleContext, nodeRunLog types.RuleNodeRunLog)); ok {
				ctx.runSnapshot.onNodeCompletedFunc = targetFunc
			}
		case types.CallbackFuncDebug:
			if targetFunc, ok := f.(func(ruleChainId string, flowType string, nodeId string, msg types.RuleMsg, relationType string, err error)); ok {
				ctx.runSnapshot.onDebugCustomFunc = targetFunc
			}
		}
	}
}

func (ctx *DefaultRuleContext) GetCallbackFunc(functionName string) interface{} {
	if ctx.runSnapshot != nil {
		switch functionName {
		case types.CallbackFuncOnRuleChainCompleted:
			return ctx.runSnapshot.onRuleChainCompletedFunc
		case types.CallbackFuncOnNodeCompleted:
			return ctx.runSnapshot.onNodeCompletedFunc
		case types.CallbackFuncDebug:
			return ctx.runSnapshot.onDebugCustomFunc
		default:
			return nil
		}
	}
	return nil
}

func (ctx *DefaultRuleContext) OnDebug(ruleChainId string, flowType string, nodeId string, msg types.RuleMsg, relationType string, err error) {
	// 在方法开始时就缓存runSnapshot引用，避免并发竞态条件
	runSnapshot := ctx.runSnapshot

	// Log 类事件来自组件显式输出（log/exec 节点），不受 debugMode 门控，
	// 否则生产环境未开调试时这些输出无处可去
	bypassDebugMode := flowType == types.Log
	// 智能拷贝优化：只有在真正需要时才拷贝消息
	needsAsyncDebug := (bypassDebugMode || ctx.IsDebugMode()) && ctx.config.OnDebug != nil
	needsSnapshotDebug := (bypassDebugMode || ctx.IsDebugMode()) && runSnapshot != nil && runSnapshot.onDebugCustomFunc != nil
	needsSnapshot := runSnapshot != nil && runSnapshot.needCollectRunSnapshot()

	// 只有在真正需要拷贝时才创建副本
	var msgCopy types.RuleMsg
	if needsAsyncDebug || needsSnapshotDebug || needsSnapshot {
		msgCopy = msg.Copy()
	}

	// 在提交异步任务前捕获需要的值，避免并发访问
	onDebugFunc := ctx.config.OnDebug

	//异步记录日志
	if needsAsyncDebug || needsSnapshotDebug {
		ctx.SubmitTask(func() {
			if onDebugFunc != nil {
				onDebugFunc(ruleChainId, flowType, nodeId, msgCopy, relationType, err)
			}
			if runSnapshot != nil {
				runSnapshot.onDebugCustom(ruleChainId, flowType, nodeId, msgCopy, relationType, err)
			}
		})
	}
	if runSnapshot != nil {
		//记录快照
		runSnapshot.collectRunSnapshot(ctx, flowType, nodeId, msgCopy, relationType, err)
	}

}

// SetExecuteNodes 设置执行节点
// 可以设置单个或多个节点，用于恢复执行或指定起始节点
func (ctx *DefaultRuleContext) SetExecuteNodes(nodes ...types.NodeRequest) {
	if len(nodes) == 1 {
		// 检查是否是搜索模式或者包含关系类型
		// 如果 RelationTypes 不为 nil，则视为查找子节点模式
		// If RelationTypes is not nil, it is considered as finding child nodes mode.
		if nodes[0].RelationTypes == nil {
			nodeId := nodes[0].NodeId
			// 执行当前节点模式
			ctx.isFirst = true
			ctx.relationTypes = nil
			if node, ok := ctx.ruleChainCtx.GetNodeById(types.RuleNodeId{Id: nodeId}); ok {
				ctx.self = node
			} else {
				ctx.err = fmt.Errorf("SetExecuteNodes node id=%s not found: %w", nodeId, types.ErrNodeNotFound)
			}
			// 清空 restoreNodeInfo，确保使用 TellNext 路径
			ctx.restoreNodeInfo = nil
			return
		}
	}

	ctx.restoreNodeInfo = &RestoreNodeInfo{
		NodeRequests: nodes,
	}
}

// GetRelationTypes 获取当前输入节点执行关系
func (ctx *DefaultRuleContext) GetRelationTypes() []string {
	return ctx.relationTypes
}

func (ctx *DefaultRuleContext) GetOut() types.RuleMsg {
	return ctx.out
}

func (ctx *DefaultRuleContext) GetErr() error {
	return ctx.err
}

// IsDebugMode 检查是否调试模式。debugModeOverride: 1=开启, -1=关闭, 0=使用节点默认值
func (ctx *DefaultRuleContext) IsDebugMode() bool {
	v := atomic.LoadInt32(&ctx.debugModeOverride)
	if v == 1 {
		return true
	}
	if v == -1 {
		return false
	}
	return ctx.Self() != nil && ctx.Self().IsDebugMode()
}

// SetDebugMode 设置 per-message 的调试模式覆盖
func (ctx *DefaultRuleContext) SetDebugMode(debugMode bool) {
	if debugMode {
		atomic.StoreInt32(&ctx.debugModeOverride, 1)
	} else {
		atomic.StoreInt32(&ctx.debugModeOverride, -1)
	}
}

// SetSkipTellNext sets whether to skip propagating to successor nodes.
func (ctx *DefaultRuleContext) SetSkipTellNext(skip bool) {
	ctx.skipTellNext = skip
	if skip {
		ctx.hasEndNode = false
	}
}

// 增加一个待执行子节点
func (ctx *DefaultRuleContext) childReady(msg types.RuleMsg, relationType string) {
	if relationType != types.Stream || (relationType == types.Stream && msg.GetMetadata().Has(types.KeyStreamStart)) {
		atomic.AddInt32(&ctx.waitingCount, 1)
	}
}

// 减少一个待执行子节点
// 如果返回数量0，表示该分支链条已经都执行完成，递归父节点，直到所有节点都处理完，则触发onAllNodeCompleted事件。
func (ctx *DefaultRuleContext) childDone() {
	if atomic.AddInt32(&ctx.waitingCount, -1) <= 0 {
		if atomic.CompareAndSwapInt32(&ctx.onAllNodeCompletedDone, 0, 1) {
			ctx.onSubtreeCompleted(true)
		}
		ctx.settleJoinContinuation()
	}
}

// beginJoinContinuation 登记本上下文发出的 join 续流，子计数归零时结清
func (ctx *DefaultRuleContext) beginJoinContinuation() {
	atomic.StoreInt32(&ctx.joinContinuation, 1)
	ctx.observer.continuationStarted()
}

// settleJoinContinuation join 续流结清。排在完成块之后：续流沿途的完成标记先落定，
// 暂扣的完成回调再触发
func (ctx *DefaultRuleContext) settleJoinContinuation() {
	if atomic.CompareAndSwapInt32(&ctx.joinContinuation, 1, 2) {
		ctx.observer.continuationSettled()
	}
}

// onSubtreeCompleted 子树完成块：记录节点完成、向上传递并触发完成回调。
// propagate=false 时由已结清祖先通知链调用，向上传递由调用链自行推进。
func (ctx *DefaultRuleContext) onSubtreeCompleted(propagate bool) {
	// 在进行任何异步操作前捕获需要的值，避免并发问题
	parentRuleCtx := ctx.parentRuleCtx
	selfId := ctx.GetSelfId()
	var parentSelfId string
	if parentRuleCtx != nil {
		parentSelfId = parentRuleCtx.GetSelfId()
	}
	observer := ctx.observer
	onAllNodeCompleted := ctx.onAllNodeCompleted

	//该节点已经执行完成，通知父节点
	if propagate && parentRuleCtx != nil {
		if atomic.LoadInt32(&ctx.joinArrivalSettled) == 1 {
			parentRuleCtx.notifySettledAncestors()
		} else {
			parentRuleCtx.childDone()
		}
	}

	// 只有在observer存在时才记录节点执行完成（通常是join节点场景）
	if observer != nil && (parentRuleCtx == nil || selfId != parentSelfId) {
		//记录当前节点执行完成
		observer.executedNode(selfId)
	}
	//完成回调：join 续流未结清时暂扣，见 holdCompletion
	if onAllNodeCompleted != nil {
		if observer == nil || !observer.holdCompletion(ctx) {
			onAllNodeCompleted()
		}
	}
}

// notifySettledAncestors 本子树的完成来自 join 续流排空：其到父节点的边在消息
// 到达 join 时已提前结清，向上不得再扣减计数。同一条边被结清两次会让祖先计数
// 提前归零，LCA 节点被过早标记完成，下游 join 的排空兜底将带不完整集合提前放行。
// 沿途只对计数已归零（全部边已结清）的祖先补触发完成块，遇到计数>0 的祖先即止。
// 停下时置位该祖先的 settlePending 并复查计数：若随后到达分支的结清恰好归零，
// 由结清路径补触发（见 childDoneWithoutCallback），否则完成回调不会被任何路径触发
func (ctx *DefaultRuleContext) notifySettledAncestors() {
	for p := ctx; p != nil; p = p.parentRuleCtx {
		if atomic.LoadInt32(&p.waitingCount) > 0 {
			atomic.StoreInt32(&p.settlePending, 1)
			if atomic.LoadInt32(&p.waitingCount) > 0 {
				return
			}
		}
		if atomic.CompareAndSwapInt32(&p.onAllNodeCompletedDone, 0, 1) {
			p.onSubtreeCompleted(false)
		}
	}
}

// childDoneWithoutCallback 通知父节点有一个子节点执行完成，但不触发 onAllNodeCompleted 回调事件
//
// 与 childDone() 方法的区别：
// 1. childDone(): 子节点执行完成时会触发 onAllNodeCompleted 回调，适用于正常节点执行完成场景
// 2. childDoneWithoutCallback(): 子节点执行完成时不触发回调，专用于聚合多条分支链数据场景
//
// 使用场景：
// - 配合 TellCollect 方法使用，查询该节点的父节点共同祖先是否所有分支到当前聚合节点都已经执行完成
// - 用于多分支汇聚场景的状态跟踪，避免过早触发完成事件
func (ctx *DefaultRuleContext) childDoneWithoutCallback() {
	if atomic.AddInt32(&ctx.waitingCount, -1) <= 0 {
		//if atomic.CompareAndSwapInt32(&ctx.onAllNodeCompletedDone, 0, 1) {

		// 在进行任何异步操作前捕获需要的值，避免并发问题
		parentRuleCtx := ctx.parentRuleCtx
		selfId := ctx.GetSelfId()
		var parentSelfId string
		if parentRuleCtx != nil {
			parentSelfId = parentRuleCtx.GetSelfId()
		}
		observer := ctx.observer

		//有子节点执行完成，通知父节点
		if parentRuleCtx != nil {
			if atomic.LoadInt32(&ctx.joinArrivalSettled) == 1 {
				// 父边已在到达时结清：只补 executedNode（LCA 排空信号），不扣减
				parentRuleCtx.replaySettledAncestors()
			} else {
				parentRuleCtx.childDoneWithoutCallback()
			}
		}

		// 只有在observer存在时才记录节点执行完成（通常是join节点场景）
		if observer != nil && (parentRuleCtx == nil || selfId != parentSelfId) {
			//记录当前节点执行完成
			observer.executedNode(selfId)
		}

		// join 续流的传播曾在本节点因计数>0 停下并置位 settlePending：此刻
		// 本分支边结清归零，补触发完成块并继续向上。续流此时未必跑完，
		// 完成回调由 activeJoins 把关
		if atomic.LoadInt32(&ctx.settlePending) == 1 {
			ctx.notifySettledAncestors()
		}
		ctx.settleJoinContinuation()
	}
}

// replaySettledAncestors join 续流的到达结清重放：只对计数已归零的祖先补
// executedNode，不扣减计数、不触发 onAllNodeCompleted，遇到计数>0 的祖先即止。
// 停下时的置位与复查同 notifySettledAncestors
func (ctx *DefaultRuleContext) replaySettledAncestors() {
	for p := ctx; p != nil; p = p.parentRuleCtx {
		if atomic.LoadInt32(&p.waitingCount) > 0 {
			atomic.StoreInt32(&p.settlePending, 1)
			if atomic.LoadInt32(&p.waitingCount) > 0 {
				return
			}
		}
		parentRuleCtx := p.parentRuleCtx
		selfId := p.GetSelfId()
		var parentSelfId string
		if parentRuleCtx != nil {
			parentSelfId = parentRuleCtx.GetSelfId()
		}
		if p.observer != nil && (parentRuleCtx == nil || selfId != parentSelfId) {
			p.observer.executedNode(selfId)
		}
	}
}

// getNextNodes 获取当前节点指定关系的子节点
func (ctx *DefaultRuleContext) getNextNodes(relationType string) ([]types.NodeCtx, bool) {
	if ctx.ruleChainCtx == nil || ctx.self == nil {
		return nil, false
	}
	return ctx.ruleChainCtx.GetNextNodes(ctx.self.GetNodeId(), relationType)
}

// tellSelf 执行自身节点
func (ctx *DefaultRuleContext) tellSelf(msg types.RuleMsg, err error, relationTypes ...string) {
	var relationType string
	if len(relationTypes) > 0 {
		relationType = relationTypes[0]
	}
	if ctx.self != nil {
		// 异步执行需要拷贝确保线程安全
		// 注意：不能简单根据节点类型优化，因为其他并发分支可能修改消息
		msgCopy := msg.Copy()
		if relationType == types.Stream || ctx.syncWait {
			// stream 直连保证流块顺序；wait 模式内联首跳，调用方 goroutine 本就
			// 在等待结果，免去一次协程池穿越。异步模式首跳仍交池，生产者立即返回
			ctx.tellNext(msgCopy, ctx.self, relationType)
		} else {
			ctx.SubmitTask(func() {
				ctx.tellNext(msgCopy, ctx.self, relationType)
			})
		}
	} else {
		//WithStartNode 指定的起点不存在时 self 为空、错误留在 ctx.err，公开 TellNext 不传 err，这里补上并按 Failure 结束
		if err == nil {
			err = ctx.err
		}
		if err != nil && relationType == "" {
			relationType = types.Failure
		}
		ctx.DoOnEnd(msg, err, relationType)
	}
}

// tellNext 通知执行子节点，如果是当前第一个节点则执行当前节点
func (ctx *DefaultRuleContext) tell(msg types.RuleMsg, err error, relationTypes ...string) {
	ctx.tellOrElse(msg, err, "", relationTypes...)
}

// tellNext 通知执行子节点，如果是当前第一个节点则执行当前节点
// 如果找不到relationTypes对应的节点，而且defaultRelationType非默认值，则通过defaultRelationType查找节点
func (ctx *DefaultRuleContext) tellOrElse(msg types.RuleMsg, err error, defaultRelationType string, relationTypes ...string) {
	// err != nil（即 TellFailure）时把错误写入 metadata，供 Failure 分支下游组件通过 ${metadata.errorMsg} 消费
	if err != nil {
		if msg.Metadata == nil {
			msg.Metadata = types.NewMetadata()
		}
		msg.Metadata.PutValue(types.KeyErrorMsg, err.Error())
	}
	ctx.out = msg
	ctx.err = err
	if ctx.isFirst {
		ctx.tellSelf(msg, err, relationTypes...)
	} else {
		if relationTypes == nil {
			//找不到子节点，则执行结束回调
			ctx.DoOnEnd(msg, ctx.wrapEndErr(err), "")
		} else {

			relationTypeLen := len(relationTypes)

			// 子节点计数必须在派发任何任务前、对本次调用的全部关系一次性结清：
			// 已派发的分支会与计数逻辑并发执行，回卷扣减若插在两次自增之间，计数
			// 会瞬时为 0 并误触发完成回调；按关系逐段结清挡不住多关系 TellNext
			// （如 inclusive 多 case 命中）里先派发分支同步回卷命中的同一窗口
			type relationDispatch struct {
				rt    string
				nodes []types.NodeCtx
				ok    bool
				msg   types.RuleMsg
			}
			items := make([]relationDispatch, 0, relationTypeLen)
			m := msg
			for _, relationType := range relationTypes {
				//执行After aop，各关系的变换沿上一关系的结果链式进行
				m = ctx.executeAfterAop(m, err, relationType)
				nodes, ok := ctx.getNextNodes(relationType)
				//根据默认关系查找节点
				if defaultRelationType != "" && (!ok || len(nodes) == 0) && !ctx.skipTellNext {
					nodes, ok = ctx.getNextNodes(defaultRelationType)
				}
				items = append(items, relationDispatch{rt: relationType, nodes: nodes, ok: ok && !ctx.skipTellNext, msg: m})
			}
			for _, it := range items {
				if it.ok {
					for range it.nodes {
						//增加一个待执行的子节点
						ctx.childReady(it.msg, it.rt)
					}
				} else {
					//调用DoOnEnd 会调用 childDone()对waitingCount会减1，所以childReady和childDone成对出现
					ctx.childReady(it.msg, it.rt)
				}
			}
			for _, it := range items {
				if !it.ok {
					//找不到子节点，则执行结束回调
					ctx.DoOnEnd(it.msg, ctx.wrapEndErr(err), it.rt)
					continue
				}
				//创建局部副本，避免闭包捕获循环变量导致数据竞争
				rt := it.rt
				for _, item := range it.nodes {
					tmp := item

					// 子节点一律拿拷贝：父级 ctx.out 仍持有原消息，避免子节点原地改写污染父节点输出
					msgToPass := it.msg.Copy()

					//通知执行子节点
					// stream 为保证流块顺序；syncWait 下严格线性段（单关系单子节点）
					// 内联执行，省掉每跳一次协程池穿越。扇出或多关系仍交池保持并行。
					inline := rt == types.Stream ||
						(ctx.syncWait && len(it.nodes) == 1 && relationTypeLen == 1)
					if inline {
						ctx.tellNext(msgToPass, tmp, rt)
					} else {
						ctx.SubmitTask(func() {
							ctx.tellNext(msgToPass, tmp, rt)
						})
					}
				}
			}
		}
	}
}

// 执行环绕aop
// 返回值true: 继续执行下一个节点，否则不执行
func (ctx *DefaultRuleContext) executeAroundAop(msg types.RuleMsg, relationType string) bool {
	// before aop
	for _, aop := range ctx.beforeAspects {
		if aop.PointCut(ctx, msg, relationType) {
			msg = aop.Before(ctx, msg, relationType)
		}
	}

	tellNext := true
	//是否已经执行了tellNext逻辑
	//如果 AroundAspect 已经执行了tellNext逻辑，则引擎不再执行tellNext逻辑
	showTellNext := false
	for _, aop := range ctx.aroundAspects {
		if aop.PointCut(ctx, msg, relationType) {
			msg, showTellNext = aop.Around(ctx, msg, relationType)
			if !showTellNext {
				tellNext = false
			}
		}
	}
	return tellNext
}

// 执行After aop
func (ctx *DefaultRuleContext) executeAfterAop(msg types.RuleMsg, err error, relationType string) types.RuleMsg {
	// after aop
	for _, aop := range ctx.afterAspects {
		if aop.PointCut(ctx, msg, relationType) {
			msg = aop.After(ctx, msg, err, relationType)
		}
	}
	return msg
}

// 执行下一个节点
func (ctx *DefaultRuleContext) tellNext(msg types.RuleMsg, nextNode types.NodeCtx, relationType string) {

	defer func() {
		//捕捉异常
		if e := recover(); e != nil {
			err := fmt.Errorf("node %s panic: %v", nextNode.GetNodeId().Id, e)
			if ctx.config.Logger != nil {
				ctx.config.Logger.Errorf("%s", err.Error())
			}
			//执行After aop
			msg = ctx.executeAfterAop(msg, err, relationType)
			// 以 Failure 结束分支并触发结束回调；DoOnEnd 内部会 childDone 结清计数
			ctx.DoOnEnd(msg, err, types.Failure)
		}
	}()

	// 统一检查上下文是否已取消（优雅停机）
	// Unified check for context cancellation (graceful shutdown)
	if ctx.GetContext() != nil {
		select {
		case <-ctx.GetContext().Done():
			// 上下文已取消，停止处理并通知失败
			// Context cancelled, stop processing and notify failure
			// 使用DoOnEnd确保正确触发结束回调和活跃消息计数减少
			// DoOnEnd内部会调用childDone()，所以这里不需要再次调用
			ctx.DoOnEnd(msg, fmt.Errorf("processing cancelled: %w", ctx.GetContext().Err()), types.Failure)
			return
		default:
			// 上下文正常，继续处理
			// Context is normal, continue processing
		}
	}

	// 消息级跳数预算：超限视为消息不终止（while 条件恒真、链成环、子链递归），
	// 与上下文取消同样终止该分支。日志只在首次越界打一条。
	if limit := ctx.config.MsgMaxHops; limit > 0 {
		if exceeded, first := msg.BumpHops(limit); exceeded {
			chainId := ""
			if ctx.ruleChainCtx != nil {
				chainId = ctx.ruleChainCtx.Id.Id
			}
			err := fmt.Errorf("%w: message %s exceeded max hops %d (chain=%s, node=%s)",
				types.ErrMsgHopBudgetExceeded, msg.Id, limit, chainId, nextNode.GetNodeId().Id)
			if first && ctx.config.Logger != nil {
				ctx.config.Logger.Errorf("%s, terminate it to prevent infinite loop", err)
			}
			ctx.DoOnEnd(msg, err, types.Failure)
			return
		}
	}

	// 在执行下一个节点之前，存储当前节点的输出到缓存
	// Store current node output to cache before executing next node
	ctx.StoreNodeOutput(ctx.GetSelfId(), msg)

	nextCtx := ctx.NewNextNodeRuleContext(nextNode)

	//环绕aop
	if !nextCtx.executeAroundAop(msg, relationType) {
		// 如果AroundAspect阻止了执行，需要调用childDone来平衡之前的childReady
		ctx.childDone()
		return
	}
	// AroundAop 已经执行节点OnMsg逻辑，不在执行下面的逻辑
	ctx.setRelationType(nextCtx, relationType)
	nextNode.OnMsg(nextCtx, msg)
}

// setRelationType 优化关系类型的赋值，使用预定义的单例或复用已分配的 slice
// setRelationType optimizes relation type assignment using predefined singletons or reusing allocated slices
func (ctx *DefaultRuleContext) setRelationType(nextCtx *DefaultRuleContext, relationType string) {
	// 对于常用的关系类型，使用预定义的单例 slice 以避免内存分配
	// For common relation types, use predefined singleton slices to avoid memory allocation
	switch relationType {
	case types.Success:
		nextCtx.relationTypes = successRelationTypes
	case types.Failure:
		nextCtx.relationTypes = failureRelationTypes
	case types.True:
		nextCtx.relationTypes = trueRelationTypes
	case types.False:
		nextCtx.relationTypes = falseRelationTypes
	default:
		// 对于自定义关系类型，复用已分配的 slice，否则按需分配
		// For custom relation types, reuse the pre-allocated slice or allocate lazily
		if cap(nextCtx.relationTypes) > 0 {
			nextCtx.relationTypes = nextCtx.relationTypes[:1]
		} else {
			nextCtx.relationTypes = make([]string, 1)
		}
		nextCtx.relationTypes[0] = relationType
	}
}

// GetNodeRuleMsg retrieves the complete RuleMsg of a specific executed node by nodeId
// IMPORTANT: Node dependency must be established beforehand to successfully retrieve data
//
// Dependency establishment methods:
// 1. Using FetchNodeOutputNode component (automatic)
// 2. Manually calling chainCtx.AddNodeDependency(currentNodeId, targetNodeId)
// 3. Node configuration contains references to other nodes. e.g. ${nodeId.msg.xx} (auto-detected)
func (ctx *DefaultRuleContext) GetNodeRuleMsg(nodeId string) (types.RuleMsg, bool) {
	// 从节点输出缓存中获取目标节点的RuleMsg
	// 只有建立了依赖关系的节点输出才会被缓存
	// Retrieve target node's RuleMsg from node output cache
	// Only outputs from nodes with established dependencies are cached
	if ruleMsg, ok := ctx.nodeOutputCache.GetNodeRuleMsg(nodeId); ok {
		return ruleMsg, true
	}
	// Target node output not found, possible reasons:
	// 1. Node not yet executed
	// 2. Dependency not established
	// 3. Node execution failed
	return types.RuleMsg{}, false
}

// StoreNodeOutput 存储节点输出到缓存中，用于跨节点取值
// 只有在以下情况下才会进行缓存：
// 1. 配置中启用了节点输出缓存 (EnableNodeOutputCache = true)
// 2. 或者已检测到跨节点取值用法 (通过EnableCrossNodeAccess()启用)
// 参数:
//   - nodeId: 节点ID
//   - msg: 规则消息
func (ctx *DefaultRuleContext) StoreNodeOutput(nodeId string, msg types.RuleMsg) {
	ctx.nodeOutputCache.StoreNodeOutput(nodeId, msg)
}
