/*
 * Copyright 2026 The RuleGo Authors.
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
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"github.com/rulego/rulego/api/types"
	"github.com/rulego/rulego/test/assert"
	"github.com/rulego/rulego/utils/str"
)

// varsChainDsl 一条带 vars 默认值和 exprFilter 引用 `${vars.limit}` 的链
var varsChainDsl = `{
  "ruleChain": {
    "id": "tpl",
    "name": "tplChain",
    "configuration": {"vars": {"limit": "5"}}
  },
  "metadata": {
    "firstNodeIndex": 0,
    "nodes": [
      {"id": "n1", "type": "exprFilter", "name": "f", "configuration": {"expr": "msg.value > ${vars.limit}"}}
    ]
  }
}`

// instanceIdChainDsl 节点脚本引用 `${ruleChain.id}`，验证实例 id 归一
var instanceIdChainDsl = `{
  "ruleChain": {
    "id": "tpl",
    "name": "tplChain"
  },
  "metadata": {
    "firstNodeIndex": 0,
    "nodes": [
      {"id": "n1", "type": "jsTransform", "name": "t", "configuration": {"jsScript": "metadata['chainId']='${ruleChain.id}'; return {'msg':msg,'metadata':metadata,'msgType':msgType};"}}
    ]
  }
}`

func newVarsTestMsg(value int) types.RuleMsg {
	return types.NewMsg(0, "TEST", types.JSON, types.NewMetadata(), `{"value":`+str.ToString(value)+`}`)
}

// collectRelations 跑一条消息并收集各分支的 relationType
func collectRelations(t *testing.T, e types.RuleEngine, value int) []string {
	t.Helper()
	var mu sync.Mutex
	var relations []string
	msg := newVarsTestMsg(value)
	e.OnMsgAndWait(msg, types.WithOnEnd(func(_ types.RuleContext, _ types.RuleMsg, err error, relationType string) {
		mu.Lock()
		defer mu.Unlock()
		assert.True(t, err == nil, "onEnd err: %v", err)
		relations = append(relations, relationType)
	}))
	return relations
}

func containsRelation(relations []string, target string) bool {
	for _, r := range relations {
		if r == target {
			return true
		}
	}
	return false
}

// TestWithVars 实例参数绑定：合并进 vars（同名覆盖）、运行期替换生效
func TestWithVars(t *testing.T) {
	e, err := NewRuleEngine("inst1", []byte(varsChainDsl), types.WithVars(map[string]string{"limit": "10"}))
	assert.Nil(t, err)
	defer e.Stop(context.Background())

	// 参数可查
	assert.Equal(t, map[string]string{"limit": "10"}, e.Vars())

	// DSL 默认值被实例值覆盖
	varsMap := str.ToStringMapString(e.Definition().RuleChain.Configuration[types.Vars])
	assert.Equal(t, "10", varsMap["limit"])

	// 运行期替换生效：实例阈值 10
	assert.True(t, containsRelation(collectRelations(t, e, 15), "True"))
	assert.True(t, containsRelation(collectRelations(t, e, 1), "False"))
}

// TestWithVarsReloadRetention 重载不传参沿用上次的参数；显式传参替换
func TestWithVarsReloadRetention(t *testing.T) {
	e, err := NewRuleEngine("inst1", []byte(varsChainDsl), types.WithVars(map[string]string{"limit": "10"}))
	assert.Nil(t, err)
	defer e.Stop(context.Background())

	// 不重新传参：沿用 limit=10
	assert.Nil(t, e.ReloadSelf([]byte(varsChainDsl)))
	assert.Equal(t, map[string]string{"limit": "10"}, e.Vars())
	assert.True(t, containsRelation(collectRelations(t, e, 15), "True"))

	// 显式改参：替换整组参数
	assert.Nil(t, e.ReloadSelf([]byte(varsChainDsl), types.WithVars(map[string]string{"limit": "3"})))
	assert.Equal(t, map[string]string{"limit": "3"}, e.Vars())
	assert.True(t, containsRelation(collectRelations(t, e, 5), "True"))
	assert.True(t, containsRelation(collectRelations(t, e, 15), "True"))
}

// strictChainDsl 无默认值、直接引用 `${vars.limit}` 的链，严格校验用
var strictChainDsl = `{
  "ruleChain": {
    "id": "tpl",
    "name": "tplChain"
  },
  "metadata": {
    "firstNodeIndex": 0,
    "nodes": [
      {"id": "n1", "type": "exprFilter", "name": "f", "configuration": {"expr": "msg.value > ${vars.limit}"}}
    ]
  }
}`

// TestStrictMissingVars 严格校验：`${vars.xxx}` 缺值初始化报错并列出变量名；
// 不带 WithVars 的存量链保持原行为（占位符原样保留、不报错）
func TestStrictMissingVars(t *testing.T) {
	// 节点配置缺变量
	_, err := NewRuleEngine("inst1", []byte(strictChainDsl), types.WithVars(map[string]string{"other": "1"}))
	assert.True(t, err != nil, "expect missing vars error")
	assert.True(t, err != nil && strings.Contains(err.Error(), "limit"), "error should mention missing var name, got: %v", err)

	// 实例参数补上了就不报错
	e2, err := NewRuleEngine("inst1b", []byte(strictChainDsl), types.WithVars(map[string]string{"limit": "8"}))
	assert.Nil(t, err)
	e2.Stop(context.Background())

	// 端点缺变量
	endpointDsl := `{
	  "ruleChain": {"id": "tpl", "name": "tpl"},
	  "metadata": {
	    "firstNodeIndex": 0,
	    "endpoints": [
	      {"id": "e1", "type": "endpoint/schedule",
	       "routers": [{"id": "r1", "from": {"id": "s1", "path": "${vars.cron}"}, "to": {"id": "n1"}}]}
	    ],
	    "nodes": [
	      {"id": "n1", "type": "exprFilter", "name": "f", "configuration": {"expr": "msg.value > 1"}}
	    ]
	  }
	}`
	_, err = NewRuleEngine("inst2", []byte(endpointDsl), types.WithVars(map[string]string{}))
	assert.True(t, err != nil, "expect missing endpoint var error")
	assert.True(t, err != nil && strings.Contains(err.Error(), "cron"), "error should mention cron, got: %v", err)

	// 存量链（不带 WithVars）缺变量不报错
	e, err := NewRuleEngine("legacy", []byte(varsChainDsl))
	assert.Nil(t, err)
	e.Stop(context.Background())
}

// TestInstanceIdNormalization 实例的定义 id 归一成引擎 id，`${ruleChain.id}`、
// 重载后的上下文 id 与之一致；定义 id 不登记为别名
func TestInstanceIdNormalization(t *testing.T) {
	e, err := NewRuleEngine("tpl@1", []byte(instanceIdChainDsl), types.WithVars(nil))
	assert.Nil(t, err)
	defer e.Stop(context.Background())

	// 定义里的 id 归一
	assert.Equal(t, "tpl@1", e.Definition().RuleChain.ID)
	assert.Equal(t, "tpl@1", e.RootRuleChainCtx().Definition().RuleChain.ID)
	assert.Equal(t, 0, len(e.Aliases()), "definition id must not become a lookup key, got: %v", e.Aliases())

	// `${ruleChain.id}` 在初始化期替换成实例 id
	var chainId string
	var mu sync.Mutex
	msg := newVarsTestMsg(1)
	e.OnMsgAndWait(msg, types.WithOnEnd(func(_ types.RuleContext, m types.RuleMsg, err error, relationType string) {
		mu.Lock()
		defer mu.Unlock()
		chainId = m.Metadata.GetValue("chainId")
	}))
	assert.Equal(t, "tpl@1", chainId)

	// Reload 用引擎当前的 DSL 重载，id 与参数都不变
	assert.Nil(t, e.Reload())
	assert.Equal(t, "tpl@1", e.RootRuleChainCtx().Definition().RuleChain.ID)
	assert.Equal(t, "tpl@1", e.RootRuleChainCtx().GetNodeId().Id)
	assert.Equal(t, map[string]string{}, e.Vars())

	// 重载换一份定义，id 仍归一到引擎 id
	assert.Nil(t, e.ReloadSelf([]byte(varsChainDsl), types.WithVars(map[string]string{"limit": "7"})))
	assert.Equal(t, "tpl@1", e.RootRuleChainCtx().Definition().RuleChain.ID)
	assert.Equal(t, map[string]string{"limit": "7"}, e.Vars())
	assert.True(t, containsRelation(collectRelations(t, e, 5), "False"))
	assert.True(t, containsRelation(collectRelations(t, e, 10), "True"))
}

// TestExplicitIdWithoutVarsKeepsDefinitionId 不带 WithVars 的引擎行为不变：
// 显式 id 只覆盖上下文 id，定义 id 与 `${ruleChain.id}` 仍是 DSL 里的值，定义 id 记为别名
func TestExplicitIdWithoutVarsKeepsDefinitionId(t *testing.T) {
	e, err := NewRuleEngine("registered-id", []byte(instanceIdChainDsl))
	assert.Nil(t, err)
	defer e.Stop(context.Background())

	assert.Equal(t, "tpl", e.Definition().RuleChain.ID)
	assert.Equal(t, "registered-id", e.RootRuleChainCtx().GetNodeId().Id)
	assert.True(t, contains(e.Aliases(), "tpl"))

	var chainId string
	var mu sync.Mutex
	e.OnMsgAndWait(newVarsTestMsg(1), types.WithOnEnd(func(_ types.RuleContext, m types.RuleMsg, err error, relationType string) {
		mu.Lock()
		defer mu.Unlock()
		chainId = m.Metadata.GetValue("chainId")
	}))
	assert.Equal(t, "tpl", chainId)

	assert.Nil(t, e.Reload())
	assert.Equal(t, "tpl", e.Definition().RuleChain.ID)
}

// TestPoolInstancesAddressedByIdOnly 同一定义的多个实例不抢占定义 id：
// 按定义 id 查不到任何实例，实例只按各自的引擎 id 寻址
func TestPoolInstancesAddressedByIdOnly(t *testing.T) {
	pool := NewPool()
	defer pool.Stop()

	e1, err := pool.New("tpl@1", []byte(instanceIdChainDsl), types.WithVars(nil))
	assert.Nil(t, err)
	e2, err := pool.New("tpl@2", []byte(instanceIdChainDsl), types.WithVars(nil))
	assert.Nil(t, err)

	_, ok := pool.Get("tpl")
	assert.False(t, ok, "definition id must not resolve to an arbitrary instance")

	got1, ok := pool.Get("tpl@1")
	assert.True(t, ok)
	assert.True(t, got1 == e1)
	got2, ok := pool.Get("tpl@2")
	assert.True(t, ok)
	assert.True(t, got2 == e2)

	// 删除其中一个不影响另一个
	pool.Del("tpl@1")
	_, ok = pool.Get("tpl@2")
	assert.True(t, ok)
}

func contains(list []string, target string) bool {
	for _, item := range list {
		if item == target {
			return true
		}
	}
	return false
}

// endpointRouteChainDsl 定时端点的四条路由：指向定义 id（带与不带节点）、指向别的链、
// 指向以定义 id 为前缀的另一个实例
var endpointRouteChainDsl = `{
  "ruleChain": {"id": "tpl", "name": "tplChain", "root": true},
  "metadata": {
    "firstNodeIndex": 0,
    "endpoints": [
      {"id": "e1", "type": "endpoint/schedule", "name": "tick", "configuration": {},
       "routers": [
         {"from": {"path": "*/5 * * * * *"}, "to": {"path": "chain:tpl:n1"}},
         {"from": {"path": "*/6 * * * * *"}, "to": {"path": "chain:tpl"}},
         {"from": {"path": "*/7 * * * * *"}, "to": {"path": "chain:other:n1"}},
         {"from": {"path": "*/8 * * * * *"}, "to": {"path": "chain:tpl@other:n1"}}
       ]}
    ],
    "nodes": [
      {"id": "n1", "type": "log", "name": "l", "configuration": {"jsScript": "return msg;"}}
    ]
  }
}`

// TestEndpointRoutesFollowInstanceId 实例绑定时端点自引用路由跟着改写：
// 端点按字面 chain:<id> 查池，定义 id 不是实例的查找键，不改写则触发消息被丢弃；
// 指向其他链、其他实例的路由不动
func TestEndpointRoutesFollowInstanceId(t *testing.T) {
	e, err := NewRuleEngine("tpl@k1", []byte(endpointRouteChainDsl), types.WithVars(map[string]string{"limit": "5"}))
	assert.Nil(t, err)
	defer e.Stop(context.Background())

	out, err := e.bindInstanceDef([]byte(endpointRouteChainDsl))
	assert.Nil(t, err)
	var def types.RuleChain
	assert.Nil(t, json.Unmarshal(out, &def))
	assert.Equal(t, "tpl@k1", def.RuleChain.ID)
	routers := def.Metadata.Endpoints[0].Routers
	assert.Equal(t, 4, len(routers))
	assert.Equal(t, "chain:tpl@k1:n1", routers[0].To.Path)
	assert.Equal(t, "chain:tpl@k1", routers[1].To.Path)
	assert.Equal(t, "chain:other:n1", routers[2].To.Path)
	assert.Equal(t, "chain:tpl@other:n1", routers[3].To.Path)
}
