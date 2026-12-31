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

// Ensuring DefaultRuleContext implements types.StateScopeSource interface.
var _ types.StateScopeSource = (*DefaultRuleContext)(nil)

// GetEnv 获取环境变量和元数据
func (ctx *DefaultRuleContext) getEnv(msg types.RuleMsg, useMetadata bool, nodeIds ...string) map[string]interface{} {
	// 预分配合适大小的map，减少扩容开销
	capacity := 9 // 基础字段数量：id, ts, data, msgType, dataType, msg, metadata
	if msg.Metadata != nil && useMetadata {
		// 估算metadata的键值对数量
		capacity += 8 // 常见metadata数量的估计值
	}

	evn := make(map[string]interface{}, capacity)

	if ctx.config.Properties != nil {
		evn[types.Global] = ctx.config.Properties.Values()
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
	var metadata map[string]string
	if msg.Metadata != nil {
		if useMetadata {
			// 使用零拷贝ForEach将metadata键值对添加到环境变量中
			msg.Metadata.ForEach(func(k, v string) bool {
				evn[k] = v
				return true // continue iteration
			})
		}
		metadata = msg.Metadata.GetReadOnlyValues()
		evn[types.MetadataKey] = metadata
	}

	// 宿主状态作用域在 metadata 展开之后注入：与 metadata 键同名时以作用域为准
	if len(ctx.config.StateScopes) > 0 {
		for name, v := range ctx.resolveStateScopes(msg, ctx.chainVars()) {
			evn[name] = v
		}
	}

	return evn
}

// StateScopes 实现 types.StateScopeSource：当前节点正在处理的消息的宿主状态作用域值
func (ctx *DefaultRuleContext) StateScopes() map[string]interface{} {
	return ctx.resolveStateScopes(ctx.inMsg, ctx.chainVars())
}

func (ctx *DefaultRuleContext) chainVars() map[string]string {
	if ctx.ruleChainCtx == nil {
		return nil
	}
	return ctx.ruleChainCtx.vars
}

// resolveStateScopes 当前消息的宿主状态作用域值，表达式环境与脚本引擎共用这一处解析。
// provider 缺值按空作用域处理，表达式取其键得 null 而不报错
func (ctx *DefaultRuleContext) resolveStateScopes(msg types.RuleMsg, vars map[string]string) map[string]any {
	var metadata map[string]string
	if msg.Metadata != nil {
		metadata = msg.Metadata.GetReadOnlyValues()
	}
	evalCtx := ctx.context
	if evalCtx == nil {
		evalCtx = context.Background()
	}
	query := types.StateQuery{Vars: vars, Metadata: metadata}
	scopes := make(map[string]any, len(ctx.config.StateScopes))
	for name, p := range ctx.config.StateScopes {
		v := p.Get(evalCtx, query)
		if v == nil {
			v = map[string]any{}
		}
		scopes[name] = v
	}
	return scopes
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
	// 本次执行里停住未向下路由的节点：以 DoOnEnd(msg, nil, "") 或 types.Suspend 结束
	stoppedNodes sync.Map
	// Map of input messages for each node
	nodeInMsgList map[string][]types.WrapperMsg
	// Map of callbacks for node completion events
	nodeDoneEvent map[string]joinNodeCallback
	// Set of join nodes that have fired in this run
	firedJoins map[string]struct{}
	// 是否注册过 join 完成事件，未注册时 executedNode 跳过加锁检查
	hasJoinEvents int32
	// activeJoins 未结清的汇合数。汇合等待前驱期间所在分支已结清，祖先排空
	// 不代表完成，完成回调须等它归零
	activeJoins int32
	// pendingCompletions 因 activeJoins>0 暂扣的完成回调，归零时复查
	pendingCompletions map[*DefaultRuleContext]struct{}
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
// owner 是首条到达的上下文，续流由它发出。
func (c *ContextObserver) addInMsg(owner *DefaultRuleContext, joinNodeId, fromId, lcaNodeId string,
	expectedFromIds map[string]struct{}, ancestorChains map[string][]string, msg types.RuleMsg, errStr string,
	callback func([]types.WrapperMsg)) joinArrivalState {
	item, msgList, ready, state := c.collect(owner, joinNodeId, fromId, lcaNodeId, expectedFromIds, ancestorChains, msg, errStr, callback)
	if ready {
		c.fire(item, msgList)
	}
	return state
}

// collect addInMsg 的锁内部分，返回待触发的汇合（ready 为 true 时）。
// 注册必须在锁内完成：首条消息登记与注册之间若存在窗口，并发到达的第二条
// 消息会因查不到完成事件而误判为"已触发"被丢弃。
func (c *ContextObserver) collect(owner *DefaultRuleContext, joinNodeId, fromId, lcaNodeId string,
	expectedFromIds map[string]struct{}, ancestorChains map[string][]string, msg types.RuleMsg, errStr string,
	callback func([]types.WrapperMsg)) (item joinNodeCallback, msgList []types.WrapperMsg, ready bool, state joinArrivalState) {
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
			return item, nil, false, joinArrivalDropped
		}
	}
	c.nodeInMsgList[joinNodeId] = append(c.nodeInMsgList[joinNodeId], types.WrapperMsg{
		Msg:    msg,
		Err:    errStr,
		NodeId: fromId,
	})
	var registered bool
	item, registered = c.nodeDoneEvent[joinNodeId]
	if !registered {
		item = joinNodeCallback{
			lcaNodeId:       lcaNodeId,
			joinNodeId:      joinNodeId,
			expectedFromIds: expectedFromIds,
			ancestorChains:  ancestorChains,
			owner:           owner,
			callback:        callback,
		}
		c.nodeDoneEvent[joinNodeId] = item
		atomic.StoreInt32(&c.hasJoinEvents, 1)
		// 登记须在锁内、先于触发：回调里同步 tell 的续流可能在本次调用返回前就跑完
		atomic.StoreInt32(&owner.joinContinuation, 1)
		c.activeJoins++
		state = joinArrivalFirst
	} else {
		state = joinArrivalWaiting
	}
	if c.joinReady(joinNodeId, item) {
		return item, c.consumeLocked(joinNodeId), true, state
	}
	return item, nil, false, state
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
//  2. LCA 子树已排空，且未送达的前驱自身及其祖先链上都没有仍可能续流的汇合节点、
//     也没有停住未向下路由的节点——条件分支未执行的前驱靠这一条放行，不必等到超时。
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
		for _, node := range item.ancestorChains[id] {
			if c.joinLive(node) || c.joinStopped(node) {
				return false
			}
		}
	}
	return true
}

// joinStopped 节点是否停住未向下路由：本次执行以 DoOnEnd(msg, nil, "") 或
// DoOnEnd(msg, nil, types.Suspend) 结束。它的分支已排空但没有完成，未送达的前驱
// 自身或祖先链上是它时不能按"条件分支未执行"放行。标记只在本次执行内有效，登记后
// 不清除：同一轮里的续流不占祖先计数，清掉会让 join 在续流途中按排空兜底放行；
// 续流送达的节点按已送达处理，不受标记影响
func (c *ContextObserver) joinStopped(nodeId string) bool {
	_, ok := c.stoppedNodes.Load(nodeId)
	return ok
}

// markStopped 登记停住的节点
func (c *ContextObserver) markStopped(nodeId string) {
	if nodeId != "" {
		c.stoppedNodes.Store(nodeId, markTrue)
	}
}

// joinLive 节点是否仍可能产生汇合续流：本次执行里经 TellCollect 注册过完成事件
// （不限于 join 组件），且尚未排空——仍在等待触发，或已触发/已超时但续流（含
// 超时后的 Failure 续流）未跑完。未触发的汇合吞掉消息后不占祖先计数，它的续流
// 何时发出不受分支计数约束，executedNodes 即它的排空标记，排空前不能当作
// "所在分支未执行"。从未注册的节点不在汇合位置，不会再向下游投递，不阻塞
// LCA 排空兜底。
// 须持有写锁调用。
func (c *ContextObserver) joinLive(nodeId string) bool {
	_, fired := c.firedJoins[nodeId]
	_, pending := c.nodeDoneEvent[nodeId]
	if !fired && !pending {
		return false
	}
	_, drained := c.executedNodes.Load(nodeId)
	return !drained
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
	var ready []joinNodeCallback
	var msgLists [][]types.WrapperMsg
	c.Lock()
	for joinNodeId, item := range c.nodeDoneEvent {
		if c.joinReady(joinNodeId, item) {
			ready = append(ready, item)
			msgLists = append(msgLists, c.consumeLocked(joinNodeId))
		}
	}
	c.Unlock()
	for i, item := range ready {
		c.fire(item, msgLists[i])
	}
}

// consumeLocked 汇合触发：消费完成事件、标记已触发，返回收齐的消息。须持有写锁调用。
// 标记与 settleArrival 的关边判断同锁互斥：触发后 owner 的父边要么保持打开、
// 要么由 fire 重新打开，不会被到达结清关掉
func (c *ContextObserver) consumeLocked(joinNodeId string) []types.WrapperMsg {
	delete(c.nodeDoneEvent, joinNodeId)
	if c.firedJoins == nil {
		c.firedJoins = make(map[string]struct{})
	}
	c.firedJoins[joinNodeId] = struct{}{}
	msgList := c.nodeInMsgList[joinNodeId]
	if msgList == nil {
		msgList = []types.WrapperMsg{}
	}
	return msgList
}

// fire 汇合触发：打开 owner 到父节点的边（续流在途，祖先重新计入未完成），再执行
// 回调。回调在锁外执行：组件在回调里同步 tell 下游时，续流可能同步完成并回到
// 观察者触发其他汇合，锁内执行会重入死锁
func (c *ContextObserver) fire(item joinNodeCallback, msgList []types.WrapperMsg) {
	// 汇合已自行收尾（超时走 Failure）后前驱才到齐：没有等待方，也不再续流
	if item.owner.sealed() {
		return
	}
	// openEdge 打开成功时已向父节点登记在途
	item.owner.openEdge()
	defer func() {
		// 回调 panic 不能把刚打开的边留在无人收尾的状态（祖先计数永不归零），
		// 也不能破坏正在排空的其他分支：本汇合就此收尾
		if e := recover(); e != nil {
			item.owner.abandon()
			if logger := item.owner.config.Logger; logger != nil {
				logger.Errorf("node %s collect callback panic: %v", item.joinNodeId, e)
			}
		}
	}()
	item.callback(msgList)
}

// settleArrival 汇合到达：消息已被收下，本分支到此结束，关闭 ctx 到父节点的边。
// ctx 是已触发汇合的 owner 时边要保持打开：续流在途，祖先须继续计入未完成。
// 是否已触发与关边在同一把锁内判定，向上结清放在锁外，沿途会回到本观察者触发
// 其他汇合。
func (c *ContextObserver) settleArrival(ctx *DefaultRuleContext, joinNodeId string) {
	c.Lock()
	settled := true
	if atomic.LoadInt32(&ctx.joinContinuation) != 0 {
		_, fired := c.firedJoins[joinNodeId]
		settled = !fired
	}
	if settled {
		settled = ctx.closeEdge()
	}
	c.Unlock()
	if settled && ctx.parentRuleCtx != nil {
		ctx.parentRuleCtx.childDone()
	}
}

// completeSubtree 子树排空时触发完成回调。排空不等于完成：汇合节点等待前驱期间
// 所在分支已结清，它仍可能续流，须等全部汇合结清。
func (c *ContextObserver) completeSubtree(ctx *DefaultRuleContext) {
	c.Lock()
	held := c.activeJoins > 0
	if held && atomic.LoadInt32(&ctx.completionDone) == 0 {
		if c.pendingCompletions == nil {
			c.pendingCompletions = make(map[*DefaultRuleContext]struct{})
		}
		c.pendingCompletions[ctx] = struct{}{}
	}
	c.Unlock()
	if !held {
		ctx.fireCompletion()
	}
}

// continuationSettled 汇合结清，activeJoins 减一；归零时触发暂扣的完成回调。
// 暂扣期间汇合触发会让子树重新进入在途，须确认此刻确实排空，未排空的等它
// 下次排空时再触发
func (c *ContextObserver) continuationSettled() {
	c.Lock()
	c.activeJoins--
	var released []*DefaultRuleContext
	if c.activeJoins <= 0 {
		for ctx := range c.pendingCompletions {
			if ctx.drained() && atomic.CompareAndSwapInt32(&ctx.completionDone, 0, 1) {
				released = append(released, ctx)
			}
		}
		c.pendingCompletions = nil
	}
	c.Unlock()
	for _, ctx := range released {
		ctx.onAllNodeCompleted()
	}
}

// joinNodeCallback represents a callback function for when a join node completes.
type joinNodeCallback struct {
	lcaNodeId  string //joinNodeId 节点最近共同祖先节点
	joinNodeId string
	//expectedFromIds join 的全部前驱节点，前驱到齐即放行，不再等待 LCA 子树排空
	expectedFromIds map[string]struct{}
	//ancestorChains 前驱节点 -> 前驱自身及其祖先链上的全部节点。
	//汇合节点（不限于 join 组件）吞入消息后择机再发出，未触发期间不占分支计数；
	//LCA 排空时若链上有汇合节点仍可能续流，对应前驱不能按"条件分支未执行"提前放行
	ancestorChains map[string][]string
	//owner 首条到达的上下文，续流由它发出；触发时重新打开它到父节点的边
	owner    *DefaultRuleContext
	callback func([]types.WrapperMsg)
}

// DefaultRuleContext is the default context for message processing in the rule engine.
type DefaultRuleContext struct {
	// Context for sharing semaphores and data across different components.
	context context.Context
	// Configuration settings for the rule engine.
	config types.Config
	// inMsg 当前节点正在处理的消息。StateScopes() 据此解析宿主状态作用域：JS 这类
	// 脚本引擎只拿到函数实参，读不到正在处理的消息
	inMsg types.RuleMsg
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
	// subtreeState 子树在途状态：高位为未完成子节点数，低两位为到父节点的边是否
	// 打开、是否已封存（见 edgeOpenBit/sealedBit）。上下文创建即打开（父节点派发
	// 时已计入未完成）。必须在同一个原子字里变更：排空关边与重新进入在途开边
	// 并发时，只看计数或只看边位都会判错
	subtreeState int32
	// joinContinuation 本上下文是否发出了 join 的续流（只有首条到达的上下文会发出）：
	// 0 否，1 在飞，2 已结清（子计数归零）
	joinContinuation int32
	// Parent rule context.
	parentRuleCtx *DefaultRuleContext
	// Event that triggers once when all child nodes have completed, executed only once.
	onAllNodeCompleted func()
	// completionDone onAllNodeCompleted 是否已触发
	completionDone int32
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
		subtreeState:    edgeOpenBit,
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

		hasEndNode:   ctx.hasEndNode,
		subtreeState: edgeOpenBit,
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
		ctx.inMsg = msg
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
	var ancestorChains map[string][]string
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
			ancestorChains = ctx.ruleChainCtx.ancestorChains(selfNodeId, expectedFromIds)
		}
	}
	state := ctx.observer.addInMsg(ctx, selfNodeId, fromId, lcaNodeId, expectedFromIds, ancestorChains, msg, errStr, callback)
	if state == joinArrivalDropped && ctx.config.Logger != nil {
		ctx.config.Logger.Warnf("join node %s already completed, message from %s dropped", selfNodeId, fromId)
	}
	//通知当前节点至共同祖先这分支链已经执行完。
	ctx.observer.settleArrival(ctx, selfNodeId)
	// 注意：不在这里标记 join 节点完成
	// 汇合节点是否完成取决于它的续流，由续流排空时记录；LCA 节点则随父边结清、
	// 计数归零被标记为完成。立即标记的话，fork 节点直连 join 时会在其他子节点
	// 完成前就被标记为完成，导致 join 过早触发回调。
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
		err := fmt.Errorf("ruleChain id=%s not found: %w", ruleChainId, types.ErrRuleChainNotFound)
		// A failed dispatch is also a completed child invocation. Apply options to
		// a separate context so the caller's callbacks/context remain unchanged.
		failed := NewRuleContext(ctx.GetContext(), ctx.config, ctx.ruleChainCtx, ctx.From(), ctx.Self(), ctx.pool, nil, ctx.GetRuleChainPool())
		for _, opt := range opts {
			opt(failed)
		}
		if failed.onEnd != nil {
			failed.onEnd(failed, msg, err, types.Failure)
		} else {
			ctx.TellFailure(msg, err)
		}
		if failed.onAllNodeCompleted != nil {
			failed.onAllNodeCompleted()
		}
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

	// 无错误且关系类型为空或 types.Suspend：节点停住、未向下路由。先登记再结清在途
	// 计数：结清会让子树排空，随即触发下游 join 的放行判定
	if err == nil && (relationType == "" || relationType == types.Suspend) &&
		ctx.self != nil && ctx.observer != nil {
		ctx.observer.markStopped(ctx.GetSelfId())
	}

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

// 子树在途计数：每个上下文到父节点有一条"边"，打开表示本子树在途、已计入父节点的
// 未完成数。子节点进入在途时开边，排空时关边，开与关各自恰好向上传递一次。
// 普通节点创建即开边、跑完关边。汇合节点多两段：等到前驱消息时先关边（所在分支
// 就此结束，被条件跳过的兄弟分支不影响它靠祖先排空放行），触发续流时重新开边
// （续流在途，祖先不会提前排空），续流跑完封存（迟到的前驱不能再把它拉回在途）。
const (
	// edgeOpenBit subtreeState 的 bit0：到父节点的边是否打开
	edgeOpenBit int32 = 1
	// sealedBit subtreeState 的 bit1：汇合续流已结束（跑完，或节点异常退出），
	// 本上下文不会再续流。封存后边不再打开：迟到的前驱若让汇合"触发"，
	// 已没有等待方去续流，打开的边将无人关闭
	sealedBit int32 = 2
)

// subtreeCount 未完成子节点数。不 Tell 而直接结束的叶子会减到负数，<=0 即视为排空
func subtreeCount(state int32) int32 {
	return state >> 2
}

// subtreePending 是否还有在途子节点
func (ctx *DefaultRuleContext) subtreePending() bool {
	return subtreeCount(atomic.LoadInt32(&ctx.subtreeState)) > 0
}

// subtreeOpen 到父节点的边是否打开
func subtreeOpen(state int32) bool {
	return state&edgeOpenBit == edgeOpenBit
}

// 增加一个待执行子节点
func (ctx *DefaultRuleContext) childReady(msg types.RuleMsg, relationType string) {
	if relationType != types.Stream || (relationType == types.Stream && msg.GetMetadata().Has(types.KeyStreamStart)) {
		ctx.childInFlight()
	}
}

// childInFlight 一个子节点进入在途。本子树此前已排空的话父边已关闭，须重新打开：
// 这次在途才对祖先可见，完成时也才有边可结清
func (ctx *DefaultRuleContext) childInFlight() {
	atomic.AddInt32(&ctx.subtreeState, 4)
	ctx.openEdge()
}

// openEdge 打开到父节点的边并通知父节点。已打开或已封存则什么都不做
func (ctx *DefaultRuleContext) openEdge() bool {
	for {
		state := atomic.LoadInt32(&ctx.subtreeState)
		if state&(edgeOpenBit|sealedBit) != 0 {
			return false
		}
		if atomic.CompareAndSwapInt32(&ctx.subtreeState, state, state|edgeOpenBit) {
			if ctx.parentRuleCtx != nil {
				ctx.parentRuleCtx.childInFlight()
			}
			return true
		}
	}
}

// setPendingChildren 直接设置未完成子节点数。恢复执行时子上下文不经 childReady 创建
func (ctx *DefaultRuleContext) setPendingChildren(n int32) {
	atomic.StoreInt32(&ctx.subtreeState, n<<2|edgeOpenBit)
}

// 减少一个待执行子节点
// 如果返回数量0，表示该分支链条已经都执行完成，递归父节点，直到所有节点都处理完，则触发onAllNodeCompleted事件。
func (ctx *DefaultRuleContext) childDone() {
	if subtreeCount(atomic.AddInt32(&ctx.subtreeState, -4)) > 0 {
		return
	}
	if atomic.LoadInt32(&ctx.joinContinuation) == 1 {
		// 本上下文发出的汇合续流跑完：排空并封存
		if ctx.seal() {
			ctx.onSubtreeDrained()
			ctx.settleJoinContinuation()
		}
		return
	}
	if ctx.closeEdge() {
		ctx.onSubtreeDrained()
	}
}

// closeEdge 子树排空：关闭到父节点的边。计数归零后又进入在途的不关
func (ctx *DefaultRuleContext) closeEdge() bool {
	for {
		state := atomic.LoadInt32(&ctx.subtreeState)
		if subtreeCount(state) > 0 || !subtreeOpen(state) {
			return false
		}
		if atomic.CompareAndSwapInt32(&ctx.subtreeState, state, state&^edgeOpenBit) {
			return true
		}
	}
}

// seal 汇合续流跑完：关闭到父节点的边并封存。计数归零后又进入在途的不封
func (ctx *DefaultRuleContext) seal() bool {
	for {
		state := atomic.LoadInt32(&ctx.subtreeState)
		if subtreeCount(state) > 0 || !subtreeOpen(state) {
			return false
		}
		if atomic.CompareAndSwapInt32(&ctx.subtreeState, state, state&^edgeOpenBit|sealedBit) {
			return true
		}
	}
}

// sealed 汇合续流是否已结束
func (ctx *DefaultRuleContext) sealed() bool {
	return atomic.LoadInt32(&ctx.subtreeState)&sealedBit != 0
}

// drained 到父节点的边是否已关闭（子树排空，或汇合到达时已结清）
func (ctx *DefaultRuleContext) drained() bool {
	return !subtreeOpen(atomic.LoadInt32(&ctx.subtreeState))
}

// settleJoinContinuation 汇合续流结清。排在排空处理之后：续流沿途的完成标记先落定，
// 暂扣的完成回调再触发
func (ctx *DefaultRuleContext) settleJoinContinuation() {
	if atomic.CompareAndSwapInt32(&ctx.joinContinuation, 1, 2) {
		ctx.observer.continuationSettled()
	}
}

// fireCompletion 触发完成回调，只触发一次
func (ctx *DefaultRuleContext) fireCompletion() {
	if atomic.CompareAndSwapInt32(&ctx.completionDone, 0, 1) {
		ctx.onAllNodeCompleted()
	}
}

// abandon 本上下文不会再续流（节点 panic，或上下文取消后组件直接返回）：
// 封存并结清它登记的汇合，否则完成回调被一直扣住、下游 join 的排空兜底一直被堵。
// 有在途的后续消息时留给它们完成时结清
func (ctx *DefaultRuleContext) abandon() {
	if atomic.LoadInt32(&ctx.joinContinuation) != 1 || ctx.subtreePending() {
		return
	}
	ctx.markSealed()
	if ctx.closeEdge() {
		ctx.onSubtreeDrained()
	} else if ctx.observer != nil {
		// 等待前驱期间尚未排空过：补记节点完成，下游 join 的排空兜底据此放行
		ctx.observer.executedNode(ctx.GetSelfId())
	}
	ctx.settleJoinContinuation()
}

// markSealed 封存，不论边当前是否打开
func (ctx *DefaultRuleContext) markSealed() {
	for {
		state := atomic.LoadInt32(&ctx.subtreeState)
		if state&sealedBit != 0 {
			return
		}
		if atomic.CompareAndSwapInt32(&ctx.subtreeState, state, state|sealedBit) {
			return
		}
	}
}

// onSubtreeDrained 子树排空：向上结清父边、记录节点完成、触发完成回调。
// 上下文被重新打开（join 续流、TellSelf）后再次排空会再次进入，向上结清与开边一一对应
func (ctx *DefaultRuleContext) onSubtreeDrained() {
	// 在进行任何异步操作前捕获需要的值，避免并发问题
	parentRuleCtx := ctx.parentRuleCtx
	selfId := ctx.GetSelfId()
	var parentSelfId string
	if parentRuleCtx != nil {
		parentSelfId = parentRuleCtx.GetSelfId()
	}
	observer := ctx.observer

	//该节点已经执行完成，通知父节点
	if parentRuleCtx != nil {
		parentRuleCtx.childDone()
	}

	// 只有在observer存在时才记录节点执行完成（通常是join节点场景）
	if observer != nil && (parentRuleCtx == nil || selfId != parentSelfId) {
		//记录当前节点执行完成
		observer.executedNode(selfId)
	}
	if ctx.onAllNodeCompleted != nil {
		if observer == nil {
			ctx.onAllNodeCompleted()
		} else {
			observer.completeSubtree(ctx)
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
					//调用DoOnEnd 会调用 childDone() 结清在途计数，所以childReady和childDone成对出现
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
	// 声明在 defer 之前：recover 时要按它的状态收尾
	nextCtx := (*DefaultRuleContext)(nil)
	defer func() {
		//捕捉异常
		if e := recover(); e != nil {
			err := fmt.Errorf("node %s panic: %v", nextNode.GetNodeId().Id, e)
			if ctx.config.Logger != nil {
				ctx.config.Logger.Errorf("%s", err.Error())
			}
			//执行After aop
			msg = ctx.executeAfterAop(msg, err, relationType)
			if nextCtx != nil {
				// 节点异常退出后不再续流，它登记的汇合就此结清
				nextCtx.abandon()
				// 边已关（到达或排空时结清过）或还有在途子节点（排空时会结清），
				// 这条边不缺结清，补一条对冲 DoOnEnd 的结清；只有边开着且无在途
				// 子节点才由 DoOnEnd 补上唯一一次
				if nextCtx.drained() || nextCtx.subtreePending() {
					ctx.childReady(msg, relationType)
				}
			}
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

	nextCtx = ctx.NewNextNodeRuleContext(nextNode)

	//环绕aop
	if !nextCtx.executeAroundAop(msg, relationType) {
		// 如果AroundAspect阻止了执行，需要调用childDone来平衡之前的childReady
		ctx.childDone()
		return
	}
	// AroundAop 已经执行节点OnMsg逻辑，不在执行下面的逻辑
	ctx.setRelationType(nextCtx, relationType)
	nextCtx.inMsg = msg
	nextNode.OnMsg(nextCtx, msg)
	// 上下文取消后组件可能直接返回、不再续流：它登记的汇合不会再触发，就此结清
	if atomic.LoadInt32(&nextCtx.joinContinuation) == 1 && ctx.GetContext() != nil && ctx.GetContext().Err() != nil {
		nextCtx.abandon()
	}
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
