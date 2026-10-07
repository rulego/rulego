/*
 * Copyright 2023 The RuleGo Authors.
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

package action

//规则链节点配置示例：
//{
//        "id": "s1",
//        "type": "delay",
//        "name": "延迟节点",
//        "debugMode": false,
//        "configuration": {
//          "periodInSeconds": 1,
//          "maxPendingMsgs": 1000
//        }
//  }
import (
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/rulego/rulego/api/types"
	"github.com/rulego/rulego/components/base"
	"github.com/rulego/rulego/utils/el"
	"github.com/rulego/rulego/utils/maps"
)

var DelayNodeMsgType = "DELAY_NODE_MSG_TYPE"

// KeyDelayOffsetMs 内部特殊元数据键：延迟偏移时间（毫秒），用于组件执行恢复后从偏移点继续执行
// KeyDelayOffsetMs internal special metadata key: delay offset time in milliseconds
const KeyDelayOffsetMs = "_delayOffsetMs"

// 注册节点
func init() {
	Registry.Add(&DelayNode{})
}

// DelayNodeConfiguration 节点配置
type DelayNodeConfiguration struct {
	// MaxPendingMsgs is the maximum number of pending messages allowed in the delay queue.
	MaxPendingMsgs int `json:"maxPendingMsgs" label:"Max Pending Messages" desc:"Maximum pending messages in delay queue, default 1000"`
	// DelayMs is the delay duration in milliseconds. Supports numbers or expressions like ${metadata.delay}.
	DelayMs string `json:"delayMs" label:"Delay (ms)" desc:"Delay duration in ms. Supports numbers or ${metadata.key} expressions" required:"true"`
	// Overwrite: true keeps only one message during the period, new messages overwrite previous ones.
	Overwrite bool `json:"overwrite" label:"Overwrite" desc:"true=keep only one pending message (new overwrites old), false=queue all messages"`

	// Deprecated: Use DelayMs instead
	PeriodInSeconds int `json:"periodInSeconds" deprecated:"true"`
	// Deprecated: Use DelayMs instead
	PeriodInSecondsPattern string `json:"periodInSecondsPattern" deprecated:"true"`
}

// DelayNode 提供消息延迟能力的组件，支持静态和动态延迟时间
// DelayNode provides message delay capabilities with configurable timing and queue management.
//
// 核心算法：
// Core Algorithm:
// 1. 消息进入挂起队列，启动延迟定时器 - Messages enter pending queue with delay timer
// 2. 定时器到期后从队列移除并发送到Success链 - Timer expires, remove from queue and send to Success
// 3. 覆盖模式：同一时间只保留一条消息 - Overwrite mode: only keep one message at a time
// 4. 队列溢出时发送到Failure链 - Send to Failure on queue overflow
//
// 延迟机制 - Delay mechanisms:
//   - 静态延迟：periodInSeconds - Static delay: periodInSeconds
//   - 动态延迟：periodInSecondsPattern变量替换 - Dynamic delay: periodInSecondsPattern variable substitution
//
// 消息覆盖模式 - Message overwrite modes:
//   - overwrite=false: 队列所有消息 - Queue all messages
//   - overwrite=true: 用新消息替换挂起的消息 - Replace pending message with new one
type DelayNode struct {
	//节点配置
	Config DelayNodeConfiguration
	//消息队列
	PendingMsgs map[string]types.RuleMsg
	//上一条pending msg id
	LastPendingMsgId atomic.Value
	//锁
	mu sync.Mutex
	// delayMsTemplate 延迟时间模板，用于解析动态延迟时间
	// delayMsTemplate template for resolving dynamic delay time
	delayMsTemplate el.Template
	// delayMsValue 预解析的延迟时间数值（毫秒），当DelayMs为纯数字时使用
	// delayMsValue pre-parsed delay time value in milliseconds, used when DelayMs is a pure number
	delayMsValue int64
}

// Type 组件类型
func (x *DelayNode) Type() string {
	return "delay"
}

func (x *DelayNode) New() types.Node {
	return &DelayNode{Config: DelayNodeConfiguration{MaxPendingMsgs: 1000, DelayMs: "60000"}}
}

// Init 初始化
func (x *DelayNode) Init(ruleConfig types.Config, configuration types.Configuration) error {
	x.PendingMsgs = make(map[string]types.RuleMsg)
	x.Config = DelayNodeConfiguration{} //清空配置，否则会保留默认值
	err := maps.Map2Struct(configuration, &x.Config)
	if err != nil {
		return err
	}
	if x.Config.MaxPendingMsgs <= 0 {
		x.Config.MaxPendingMsgs = 1000
	}
	x.LastPendingMsgId.Store("")

	// 初始化延迟时间解析
	// Initialize delay time parsing
	x.Config.DelayMs = strings.TrimSpace(x.Config.DelayMs)
	if x.Config.DelayMs != "" {
		// 尝试直接解析为数值
		if value, err := strconv.ParseInt(x.Config.DelayMs, 10, 64); err == nil {
			// 是纯数字，存储预解析的值
			x.delayMsValue = value
		} else {
			// 不是纯数字，创建模板
			x.delayMsTemplate, err = el.NewTemplate(x.Config.DelayMs)
			if err != nil {
				return fmt.Errorf("failed to create delay time template: %w", err)
			}
		}
	}

	return nil
}

// getDelayMilliseconds 获取延迟时间（毫秒），支持数值和模板两种方式
// getDelayMilliseconds gets the delay time in milliseconds, supporting both numeric and template modes
func (x *DelayNode) getDelayMilliseconds(ctx types.RuleContext, msg types.RuleMsg) (int64, error) {
	// 优先使用新的DelayMs参数
	if x.Config.DelayMs != "" {
		// 如果有预解析的数值，直接返回
		if x.delayMsValue > 0 {
			return x.delayMsValue, nil
		}
		// 如果有模板，使用模板解析
		if x.delayMsTemplate != nil {
			evn := base.NodeUtils.GetEvnAndMetadata(ctx, msg)
			delayStr := x.delayMsTemplate.ExecuteAsString(evn)
			if v, err := strconv.ParseInt(delayStr, 10, 64); err != nil {
				return 0, fmt.Errorf("failed to parse delay time from template result '%s': %w", delayStr, err)
			} else {
				return v, nil
			}
		}
		return 0, fmt.Errorf("no delay time configured")
	}

	// 兼容旧的秒级参数
	periodInSeconds := x.Config.PeriodInSeconds
	//从变量中获取延迟时间
	if x.Config.PeriodInSecondsPattern != "" {
		evn := base.NodeUtils.GetEvnAndMetadata(ctx, msg)
		if v, err := strconv.Atoi(el.ExecuteTemplate(x.Config.PeriodInSecondsPattern, evn)); err != nil {
			return 0, err
		} else {
			periodInSeconds = v
		}
	}
	return int64(periodInSeconds * 1000), nil
}

// getOffsetMilliseconds 从元数据中获取延迟偏移时间（毫秒）
// getOffsetMilliseconds reads delay offset time in milliseconds from message metadata
func (x *DelayNode) getOffsetMilliseconds(msg types.RuleMsg) (int64, error) {
	if msg.Metadata == nil {
		return 0, nil
	}
	v := msg.Metadata.GetValue(KeyDelayOffsetMs)
	if v == "" {
		return 0, nil
	}
	if offset, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64); err != nil {
		return 0, fmt.Errorf("failed to parse offset ms from metadata '%s': %w", v, err)
	} else {
		return offset, nil
	}
}

// OnMsg 处理消息，实现延迟队列逻辑
func (x *DelayNode) OnMsg(ctx types.RuleContext, msg types.RuleMsg) {

	if msg.Type == DelayNodeMsgType {
		x.mu.Lock()
		defer x.mu.Unlock()
		pendingMsg, ok := x.PendingMsgs[msg.Id]
		if ok {
			//清除周期内的消息
			if x.Config.Overwrite {
				x.LastPendingMsgId.Store("")
			}

			delete(x.PendingMsgs, msg.Id)
			ctx.TellSuccess(pendingMsg)
		} else {
			ctx.TellFailure(msg, fmt.Errorf("msg not found"))
		}

	} else if oldMsgId := x.LastPendingMsgId.Load().(string); oldMsgId != "" && x.replacePendingMsg(oldMsgId, msg) {
		//如果是覆盖模式，已替换队列里的消息
		// overwrite mode: the pending message has been replaced
	} else {
		//获取队列长度
		x.mu.Lock()
		length := len(x.PendingMsgs)
		x.mu.Unlock()

		if length < x.Config.MaxPendingMsgs {
			// 获取延迟时间
			periodInMilliseconds, err := x.getDelayMilliseconds(ctx, msg)
			if err != nil {
				ctx.TellFailure(msg, err)
				return
			}
			// 从元数据读取偏移时间
			offsetMs, err := x.getOffsetMilliseconds(msg)
			if err != nil {
				ctx.TellFailure(msg, err)
				return
			}
			// 计算实际延迟
			adjustedDelay := periodInMilliseconds - offsetMs
			if adjustedDelay <= 0 {
				// 少于等于0，立即执行，不再进入延迟队列
				ctx.TellSuccess(msg)
				return
			}

			//如果是覆盖模式
			if x.Config.Overwrite {
				x.LastPendingMsgId.Store(msg.Id)
			}
			x.mu.Lock()
			x.PendingMsgs[msg.Id] = msg
			x.mu.Unlock()

			ackMsg := msg.Copy()
			ackMsg.Type = DelayNodeMsgType
			ctx.TellSelf(ackMsg, adjustedDelay)
		} else {
			ctx.TellFailure(msg, fmt.Errorf("max limit of pending messages"))
		}
	}

}

// replacePendingMsg 覆盖模式下，用新消息替换队列里 oldMsgId 对应的挂起消息，替换成功返回 true。
// 读取 LastPendingMsgId 到获取锁之间，定时器可能已经投递并删除了该消息。这时不能再写入：
// 没有对应的定时器，写入的消息永远不会被投递，并且会一直占用 maxPendingMsgs 的名额。
// 返回 false 时，调用方把它当作新消息，开始新的延迟周期。
// replacePendingMsg replaces the pending message oldMsgId with msg in overwrite mode and reports
// whether it did. The delay timer may have delivered oldMsgId between reading LastPendingMsgId and
// taking the lock; writing to it then would store a message that no timer will ever deliver.
func (x *DelayNode) replacePendingMsg(oldMsgId string, msg types.RuleMsg) bool {
	x.mu.Lock()
	defer x.mu.Unlock()
	if _, ok := x.PendingMsgs[oldMsgId]; !ok {
		return false
	}
	x.PendingMsgs[oldMsgId] = msg
	return true
}

// Destroy 销毁
func (x *DelayNode) Destroy() {
}

// Desc returns the component description
func (x *DelayNode) Desc() string {
	return "Delay message delivery. delayMs supports static values or ${metadata.key} expressions. overwrite=true keeps only one pending message. Routes to Success/Failure"
}
