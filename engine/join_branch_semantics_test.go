package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rulego/rulego/api/types"
	"github.com/rulego/rulego/test/assert"
	"github.com/rulego/rulego/utils/maps"
	"github.com/rulego/rulego/utils/pool"
)

// joinBranchRecorder 记录节点完成时刻与 join 输出，用于断言放行时机与合并内容
type joinBranchRecorder struct {
	start time.Time
	mu    sync.Mutex
	done  map[string]time.Duration
	outs  map[string]string
}

func newJoinBranchRecorder() *joinBranchRecorder {
	return &joinBranchRecorder{
		start: time.Now(),
		done:  make(map[string]time.Duration),
		outs:  make(map[string]string),
	}
}

func (r *joinBranchRecorder) onComplete(ctx types.RuleContext, log types.RuleNodeRunLog) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.done[log.Id] = time.Since(r.start)
	if data := log.OutMsg.GetData(); data != "" {
		r.outs[log.Id] = data
	}
}

func (r *joinBranchRecorder) elapsed(nodeId string) (time.Duration, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	d, ok := r.done[nodeId]
	return d, ok
}

func (r *joinBranchRecorder) output(nodeId string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.outs[nodeId]
}

func runJoinBranchChain(t *testing.T, chainId string, dsl []byte, wait time.Duration) *joinBranchRecorder {
	t.Helper()
	rec := newJoinBranchRecorder()
	config := NewConfig(types.WithDefaultPool())
	ruleEngine, err := New(chainId, dsl, WithConfig(config))
	assert.Nil(t, err)
	ruleEngine.OnMsg(types.NewMsg(0, "TEST_MSG_TYPE", types.JSON, nil, `{"temperature":60}`),
		types.WithOnNodeCompleted(rec.onComplete))
	time.Sleep(wait)
	return rec
}

func parseMergeMap(t *testing.T, data string) map[string]interface{} {
	t.Helper()
	var m map[string]interface{}
	assert.Nil(t, json.Unmarshal([]byte(data), &m))
	return m
}

// TestJoinIgnoresBypassBranch join 只等连入自己的分支，不连入的旁路分支不阻塞放行
//
//	fork → A → J → tail
//	fork → DLY(1.2s) → B（旁路，不连入 J）
func TestJoinIgnoresBypassBranch(t *testing.T) {
	dsl := `{
	  "ruleChain": {"id": "join_bypass_test", "name": "join_bypass"},
	  "metadata": {
	    "nodes": [
	      {"id":"fork","type":"fork","name":"并行分支"},
	      {"id":"A","type":"jsTransform","name":"A","configuration":{"jsScript":"msg='A'; return {'msg':msg,'metadata':metadata,'msgType':msgType,'dataType':dataType};"}},
	      {"id":"DLY","type":"delay","name":"DLY","configuration":{"delayMs":"1200"}},
	      {"id":"B","type":"jsTransform","name":"B","configuration":{"jsScript":"msg='B'; return {'msg':msg,'metadata':metadata,'msgType':msgType,'dataType':dataType};"}},
	      {"id":"J","type":"join","name":"合并","configuration":{"mergeToMap":true,"timeout":5}},
	      {"id":"tail","type":"jsTransform","name":"tail","configuration":{"jsScript":"msg='tail'; return {'msg':msg,'metadata':metadata,'msgType':msgType,'dataType':dataType};"}}
	    ],
	    "connections": [
	      {"fromId":"fork","toId":"A","type":"Success"},
	      {"fromId":"fork","toId":"DLY","type":"Success"},
	      {"fromId":"A","toId":"J","type":"Success"},
	      {"fromId":"DLY","toId":"B","type":"Success"},
	      {"fromId":"J","toId":"tail","type":"Success"}
	    ]
	  }
	}`
	rec := runJoinBranchChain(t, "join_bypass_test", []byte(dsl), 3*time.Second)

	jAt, ok := rec.elapsed("J")
	assert.True(t, ok, "join 应完成")
	assert.True(t, jAt < time.Second, "join 应在旁路分支(1.2s)完成前放行，实际 %v", jAt)
	merged := parseMergeMap(t, rec.output("J"))
	_, hasA := merged["A"]
	assert.True(t, hasA)
	_, hasB := merged["B"]
	assert.False(t, hasB, "旁路分支不连入 join，不应出现在合并结果中")
	_, ok = rec.elapsed("tail")
	assert.True(t, ok, "join 下游应执行")
}

// TestJoinMultiLevelWaitsAllIncoming 多级合并：二级 join 必须等齐全部前驱，
// 包括位于一级 join 续流上的前驱（旁路支先排空也不得提前放行）
//
//	fork → L ──────────────→ J1 → P(800ms) → H ──→ J2 → out
//	fork → W → NF ─────────→ J1
//	fork → W → N1 → W2 → C2 ─────────────────────→ J2
func TestJoinMultiLevelWaitsAllIncoming(t *testing.T) {
	js := func(id string) string {
		return fmt.Sprintf(`{"id":%q,"type":"jsTransform","name":%q,"configuration":{"jsScript":"msg='%s'; return {'msg':msg,'metadata':metadata,'msgType':msgType,'dataType':dataType};"}}`, id, id, id)
	}
	nodes := []string{
		`{"id":"fork","type":"fork","name":"并行分支"}`,
		js("L"), js("W"), js("NF"), js("N1"), js("W2"), js("C2"),
		`{"id":"J1","type":"join","name":"合并1","configuration":{"mergeToMap":false,"timeout":5}}`,
		`{"id":"P","type":"delay","name":"慢支","configuration":{"delayMs":"800"}}`,
		js("H"),
		`{"id":"J2","type":"join","name":"合并2","configuration":{"mergeToMap":true,"timeout":5}}`,
		js("out"),
	}
	conns := [][2]string{
		{"fork", "L"}, {"fork", "W"},
		{"W", "NF"}, {"W", "N1"},
		{"L", "J1"}, {"NF", "J1"},
		{"J1", "P"}, {"P", "H"}, {"H", "J2"},
		{"N1", "W2"}, {"W2", "C2"}, {"C2", "J2"},
		{"J2", "out"},
	}
	connList := make([]string, 0, len(conns))
	for _, c := range conns {
		connList = append(connList, fmt.Sprintf(`{"fromId":%q,"toId":%q,"type":"Success"}`, c[0], c[1]))
	}
	dsl := fmt.Sprintf(`{
	  "ruleChain": {"id": "join_multi_level_test", "name": "join_multi_level"},
	  "metadata": {
	    "nodes": [%s],
	    "connections": [%s]
	  }
	}`, strings.Join(nodes, ","), strings.Join(connList, ","))

	rec := runJoinBranchChain(t, "join_multi_level_test", []byte(dsl), 4*time.Second)

	j1At, ok := rec.elapsed("J1")
	assert.True(t, ok, "一级 join 应完成")
	assert.True(t, j1At < time.Second, "一级 join 前驱(L、NF)送达即放行，不受旁路支影响，实际 %v", j1At)

	hAt, ok := rec.elapsed("H")
	assert.True(t, ok, "一级 join 下游应执行")
	j2At, ok := rec.elapsed("J2")
	assert.True(t, ok, "二级 join 应完成")
	assert.True(t, j2At >= hAt, "二级 join 必须等齐 H 与 C2，不得提前放行")

	merged := parseMergeMap(t, rec.output("J2"))
	_, hasC2 := merged["C2"]
	assert.True(t, hasC2, "旁路支数据应进入二级合并")
	_, hasH := merged["H"]
	assert.True(t, hasH, "一级 join 续流上的前驱数据不得丢失")
	_, ok = rec.elapsed("out")
	assert.True(t, ok, "二级 join 下游应执行")
}

// TestJoinConditionalBranchFallback 条件分支只有一路执行时，join 靠 LCA 排空兜底放行
//
//	swich(temperature>50) -True-> T1 → J → out
//	                       -False-> T2 → J
func TestJoinConditionalBranchFallback(t *testing.T) {
	dsl := `{
	  "ruleChain": {"id": "join_conditional_test", "name": "join_conditional"},
	  "metadata": {
	    "nodes": [
	      {"id":"swich","type":"jsFilter","name":"过滤","configuration":{"jsScript":"return msg.temperature > 50;"}},
	      {"id":"T1","type":"jsTransform","name":"T1","configuration":{"jsScript":"msg='T1'; return {'msg':msg,'metadata':metadata,'msgType':msgType,'dataType':dataType};"}},
	      {"id":"T2","type":"jsTransform","name":"T2","configuration":{"jsScript":"msg='T2'; return {'msg':msg,'metadata':metadata,'msgType':msgType,'dataType':dataType};"}},
	      {"id":"J","type":"join","name":"合并","configuration":{"mergeToMap":true,"timeout":5}},
	      {"id":"out","type":"jsTransform","name":"out","configuration":{"jsScript":"msg='out'; return {'msg':msg,'metadata':metadata,'msgType':msgType,'dataType':dataType};"}}
	    ],
	    "connections": [
	      {"fromId":"swich","toId":"T1","type":"True"},
	      {"fromId":"swich","toId":"T2","type":"False"},
	      {"fromId":"T1","toId":"J","type":"Success"},
	      {"fromId":"T2","toId":"J","type":"Success"},
	      {"fromId":"J","toId":"out","type":"Success"}
	    ]
	  }
	}`
	for _, temp := range []int{60, 30} {
		rec := newJoinBranchRecorder()
		config := NewConfig(types.WithDefaultPool())
		ruleEngine, err := New("join_conditional_test", []byte(dsl), WithConfig(config))
		assert.Nil(t, err)
		ruleEngine.OnMsg(types.NewMsg(0, "TEST_MSG_TYPE", types.JSON, nil,
			fmt.Sprintf(`{"temperature":%d}`, temp)), types.WithOnNodeCompleted(rec.onComplete))
		time.Sleep(time.Millisecond * 500)

		merged := parseMergeMap(t, rec.output("J"))
		assert.True(t, len(merged) == 1, "temperature=%d 只应有一路进入合并", temp)
		expect := "T1"
		if temp <= 50 {
			expect = "T2"
		}
		_, hasExpect := merged[expect]
		assert.True(t, hasExpect)
		_, ok := rec.elapsed("out")
		assert.True(t, ok, "temperature=%d join 下游应执行", temp)
	}
}

// TestJoinComplexTopologyWithFlowNodes 复刻用户"生产流程"拓扑：业务节点全部为
// flow 子链调用，两级 join + 旁路支，验证全链执行且二级合并数据齐全
func TestJoinComplexTopologyWithFlowNodes(t *testing.T) {
	sub := `{
	  "ruleChain": {"id": "join_flow_sub", "name": "测试子链", "root": false},
	  "metadata": {
	    "nodes": [
	      {"id":"node_3","type":"jsTransform","name":"js转换","configuration":{"jsScript":"msg = '已运行' + metadata.fromNodeId;\nreturn {'msg':msg,'metadata':metadata,'msgType':msgType,'dataType':dataType};"}}
	    ],
	    "connections": []
	  }
	}`
	config := NewConfig(types.WithDefaultPool())
	_, err := New("join_flow_sub", []byte(sub), WithConfig(config))
	assert.Nil(t, err)

	fnode := func(id string) string {
		return fmt.Sprintf(`{"id":%q,"type":"flow","name":%q,"configuration":{"extend":false,"targetId":"join_flow_sub"}}`, id, id)
	}
	nodes := []string{
		`{"id":"fork","type":"fork","name":"并行分支"}`,
		fnode("laser"), fnode("flange"), fnode("ndt_flange"), fnode("ndt_2flange_1"),
		`{"id":"J1","type":"join","name":"合并","configuration":{"mergeToMap":false,"timeout":5}}`,
		fnode("pipe_welding"),
		`{"id":"slow","type":"delay","name":"慢支","configuration":{"delayMs":"800"}}`,
		fnode("2flange_welding"), fnode("ndt_2flange_2"), fnode("cnc_2flange"),
		fnode("ndt_pipe"), fnode("cnc_pipe"), fnode("holder"),
		`{"id":"J2","type":"join","name":"合并","configuration":{"mergeToMap":true,"timeout":5}}`,
		fnode("assembly"),
	}
	conns := [][2]string{
		{"fork", "laser"}, {"fork", "flange"},
		{"flange", "ndt_flange"}, {"flange", "ndt_2flange_1"},
		{"laser", "J1"}, {"ndt_flange", "J1"},
		{"J1", "pipe_welding"}, {"pipe_welding", "slow"}, {"slow", "ndt_pipe"},
		{"ndt_pipe", "cnc_pipe"}, {"cnc_pipe", "holder"}, {"holder", "J2"},
		{"ndt_2flange_1", "2flange_welding"}, {"2flange_welding", "ndt_2flange_2"},
		{"ndt_2flange_2", "cnc_2flange"}, {"cnc_2flange", "J2"},
		{"J2", "assembly"},
	}
	connList := make([]string, 0, len(conns))
	for _, c := range conns {
		connList = append(connList, fmt.Sprintf(`{"fromId":%q,"toId":%q,"type":"Success"}`, c[0], c[1]))
	}
	dsl := fmt.Sprintf(`{
	  "ruleChain": {"id": "join_flow_topology_test", "name": "生产流程-test", "debugMode": true},
	  "metadata": {
	    "nodes": [%s],
	    "connections": [%s]
	  }
	}`, strings.Join(nodes, ","), strings.Join(connList, ","))

	rec := runJoinBranchChain(t, "join_flow_topology_test", []byte(dsl), 4*time.Second)

	for _, id := range []string{"laser", "flange", "ndt_flange", "ndt_2flange_1",
		"2flange_welding", "ndt_2flange_2", "cnc_2flange",
		"pipe_welding", "ndt_pipe", "cnc_pipe", "holder", "assembly", "J1", "J2"} {
		_, ok := rec.elapsed(id)
		assert.True(t, ok, "节点 %s 应执行", id)
	}

	merged := parseMergeMap(t, rec.output("J2"))
	_, hasCnc := merged["cnc_2flange"]
	assert.True(t, hasCnc)
	_, hasHolder := merged["holder"]
	assert.True(t, hasHolder, "直管焊接支结果必须进入最终合并")

	holderAt, _ := rec.elapsed("holder")
	assemblyAt, _ := rec.elapsed("assembly")
	assert.True(t, assemblyAt >= holderAt, "部装区必须在两支都到齐后执行")
}

// TestJoinBypassSlowPredNotReleasedEarly 二级 join 的未送达前驱是纯旁路慢支
// （不在任何 join 下游）时，不得被提前放行。join 续流消息的到达级联若把已
// 结清的边再扣一次，fork 会被提前标记完成，二级 join 的 LCA 排空兜底就会
// 带不完整集合提前放行、慢支后到消息被丢弃：
//
//	fork → A1 → J1        fork → Bd(800ms) → B → J2
//	fork → A2 → J1        J1 → M → J2
func TestJoinBypassSlowPredNotReleasedEarly(t *testing.T) {
	js := func(id string) string {
		return fmt.Sprintf(`{"id":%q,"type":"jsTransform","name":%q,"configuration":{"jsScript":"msg='%s'; return {'msg':msg,'metadata':metadata,'msgType':msgType,'dataType':dataType};"}}`, id, id, id)
	}
	nodes := []string{
		`{"id":"fork","type":"fork","name":"fork"}`,
		js("A1"), js("A2"),
		`{"id":"J1","type":"join","name":"J1","configuration":{"mergeToMap":false,"timeout":5}}`,
		js("M"),
		`{"id":"Bd","type":"delay","name":"Bd","configuration":{"delayMs":"800"}}`,
		js("B"),
		`{"id":"J2","type":"join","name":"J2","configuration":{"mergeToMap":true,"timeout":5}}`,
		js("out"),
	}
	conns := [][2]string{
		{"fork", "A1"}, {"fork", "A2"}, {"fork", "Bd"},
		{"A1", "J1"}, {"A2", "J1"},
		{"J1", "M"}, {"M", "J2"},
		{"Bd", "B"}, {"B", "J2"},
		{"J2", "out"},
	}
	connList := make([]string, 0, len(conns))
	for _, c := range conns {
		connList = append(connList, fmt.Sprintf(`{"fromId":%q,"toId":%q,"type":"Success"}`, c[0], c[1]))
	}
	dsl := fmt.Sprintf(`{"ruleChain":{"id":"join_bypass_slow_pred_test"},"metadata":{"nodes":[%s],"connections":[%s]}}`,
		strings.Join(nodes, ","), strings.Join(connList, ","))

	rec := runJoinBranchChain(t, "join_bypass_slow_pred_test", []byte(dsl), 2*time.Second)

	j2At, ok := rec.elapsed("J2")
	assert.True(t, ok, "二级 join 应完成")
	assert.True(t, j2At >= 500*time.Millisecond, "J2 必须等纯旁路慢支 B(800ms) 送达才放行，实际 %v", j2At)
	merged := parseMergeMap(t, rec.output("J2"))
	_, hasM := merged["M"]
	assert.True(t, hasM, "一级 join 续流数据应进入二级合并")
	_, hasB := merged["B"]
	assert.True(t, hasB, "旁路慢支数据不得因提前放行被丢弃")
	_, ok = rec.elapsed("out")
	assert.True(t, ok, "二级 join 下游应执行")
}

// 循环体每轮迭代经 TellNode 全新 observer 执行，体内 join 的等待与触发
// 不跨迭代残留，也不会阻塞迭代推进。TellNode 子执行不携带 runSnapshot，
// 体内节点对 WithOnNodeCompleted 不可见，断言走 for 节点 mode=1 收集的
// 各轮结果（join 合并输出经循环体终点汇入 out 节点）。

// runLoopJoinChain 执行循环+join 链，返回 out 节点（for 下游）的输出数组
func runLoopJoinChain(t *testing.T, chainId string, dsl string) ([]map[string]interface{}, time.Duration) {
	t.Helper()
	rec := newJoinBranchRecorder()
	config := NewConfig(types.WithDefaultPool())
	ruleEngine, err := New(chainId, []byte(dsl), WithConfig(config))
	assert.Nil(t, err)
	ruleEngine.OnMsg(types.NewMsg(0, "TEST_MSG_TYPE", types.JSON, nil, `{}`),
		types.WithOnNodeCompleted(rec.onComplete))
	time.Sleep(2 * time.Second)

	outAt, ok := rec.elapsed("out")
	assert.True(t, ok, "循环完成后下游 out 应执行")
	var list []interface{}
	assert.Nil(t, json.Unmarshal([]byte(rec.output("out")), &list))
	merged := make([]map[string]interface{}, 0, len(list))
	for _, item := range list {
		m, ok := item.(map[string]interface{})
		assert.True(t, ok, "每轮结果应为对象，实际 %v", item)
		merged = append(merged, m)
	}
	return merged, outAt
}

// TestForLoopBodyJoinPerIteration 循环体内 fork/join 每轮独立合并：
//
//	for(1..3, mode=1) → bodyFork → bA → J_body → tail
//	                         └───→ bB → J_body
//	for → out
//
// 每轮 J_body 必须集齐当轮的 bA、bB（值带当轮 _loopItem），不得跨轮混数或丢支
func TestForLoopBodyJoinPerIteration(t *testing.T) {
	js := func(id string) string {
		return fmt.Sprintf(`{"id":%q,"type":"jsTransform","name":%q,"configuration":{"jsScript":"msg='%s'+metadata._loopItem; return {'msg':msg,'metadata':metadata,'msgType':msgType,'dataType':dataType};"}}`, id, id, id)
	}
	dsl := fmt.Sprintf(`{
	  "ruleChain": {"id": "join_loop_body_test", "name": "join_loop_body"},
	  "metadata": {
	    "nodes": [
	      {"id":"forNode","type":"for","name":"循环","configuration":{"range":"1..3","do":"bodyFork","mode":1}},
	      {"id":"bodyFork","type":"fork","name":"循环体分支"},
	      %s,%s,
	      {"id":"J_body","type":"join","name":"体内合并","configuration":{"mergeToMap":true,"timeout":5}},
	      {"id":"tail","type":"jsTransform","name":"tail","configuration":{"jsScript":"return {'msg':msg,'metadata':metadata,'msgType':msgType,'dataType':dataType};"}},
	      {"id":"out","type":"jsTransform","name":"out","configuration":{"jsScript":"return {'msg':msg,'metadata':metadata,'msgType':msgType,'dataType':dataType};"}}
	    ],
	    "connections": [
	      {"fromId":"bodyFork","toId":"bA","type":"Success"},
	      {"fromId":"bodyFork","toId":"bB","type":"Success"},
	      {"fromId":"bA","toId":"J_body","type":"Success"},
	      {"fromId":"bB","toId":"J_body","type":"Success"},
	      {"fromId":"J_body","toId":"tail","type":"Success"},
	      {"fromId":"forNode","toId":"out","type":"Success"}
	    ]
	  }
	}`, js("bA"), js("bB"))

	mergedList, outAt := runLoopJoinChain(t, "join_loop_body_test", dsl)

	assert.True(t, len(mergedList) == 3, "三轮迭代应各产出一次合并，实际 %d 次", len(mergedList))
	seen := make(map[string]bool)
	for _, m := range mergedList {
		a, hasA := m["bA"]
		b, hasB := m["bB"]
		assert.True(t, hasA && hasB, "每轮合并必须集齐 bA、bB 两支，实际 %v", m)
		seen[fmt.Sprintf("%v|%v", a, b)] = true
	}
	assert.True(t, len(seen) == 3, "三轮合并值应各不相同（各带当轮 item），实际 %v", seen)
	assert.True(t, outAt < 1500*time.Millisecond, "循环不应阻塞等待 join 超时，实际 %v", outAt)
}

// TestForLoopBodyJoinConditionalFallback 循环体内条件分支只有一路执行时，
// join 靠 LCA 排空兜底当轮放行，不得等超时、不得跨轮残留：
//
//	for(1..3, mode=1) → swich ─True→ tA → J_body2 → tail2
//	                   └─False→ tB → J_body2
//	for → out
func TestForLoopBodyJoinConditionalFallback(t *testing.T) {
	js := func(id string) string {
		return fmt.Sprintf(`{"id":%q,"type":"jsTransform","name":%q,"configuration":{"jsScript":"msg='%s'+metadata._loopItem; return {'msg':msg,'metadata':metadata,'msgType':msgType,'dataType':dataType};"}}`, id, id, id)
	}
	dsl := fmt.Sprintf(`{
	  "ruleChain": {"id": "join_loop_cond_test", "name": "join_loop_cond"},
	  "metadata": {
	    "nodes": [
	      {"id":"forNode","type":"for","name":"循环","configuration":{"range":"1..3","do":"swich","mode":1}},
	      {"id":"swich","type":"jsFilter","name":"按item分流","configuration":{"jsScript":"return Number(metadata._loopItem) %% 2 == 1;"}},
	      %s,%s,
	      {"id":"J_body2","type":"join","name":"体内合并","configuration":{"mergeToMap":true,"timeout":5}},
	      {"id":"tail2","type":"jsTransform","name":"tail2","configuration":{"jsScript":"return {'msg':msg,'metadata':metadata,'msgType':msgType,'dataType':dataType};"}},
	      {"id":"out","type":"jsTransform","name":"out","configuration":{"jsScript":"return {'msg':msg,'metadata':metadata,'msgType':msgType,'dataType':dataType};"}}
	    ],
	    "connections": [
	      {"fromId":"swich","toId":"tA","type":"True"},
	      {"fromId":"swich","toId":"tB","type":"False"},
	      {"fromId":"tA","toId":"J_body2","type":"Success"},
	      {"fromId":"tB","toId":"J_body2","type":"Success"},
	      {"fromId":"J_body2","toId":"tail2","type":"Success"},
	      {"fromId":"forNode","toId":"out","type":"Success"}
	    ]
	  }
	}`, js("tA"), js("tB"))

	mergedList, outAt := runLoopJoinChain(t, "join_loop_cond_test", dsl)

	assert.True(t, len(mergedList) == 3, "三轮迭代应各产出一次合并，实际 %d 次", len(mergedList))
	found := map[string]bool{}
	for _, m := range mergedList {
		_, hasA := m["tA"]
		_, hasB := m["tB"]
		assert.True(t, hasA != hasB, "每轮只有一路进入合并，实际 %v", m)
		if hasA {
			found[fmt.Sprintf("%v", m["tA"])] = true
		}
		if hasB {
			found[fmt.Sprintf("%v", m["tB"])] = true
		}
	}
	assert.True(t, found["tA1"] && found["tB2"] && found["tA3"],
		"item=1,3 走 True 支、item=2 走 False 支，实际 %v", found)
	assert.True(t, outAt < 1500*time.Millisecond, "条件分支兜底应当轮即时放行，不等超时，实际 %v", outAt)
}

// TestJoinHighVolumeNoPartialMerge 大批量消息下 join 不得出现部分合并。
// 分支派发与分支执行并发进行，join 的放行判定不得早于全部前驱送达，
// 否则合并结果缺支且后到消息被丢弃。
func TestJoinHighVolumeNoPartialMerge(t *testing.T) {
	js := func(id string) string {
		return fmt.Sprintf(`{"id":%q,"type":"jsTransform","name":%q,"configuration":{"jsScript":"msg='%s'; return {'msg':msg,'metadata':metadata,'msgType':msgType,'dataType':dataType};"}}`, id, id, id)
	}
	nodes := []string{
		`{"id":"fork","type":"fork","name":"fork"}`,
		js("b1"), js("b2"), js("b3"), js("b4"),
		`{"id":"J","type":"join","name":"J","configuration":{"mergeToMap":true,"timeout":5}}`,
		`{"id":"tail","type":"jsTransform","name":"tail","configuration":{"jsScript":"return {'msg':msg,'metadata':metadata,'msgType':msgType,'dataType':dataType};"}}`,
	}
	conns := [][2]string{
		{"fork", "b1"}, {"fork", "b2"}, {"fork", "b3"}, {"fork", "b4"},
		{"b1", "J"}, {"b2", "J"}, {"b3", "J"}, {"b4", "J"},
		{"J", "tail"},
	}
	connList := make([]string, 0, len(conns))
	for _, c := range conns {
		connList = append(connList, fmt.Sprintf(`{"fromId":%q,"toId":%q,"type":"Success"}`, c[0], c[1]))
	}
	dsl := fmt.Sprintf(`{"ruleChain":{"id":"join_high_volume_test"},"metadata":{"nodes":[%s],"connections":[%s]}}`,
		strings.Join(nodes, ","), strings.Join(connList, ","))

	config := NewConfig(types.WithDefaultPool())
	e, err := New("join_high_volume_test", []byte(dsl), WithConfig(config))
	assert.Nil(t, err)

	var badOutputs int32
	var wg sync.WaitGroup
	workers := 16
	perWorker := 3125
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		go func() {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				done := make(chan struct{}, 1)
				e.OnMsg(types.NewMsg(0, "T", types.JSON, nil, "{}"),
					types.WithOnEnd(func(ctx types.RuleContext, msg types.RuleMsg, err error, relationType string) {
						if ctx.GetSelfId() != "tail" {
							return
						}
						data := msg.GetData()
						for _, k := range []string{"b1", "b2", "b3", "b4"} {
							if !strings.Contains(data, fmt.Sprintf("%q:%q", k, k)) {
								atomic.AddInt32(&badOutputs, 1)
								break
							}
						}
						select {
						case done <- struct{}{}:
						default:
						}
					}))
				<-done
			}
		}()
	}
	wg.Wait()
	assert.True(t, atomic.LoadInt32(&badOutputs) == 0,
		"join 在高并发下出现部分合并，badOutputs=%d", atomic.LoadInt32(&badOutputs))
}

// TestJoinHighVolumeWaitModeNoHang OnMsgAndWait 高压版。wait 模式阻塞在链完成
// 回调上，异步 OnMsg 版（上方用例）观测不到回调丢失。回归场景：join 续流的
// 完成传播与最后到达分支的边结清交错时，完成回调不会被任何路径触发，wait 永久挂死
func TestJoinHighVolumeWaitModeNoHang(t *testing.T) {
	js := func(id string) string {
		return fmt.Sprintf(`{"id":%q,"type":"jsTransform","name":%q,"configuration":{"jsScript":"msg='%s'; return {'msg':msg,'metadata':metadata,'msgType':msgType,'dataType':dataType};"}}`, id, id, id)
	}
	nodes := []string{
		`{"id":"fork","type":"fork","name":"fork"}`,
		js("b1"), js("b2"), js("b3"), js("b4"),
		`{"id":"J","type":"join","name":"J","configuration":{"mergeToMap":true,"timeout":5}}`,
		`{"id":"tail","type":"jsTransform","name":"tail","configuration":{"jsScript":"return {'msg':msg,'metadata':metadata,'msgType':msgType,'dataType':dataType};"}}`,
	}
	conns := [][2]string{
		{"fork", "b1"}, {"fork", "b2"}, {"fork", "b3"}, {"fork", "b4"},
		{"b1", "J"}, {"b2", "J"}, {"b3", "J"}, {"b4", "J"},
		{"J", "tail"},
	}
	connList := make([]string, 0, len(conns))
	for _, c := range conns {
		connList = append(connList, fmt.Sprintf(`{"fromId":%q,"toId":%q,"type":"Success"}`, c[0], c[1]))
	}
	dsl := fmt.Sprintf(`{"ruleChain":{"id":"join_wait_high_volume_test"},"metadata":{"nodes":[%s],"connections":[%s]}}`,
		strings.Join(nodes, ","), strings.Join(connList, ","))

	config := NewConfig(types.WithDefaultPool())
	e, err := New("join_wait_high_volume_test", []byte(dsl), WithConfig(config))
	assert.Nil(t, err)

	// 每条消息限时：join 兜底超时 5s，正常完成在毫秒级，10s 仍不返回即视为挂死
	const waitTimeout = 10 * time.Second
	var hangs int32
	var wg sync.WaitGroup
	workers := 8
	perWorker := 500
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		go func() {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				done := make(chan struct{})
				go func() {
					defer close(done)
					e.OnMsgAndWait(types.NewMsg(0, "T", types.JSON, nil, "{}"))
				}()
				select {
				case <-done:
				case <-time.After(waitTimeout):
					atomic.AddInt32(&hangs, 1)
					return
				}
			}
		}()
	}
	wg.Wait()
	assert.True(t, atomic.LoadInt32(&hangs) == 0,
		"wait 模式挂死 %d 次（链完成回调丢失）", atomic.LoadInt32(&hangs))
}

// TestJoinTimeoutDoesNotBlockDownstreamFallback 上游 join 超时后，其 Success 路上
// 永远不会送达的前驱不把下游 join 堵到自身超时：join 子树（含超时后的
// Failure 续流）排空后即不再阻塞下游的 LCA 排空兜底
//
//	fork → A1 ───────────────→ J1(timeout=1)
//	fork → DLY(2s) → A2 ─────→ J1（迟到，超时后到达）
//	fork → B2 ───────────────→ J2
//	J1 --Failure→ F1 → outF            （超时续流，~1s 排空）
//	J1 --Success→ X → J2 / Y → J2      （超时后永不执行）
//	J2(timeout=6) --Success→ outJ
//
//	J2 在 ~2s 放行（fork 随 A2 排空、J1 已排空判死）；若 J1 恒判活，J2 只能
//	等自身 6s 超时，且超时走无连接的 Failure 边，outJ 不会执行
func TestJoinTimeoutDoesNotBlockDownstreamFallback(t *testing.T) {
	js := func(id string) string {
		return fmt.Sprintf(`{"id":%q,"type":"jsTransform","name":%q,"configuration":{"jsScript":"msg='%s'; return {'msg':msg,'metadata':metadata,'msgType':msgType,'dataType':dataType};"}}`, id, id, id)
	}
	nodes := []string{
		`{"id":"fork","type":"fork","name":"fork"}`,
		js("A1"),
		`{"id":"DLY","type":"delay","name":"DLY","configuration":{"delayMs":"2000"}}`,
		js("A2"),
		js("B2"),
		`{"id":"J1","type":"join","name":"J1","configuration":{"mergeToMap":true,"timeout":1}}`,
		js("F1"),
		js("outF"),
		js("X"),
		js("Y"),
		`{"id":"J2","type":"join","name":"J2","configuration":{"mergeToMap":true,"timeout":6}}`,
		js("outJ"),
	}
	conns := [][3]string{
		{"fork", "A1", "Success"}, {"fork", "DLY", "Success"}, {"fork", "B2", "Success"},
		{"A1", "J1", "Success"}, {"A2", "J1", "Success"},
		{"J1", "F1", "Failure"}, {"F1", "outF", "Success"},
		{"J1", "X", "Success"}, {"J1", "Y", "Success"},
		{"X", "J2", "Success"}, {"Y", "J2", "Success"}, {"B2", "J2", "Success"},
		{"J2", "outJ", "Success"},
	}
	connList := make([]string, 0, len(conns))
	for _, c := range conns {
		connList = append(connList, fmt.Sprintf(`{"fromId":%q,"toId":%q,"type":%q}`, c[0], c[1], c[2]))
	}
	dsl := fmt.Sprintf(`{"ruleChain":{"id":"join_timeout_fallback_test"},"metadata":{"nodes":[%s],"connections":[%s]}}`,
		strings.Join(nodes, ","), strings.Join(connList, ","))

	rec := runJoinBranchChain(t, "join_timeout_fallback_test", []byte(dsl), 5*time.Second)

	outFAt, ok := rec.elapsed("outF")
	assert.True(t, ok, "J1 超时续流应执行 outF")
	assert.True(t, outFAt >= 800*time.Millisecond && outFAt < 1800*time.Millisecond,
		"J1 应在 1s 超时走 Failure 续流，实际 %v", outFAt)

	outJAt, ok := rec.elapsed("outJ")
	assert.True(t, ok, "J2 应放行并执行 outJ")
	assert.True(t, outJAt < 4500*time.Millisecond,
		"J2 不应等到自身 6s 超时（J1 应已判死），实际 %v", outJAt)
	assert.True(t, outJAt > 1800*time.Millisecond,
		"J2 应等 fork 随 A2(2s) 排空后才放行，实际 %v", outJAt)

	merged := parseMergeMap(t, rec.output("J2"))
	_, hasB2 := merged["B2"]
	assert.True(t, hasB2, "J2 合并结果应含 B2")
	_, hasX := merged["X"]
	assert.False(t, hasX, "超时 join 的 Success 路前驱不应出现")
	_, hasY := merged["Y"]
	assert.False(t, hasY, "超时 join 的 Success 路前驱不应出现")
}

// TestInclusiveMultiRelationNoEarlyCompletion 多关系派发的提前收链回归：tellOrElse
// 若按关系逐段结清计数，多关系 TellNext 中先派发关系的分支同步跑完回卷时，后续
// 关系的分支尚未计数，计数瞬时归零提前触发链完成回调，后续分支游离于计数外。
//
//	s → inc（两 case 全命中，then Case1/Case2）
//	inc --Case1--> fastB（立即完成）
//	inc --Case2--> slowB（100ms 忙等）
//
// pool=1 使 inc 的分支派发走 caller-runs 同步执行，该窗口成为确定性复现。
// 断言：链完成回调触发时，慢分支 slowB 必须已经执行完成。
func TestInclusiveMultiRelationNoEarlyCompletion(t *testing.T) {
	js := func(id, script string) string {
		return fmt.Sprintf(`{"id":%q,"type":"jsTransform","name":%q,"configuration":{"jsScript":%q}}`, id, id, script)
	}
	fast := "msg='fast'; return {'msg':msg,'metadata':metadata,'msgType':msgType,'dataType':dataType};"
	slow := "var s=Date.now(); while(Date.now()-s<100){}; msg='slow'; return {'msg':msg,'metadata':metadata,'msgType':msgType,'dataType':dataType};"
	nodes := []string{
		js("s", fast),
		`{"id":"inc","type":"inclusive","name":"并行命中","configuration":{"cases":[{"case":"metadata.route == 'all'","then":"Case1"},{"case":"metadata.route == 'all'","then":"Case2"}]}}`,
		js("fastB", fast),
		js("slowB", slow),
	}
	conns := [][3]string{
		{"s", "inc", "Success"},
		{"inc", "fastB", "Case1"},
		{"inc", "slowB", "Case2"},
	}
	connList := make([]string, 0, len(conns))
	for _, c := range conns {
		connList = append(connList, fmt.Sprintf(`{"fromId":%q,"toId":%q,"type":%q}`, c[0], c[1], c[2]))
	}
	dsl := fmt.Sprintf(`{"ruleChain":{"id":"inclusive_multi_relation_test"},"metadata":{"nodes":[%s],"connections":[%s]}}`,
		strings.Join(nodes, ","), strings.Join(connList, ","))

	wp := &pool.WorkerPool{MaxWorkersCount: 1}
	wp.Start()
	config := NewConfig()
	config.Pool = wp

	rec := newJoinBranchRecorder()
	completed := make(chan struct{})
	e, err := New("inclusive_multi_relation_test", []byte(dsl), WithConfig(config))
	assert.Nil(t, err)
	md := types.NewMetadata()
	md.PutValue("route", "all")
	e.OnMsg(types.NewMsg(0, "TEST_MSG_TYPE", types.JSON, md, `{"temperature":60}`),
		types.WithOnNodeCompleted(rec.onComplete),
		types.WithOnAllNodeCompleted(func() { close(completed) }))
	select {
	case <-completed:
	case <-time.After(5 * time.Second):
		t.Fatal("链未在 5s 内完成")
	}

	_, ok := rec.elapsed("fastB")
	assert.True(t, ok, "快分支 fastB 应已执行")
	_, ok = rec.elapsed("slowB")
	assert.True(t, ok, "链完成回调触发时慢分支 slowB 尚未完成：完成回调被提前触发，后续分支游离于计数外")
}

// joinCompletionRecorder 记录尾部节点相对链完成回调的执行先后
type joinCompletionRecorder struct {
	tails []string // 须先于链完成回调执行的节点

	mu               sync.Mutex
	done             map[string]struct{} // 已执行的尾部节点
	inSnapshot       int                 // 链完成快照含有的尾部节点数
	doneAtCompletion int                 // 链完成回调触发时已执行的尾部节点数
	completed        chan struct{}
}

func newJoinCompletionRecorder(tails ...string) *joinCompletionRecorder {
	return &joinCompletionRecorder{
		tails:     tails,
		done:      make(map[string]struct{}),
		completed: make(chan struct{}),
	}
}

func (r *joinCompletionRecorder) onEnd(ctx types.RuleContext, _ types.RuleMsg, _ error, _ string) {
	for _, id := range r.tails {
		if ctx.GetSelfId() == id {
			r.mu.Lock()
			r.done[id] = struct{}{}
			r.mu.Unlock()
			return
		}
	}
}

func (r *joinCompletionRecorder) onChainCompleted(_ types.RuleContext, snapshot types.RuleChainRunSnapshot) {
	r.mu.Lock()
	for _, log := range snapshot.Logs {
		for _, id := range r.tails {
			if log.Id == id {
				r.inSnapshot++
			}
		}
	}
	r.mu.Unlock()
	// 链完成处理里 OnRuleChainCompleted 排在 OnAllNodeCompleted 之后，以它为等待点
	close(r.completed)
}

func (r *joinCompletionRecorder) onAllCompleted() {
	r.mu.Lock()
	r.doneAtCompletion = len(r.done)
	r.mu.Unlock()
}

// assertCompletedAfterTails 链完成回调须晚于全部尾部节点：尾部节点都已执行，
// 且出现在链完成快照里
func (r *joinCompletionRecorder) assertCompletedAfterTails(t *testing.T) {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, id := range r.tails {
		_, ok := r.done[id]
		assert.True(t, ok, "尾部节点 %s 未执行", id)
	}
	assert.True(t, r.doneAtCompletion == len(r.tails),
		"链完成回调触发时尾部节点未全部执行：%d/%d", r.doneAtCompletion, len(r.tails))
	assert.True(t, r.inSnapshot == len(r.tails),
		"链完成快照缺少尾部节点：%d/%d", r.inSnapshot, len(r.tails))
}

// runJoinCompletionChain 执行一次链并等待完成。wait 为 true 走 OnMsgAndWait，以其
// 返回时刻为链完成。异步模式传入自定义 context：引擎在链完成时取消它，完成回调
// 若早于尾部节点触发，尾部节点的派发会被取消
func runJoinCompletionChain(t *testing.T, e types.RuleEngine, msg types.RuleMsg, rec *joinCompletionRecorder, wait bool) {
	t.Helper()
	const completionWait = 5 * time.Second
	opts := []types.RuleContextOption{
		types.WithOnEnd(rec.onEnd),
		types.WithOnRuleChainCompleted(rec.onChainCompleted),
	}
	if wait {
		returned := make(chan struct{})
		go func() {
			defer close(returned)
			e.OnMsgAndWait(msg, opts...)
		}()
		select {
		case <-returned:
		case <-time.After(completionWait):
			t.Fatal("OnMsgAndWait 未返回")
		}
		rec.mu.Lock()
		rec.doneAtCompletion = len(rec.done)
		rec.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e.OnMsg(msg, append(opts, types.WithContext(ctx), types.WithOnAllNodeCompleted(rec.onAllCompleted))...)
	select {
	case <-rec.completed:
	case <-time.After(completionWait):
		t.Fatal("链完成回调未触发")
	}
}

// twoLevelJoinDsl 两级 join：外层 join 的最后一条边是慢支，它到达时外层 join 才触发
//
//	fork → fast(150ms) ──→ J1 ──────→ J2 → end
//	fork → J1                          ↑
//	fork → slow(700ms) ───────────────┘
func twoLevelJoinDsl(chainId string) string {
	return fmt.Sprintf(`{"ruleChain":{"id":%q},"metadata":{"nodes":[
	      {"id":"fork","type":"fork"},
	      {"id":"fast","type":"delay","configuration":{"delayMs":"150"}},
	      {"id":"slow","type":"delay","configuration":{"delayMs":"700"}},
	      {"id":"J1","type":"join"},
	      {"id":"J2","type":"join"},
	      {"id":"end","type":"end"}
	    ],"connections":[
	      {"fromId":"fork","toId":"fast","type":"Success"},
	      {"fromId":"fork","toId":"J1","type":"Success"},
	      {"fromId":"fork","toId":"slow","type":"Success"},
	      {"fromId":"fast","toId":"J1","type":"Success"},
	      {"fromId":"J1","toId":"J2","type":"Success"},
	      {"fromId":"slow","toId":"J2","type":"Success"},
	      {"fromId":"J2","toId":"end","type":"Success"}
	    ]}}`, chainId)
}

// TestJoinNestedCompletionWaitsContinuation 两级 join：外层 join 由最后一条边的
// 到达触发，此后内层 join 的续流及其尾部节点尚在途，链完成回调不得早于尾部节点触发
func TestJoinNestedCompletionWaitsContinuation(t *testing.T) {
	e, err := New("join_nested_completion_test", []byte(twoLevelJoinDsl("join_nested_completion_test")),
		WithConfig(NewConfig(types.WithDefaultPool())))
	assert.Nil(t, err)
	defer Del("join_nested_completion_test")

	rec := newJoinCompletionRecorder("end")
	runJoinCompletionChain(t, e, types.NewMsg(0, "T", types.JSON, nil, "{}"), rec, false)
	rec.assertCompletedAfterTails(t)

	// 同步等待模式须等续流跑完再返回
	rec = newJoinCompletionRecorder("end")
	runJoinCompletionChain(t, e, types.NewMsg(0, "T", types.JSON, nil, "{}"), rec, true)
	rec.assertCompletedAfterTails(t)
}

// TestJoinNestedCompletionWaitsFanOutContinuation 内层 join 的续流扇出到外层 join
// 与旁路叶子：叶子先完成，外层 join 要等慢支到达才触发；链完成回调不得早于尾部
// 节点触发
//
//	fork → A → J1 → M ──→ J2 → end
//	fork │           └→ L(300ms) ↑
//	fork → B(700ms) ────────────┘
func TestJoinNestedCompletionWaitsFanOutContinuation(t *testing.T) {
	js := func(id string) string {
		return fmt.Sprintf(`{"id":%q,"type":"jsTransform","name":%q,"configuration":{"jsScript":"msg='%s'; return {'msg':msg,'metadata':metadata,'msgType':msgType,'dataType':dataType};"}}`, id, id, id)
	}
	dsl := fmt.Sprintf(`{"ruleChain":{"id":"join_nested_fanout_test"},"metadata":{"nodes":[
	      {"id":"fork","type":"fork"},
	      %s,
	      {"id":"J1","type":"join"},
	      %s,
	      {"id":"L","type":"delay","configuration":{"delayMs":"300"}},
	      {"id":"B","type":"delay","configuration":{"delayMs":"700"}},
	      {"id":"J2","type":"join","configuration":{"mergeToMap":true}},
	      {"id":"end","type":"end"}
	    ],"connections":[
	      {"fromId":"fork","toId":"A","type":"Success"},
	      {"fromId":"fork","toId":"B","type":"Success"},
	      {"fromId":"A","toId":"J1","type":"Success"},
	      {"fromId":"J1","toId":"M","type":"Success"},
	      {"fromId":"M","toId":"J2","type":"Success"},
	      {"fromId":"M","toId":"L","type":"Success"},
	      {"fromId":"B","toId":"J2","type":"Success"},
	      {"fromId":"J2","toId":"end","type":"Success"}
	    ]}}`, js("A"), js("M"))
	e, err := New("join_nested_fanout_test", []byte(dsl), WithConfig(NewConfig(types.WithDefaultPool())))
	assert.Nil(t, err)
	defer Del("join_nested_fanout_test")

	rec := newJoinCompletionRecorder("end")
	runJoinCompletionChain(t, e, types.NewMsg(0, "T", types.JSON, nil, "{}"), rec, false)
	rec.assertCompletedAfterTails(t)
}

// TestJoinNestedCompletionShapes 其余嵌套形状下链完成回调同样须晚于尾部节点。
// 条件跳过：外层 join 的前驱被 switch 跳过，靠 LCA 排空兜底放行，与祖先计数归零
// 同时发生；超时：外层 join 走 Failure 续流收尾，这条续流同样要计入结清。
// 单级 join 与续流直达叶子作对照
func TestJoinNestedCompletionShapes(t *testing.T) {
	js := func(id string) string {
		return fmt.Sprintf(`{"id":%q,"type":"jsTransform","name":%q,"configuration":{"jsScript":"msg='%s'; return {'msg':msg,'metadata':metadata,'msgType':msgType,'dataType':dataType};"}}`, id, id, id)
	}
	delay := func(id string, ms int) string {
		return fmt.Sprintf(`{"id":%q,"type":"delay","configuration":{"delayMs":"%d"}}`, id, ms)
	}
	join := func(id string, timeout int) string {
		return fmt.Sprintf(`{"id":%q,"type":"join","configuration":{"timeout":%d}}`, id, timeout)
	}
	end := func(id string) string {
		return fmt.Sprintf(`{"id":%q,"type":"end"}`, id)
	}
	fork := `{"id":"fork","type":"fork"}`
	swich := `{"id":"swich","type":"jsFilter","configuration":{"jsScript":"return msg.temperature > 50;"}}`
	tests := []struct {
		name  string
		nodes []string
		conns [][3]string
		msg   string
		tails []string
	}{
		{
			name: "三级嵌套",
			nodes: []string{fork, js("A"), delay("B", 200), delay("C", 400),
				join("J1", 5), join("J2", 5), join("J3", 5), end("end")},
			conns: [][3]string{
				{"fork", "A", "Success"}, {"fork", "B", "Success"}, {"fork", "C", "Success"},
				{"A", "J1", "Success"}, {"B", "J2", "Success"}, {"C", "J3", "Success"},
				{"J1", "J2", "Success"}, {"J2", "J3", "Success"}, {"J3", "end", "Success"},
			},
			tails: []string{"end"},
		},
		{
			name:  "外层 join 的前驱被条件跳过",
			nodes: []string{fork, js("A"), join("J1", 5), swich, js("tA"), js("tB"), join("J2", 5), end("end")},
			conns: [][3]string{
				{"fork", "A", "Success"}, {"fork", "swich", "Success"},
				{"A", "J1", "Success"},
				{"swich", "tA", "True"}, {"swich", "tB", "False"},
				{"tB", "J2", "Success"}, {"J1", "J2", "Success"}, {"J2", "end", "Success"},
			},
			// temperature>50：tB 不执行，J2 的前驱 tB 永远不会送达
			msg:   `{"temperature":60}`,
			tails: []string{"end"},
		},
		{
			name:  "外层 join 超时走 Failure 续流",
			nodes: []string{fork, js("A"), join("J1", 5), delay("B", 2000), join("J2", 1), end("end")},
			conns: [][3]string{
				{"fork", "A", "Success"}, {"fork", "B", "Success"},
				{"A", "J1", "Success"}, {"J1", "J2", "Success"}, {"B", "J2", "Success"},
				{"J2", "end", "Failure"},
			},
			tails: []string{"end"},
		},
		{
			name: "内层续流扇出到两个外层 join",
			nodes: []string{fork, js("A"), join("J1", 5), js("M"), delay("B", 300), join("J2", 5),
				end("end1"), delay("C", 500), join("J3", 5), end("end2")},
			conns: [][3]string{
				{"fork", "A", "Success"}, {"fork", "B", "Success"}, {"fork", "C", "Success"},
				{"A", "J1", "Success"}, {"J1", "M", "Success"},
				{"M", "J2", "Success"}, {"B", "J2", "Success"}, {"J2", "end1", "Success"},
				{"M", "J3", "Success"}, {"C", "J3", "Success"}, {"J3", "end2", "Success"},
			},
			tails: []string{"end1", "end2"},
		},
		{
			name:  "单级 join",
			nodes: []string{fork, delay("A", 100), delay("B", 200), join("J", 5), end("end")},
			conns: [][3]string{
				{"fork", "A", "Success"}, {"fork", "B", "Success"},
				{"A", "J", "Success"}, {"B", "J", "Success"}, {"J", "end", "Success"},
			},
			tails: []string{"end"},
		},
		{
			name:  "续流直达叶子，无 end 节点",
			nodes: []string{fork, delay("fast", 150), delay("slow", 700), join("J1", 5), join("J2", 5), js("leaf")},
			conns: [][3]string{
				{"fork", "fast", "Success"}, {"fork", "J1", "Success"}, {"fork", "slow", "Success"},
				{"fast", "J1", "Success"}, {"J1", "J2", "Success"}, {"slow", "J2", "Success"},
				{"J2", "leaf", "Success"},
			},
			tails: []string{"leaf"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			connList := make([]string, 0, len(tt.conns))
			for _, c := range tt.conns {
				connList = append(connList, fmt.Sprintf(`{"fromId":%q,"toId":%q,"type":%q}`, c[0], c[1], c[2]))
			}
			const chainId = "join_nested_shapes_test"
			dsl := fmt.Sprintf(`{"ruleChain":{"id":%q},"metadata":{"nodes":[%s],"connections":[%s]}}`,
				chainId, strings.Join(tt.nodes, ","), strings.Join(connList, ","))
			e, err := New(chainId, []byte(dsl), WithConfig(NewConfig(types.WithDefaultPool())))
			assert.Nil(t, err)
			defer Del(chainId)

			msg := tt.msg
			if msg == "" {
				msg = "{}"
			}
			rec := newJoinCompletionRecorder(tt.tails...)
			runJoinCompletionChain(t, e, types.NewMsg(0, "T", types.JSON, nil, msg), rec, false)
			rec.assertCompletedAfterTails(t)
		})
	}
}

// TestJoinNestedCompletionInSubChain flow 节点以子链根的完成回调汇总各分支的结束
// 消息；子链内两级 join 的续流未跑完就汇总，尾部节点会从输出中漏掉
//
//	flow(join_nested_flow_sub) → out
//	  子链：fork → fast(150ms) → J1 ──→ J2 → tailSub
//	        fork → J1                  ↑
//	        fork → slow(700ms) ────────┘
func TestJoinNestedCompletionInSubChain(t *testing.T) {
	js := func(id string) string {
		return fmt.Sprintf(`{"id":%q,"type":"jsTransform","name":%q,"configuration":{"jsScript":"msg='%s'; return {'msg':msg,'metadata':metadata,'msgType':msgType,'dataType':dataType};"}}`, id, id, id)
	}
	pass := func(id string) string {
		return fmt.Sprintf(`{"id":%q,"type":"jsTransform","configuration":{"jsScript":"return {'msg':msg,'metadata':metadata,'msgType':msgType,'dataType':dataType};"}}`, id)
	}
	sub := fmt.Sprintf(`{"ruleChain":{"id":"join_nested_flow_sub","root":false},"metadata":{"nodes":[
	      {"id":"fork","type":"fork"},
	      {"id":"fast","type":"delay","configuration":{"delayMs":"150"}},
	      {"id":"slow","type":"delay","configuration":{"delayMs":"700"}},
	      {"id":"J1","type":"join"},
	      {"id":"J2","type":"join"},
	      %s
	    ],"connections":[
	      {"fromId":"fork","toId":"fast","type":"Success"},
	      {"fromId":"fork","toId":"J1","type":"Success"},
	      {"fromId":"fork","toId":"slow","type":"Success"},
	      {"fromId":"fast","toId":"J1","type":"Success"},
	      {"fromId":"J1","toId":"J2","type":"Success"},
	      {"fromId":"slow","toId":"J2","type":"Success"},
	      {"fromId":"J2","toId":"tailSub","type":"Success"}
	    ]}}`, js("tailSub"))
	config := NewConfig(types.WithDefaultPool())
	_, err := New("join_nested_flow_sub", []byte(sub), WithConfig(config))
	assert.Nil(t, err)
	defer Del("join_nested_flow_sub")

	dsl := fmt.Sprintf(`{"ruleChain":{"id":"join_nested_flow_test"},"metadata":{"nodes":[
	      {"id":"f","type":"flow","configuration":{"extend":false,"targetId":"join_nested_flow_sub"}},
	      %s
	    ],"connections":[
	      {"fromId":"f","toId":"out","type":"Success"}
	    ]}}`, pass("out"))
	rec := runJoinBranchChain(t, "join_nested_flow_test", []byte(dsl), 3*time.Second)

	var branches []struct {
		NodeId string `json:"nodeId"`
	}
	assert.Nil(t, json.Unmarshal([]byte(rec.output("f")), &branches))
	assert.True(t, len(branches) == 1 && branches[0].NodeId == "tailSub",
		"flow 输出应含子链尾部的结束消息，实际 %s", rec.output("f"))
}

// TestForLoopBodyNestedJoin 循环体内两级 join：每轮以体内全部节点跑完为结束。
// 外层 join 触发时续流尚未发出，提前结束会让本轮尾部的产出落在轮次之外
//
//	for(1..2, mode=1) → bodyFork → bFastD(50ms) → bFast → J1 ──→ J2 → tail
//	                             └───────────────────────────→ J1
//	                       bodyFork → bSlowD(200ms) → bSlow ────────→ J2
//	for → out
func TestForLoopBodyNestedJoin(t *testing.T) {
	js := func(id string) string {
		return fmt.Sprintf(`{"id":%q,"type":"jsTransform","name":%q,"configuration":{"jsScript":"msg='%s'+metadata._loopItem; return {'msg':msg,'metadata':metadata,'msgType':msgType,'dataType':dataType};"}}`, id, id, id)
	}
	dsl := fmt.Sprintf(`{
	  "ruleChain": {"id": "join_loop_nested_test", "name": "join_loop_nested"},
	  "metadata": {
	    "nodes": [
	      {"id":"forNode","type":"for","name":"循环","configuration":{"range":"1..2","do":"bodyFork","mode":1}},
	      {"id":"bodyFork","type":"fork","name":"循环体分支"},
	      {"id":"bFastD","type":"delay","configuration":{"delayMs":"50"}},
	      {"id":"bSlowD","type":"delay","configuration":{"delayMs":"200"}},
	      {"id":"J1","type":"join","configuration":{"mergeToMap":true,"timeout":5}},
	      {"id":"J2","type":"join","configuration":{"mergeToMap":true,"timeout":5}},
	      %s,%s,
	      {"id":"tail","type":"jsTransform","configuration":{"jsScript":"return {'msg':msg,'metadata':metadata,'msgType':msgType,'dataType':dataType};"}},
	      {"id":"out","type":"jsTransform","configuration":{"jsScript":"return {'msg':msg,'metadata':metadata,'msgType':msgType,'dataType':dataType};"}}
	    ],
	    "connections": [
	      {"fromId":"bodyFork","toId":"bFastD","type":"Success"},
	      {"fromId":"bodyFork","toId":"bSlowD","type":"Success"},
	      {"fromId":"bodyFork","toId":"J1","type":"Success"},
	      {"fromId":"bFastD","toId":"bFast","type":"Success"},
	      {"fromId":"bSlowD","toId":"bSlow","type":"Success"},
	      {"fromId":"bFast","toId":"J1","type":"Success"},
	      {"fromId":"J1","toId":"J2","type":"Success"},
	      {"fromId":"bSlow","toId":"J2","type":"Success"},
	      {"fromId":"J2","toId":"tail","type":"Success"},
	      {"fromId":"forNode","toId":"out","type":"Success"}
	    ]
	  }
	}`, js("bFast"), js("bSlow"))

	// 每轮的尾部产出即 J2 的合并结果，须带当轮的 bFast、bSlow
	mergedList, _ := runLoopJoinChain(t, "join_loop_nested_test", dsl)
	assert.True(t, len(mergedList) == 2, "两轮迭代应各产出一次合并，实际 %d 次：%v", len(mergedList), mergedList)
	seen := make(map[string]bool)
	for _, m := range mergedList {
		seen[fmt.Sprintf("%v|%v", m["bFast"], m["bSlow"])] = true
	}
	assert.True(t, seen["bFast1|bSlow1"] && seen["bFast2|bSlow2"],
		"每轮合并须集齐当轮的 bFast、bSlow，实际 %v", seen)
}

// TestJoinNestedCompletionOnContextCancel 外层 join 等待前驱期间 context 被取消：
// join 走 Failure 分支收尾，链完成回调仍须触发，不得被续流计数一直扣住
func TestJoinNestedCompletionOnContextCancel(t *testing.T) {
	e, err := New("join_nested_cancel_test", []byte(twoLevelJoinDsl("join_nested_cancel_test")),
		WithConfig(NewConfig(types.WithDefaultPool())))
	assert.Nil(t, err)
	defer Del("join_nested_cancel_test")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	completed := make(chan struct{})
	e.OnMsg(types.NewMsg(0, "T", types.JSON, nil, "{}"),
		types.WithContext(ctx), types.WithOnAllNodeCompleted(func() { close(completed) }))
	time.Sleep(300 * time.Millisecond)
	cancel()

	select {
	case <-completed:
	case <-time.After(3 * time.Second):
		t.Fatal("context 取消后链完成回调未触发")
	}
}

// TestJoinNestedCompletionHighVolume 嵌套 join 链高并发下同步等待：每条消息都须
// 在尾部节点执行后返回，不挂死、不提前
//
//	fork → A(30ms) → J1 ──→ J2 → end
//	fork → J1              ↑
//	fork → B(60ms) ────────┘
func TestJoinNestedCompletionHighVolume(t *testing.T) {
	js := func(id string) string {
		return fmt.Sprintf(`{"id":%q,"type":"jsTransform","name":%q,"configuration":{"jsScript":"msg='%s'; return {'msg':msg,'metadata':metadata,'msgType':msgType,'dataType':dataType};"}}`, id, id, id)
	}
	dsl := fmt.Sprintf(`{"ruleChain":{"id":"join_nested_high_volume_test"},"metadata":{"nodes":[
	      {"id":"fork","type":"fork"},
	      {"id":"A","type":"delay","configuration":{"delayMs":"30"}},
	      {"id":"B","type":"delay","configuration":{"delayMs":"60"}},
	      {"id":"J1","type":"join"},
	      {"id":"J2","type":"join"},
	      %s
	    ],"connections":[
	      {"fromId":"fork","toId":"A","type":"Success"},
	      {"fromId":"fork","toId":"B","type":"Success"},
	      {"fromId":"fork","toId":"J1","type":"Success"},
	      {"fromId":"A","toId":"J1","type":"Success"},
	      {"fromId":"J1","toId":"J2","type":"Success"},
	      {"fromId":"B","toId":"J2","type":"Success"},
	      {"fromId":"J2","toId":"end","type":"Success"}
	    ]}}`, js("end"))
	e, err := New("join_nested_high_volume_test", []byte(dsl), WithConfig(NewConfig(types.WithDefaultPool())))
	assert.Nil(t, err)
	defer Del("join_nested_high_volume_test")

	// 每条消息限时：正常完成在 60ms 量级，5s 仍不返回即视为挂死
	const waitTimeout = 5 * time.Second
	var hangs, early int32
	var wg sync.WaitGroup
	workers := 8
	perWorker := 30
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		go func() {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				rec := newJoinCompletionRecorder("end")
				returned := make(chan struct{})
				go func() {
					defer close(returned)
					e.OnMsgAndWait(types.NewMsg(0, "T", types.JSON, nil, "{}"), types.WithOnEnd(rec.onEnd))
				}()
				select {
				case <-returned:
					rec.mu.Lock()
					done := len(rec.done)
					rec.mu.Unlock()
					if done == 0 {
						atomic.AddInt32(&early, 1)
					}
				case <-time.After(waitTimeout):
					atomic.AddInt32(&hangs, 1)
					return
				}
			}
		}()
	}
	wg.Wait()
	assert.True(t, atomic.LoadInt32(&hangs) == 0, "同步等待挂死 %d 次", atomic.LoadInt32(&hangs))
	assert.True(t, atomic.LoadInt32(&early) == 0, "同步等待早于尾部节点返回 %d 次", atomic.LoadInt32(&early))
}

// jsSourceNode 即时节点，输出以节点 id 为内容的消息，join 合并结果按 id 可辨来源
func jsSourceNode(id string) string {
	return fmt.Sprintf(`{"id":%q,"type":"jsTransform","configuration":{"jsScript":"msg='%s'; return {'msg':msg,'metadata':metadata,'msgType':msgType,'dataType':dataType};"}}`, id, id)
}

// buildJoinTestDsl 拼接测试链 DSL，conns 为 from/to/relation 三元组
func buildJoinTestDsl(chainId string, nodes []string, conns [][3]string) string {
	connList := make([]string, 0, len(conns))
	for _, c := range conns {
		connList = append(connList, fmt.Sprintf(`{"fromId":%q,"toId":%q,"type":%q}`, c[0], c[1], c[2]))
	}
	return fmt.Sprintf(`{"ruleChain":{"id":%q},"metadata":{"nodes":[%s],"connections":[%s]}}`,
		chainId, strings.Join(nodes, ","), strings.Join(connList, ","))
}

// testCollectNodeConfig testCollectNode 配置
type testCollectNodeConfig struct {
	// WorkMs 收齐前驱消息后业务处理的耗时（毫秒）
	WorkMs int `json:"workMs"`
	// Fail 业务处理失败，走 Failure 且不向 Success 下游续流
	Fail bool `json:"fail"`
	// Panic 收齐后业务处理 panic，不再续流
	Panic bool `json:"panic"`
	// TellInCallback 不在 OnMsg 里等待，直接在汇合回调里 tell 下游
	TellInCallback bool `json:"tellInCallback"`
	// PanicInCallback 不在 OnMsg 里等待，汇合回调直接 panic
	PanicInCallback bool `json:"panicInCallback"`
	// SilentOnCancel 等待汇合时上下文被取消则直接返回，不 tell
	SilentOnCancel bool `json:"silentOnCancel"`
}

// testCollectNode 自定义汇合组件：经 TellCollect 收齐前驱消息，先做一段业务处理
// 再把结果发往下游；非首条到达的上下文直接返回
type testCollectNode struct {
	Config testCollectNodeConfig
}

func (*testCollectNode) Type() string    { return "test/collect" }
func (*testCollectNode) New() types.Node { return &testCollectNode{} }
func (x *testCollectNode) Init(_ types.Config, configuration types.Configuration) error {
	return maps.Map2Struct(configuration, &x.Config)
}
func (*testCollectNode) Destroy() {}

func (x *testCollectNode) OnMsg(ctx types.RuleContext, msg types.RuleMsg) {
	result := types.NewMsg(0, "COLLECT_RESULT", types.TEXT, msg.Metadata, ctx.GetSelfId())
	if x.Config.PanicInCallback {
		ctx.TellCollect(msg, func([]types.WrapperMsg) { panic("collect callback panicked") })
		return
	}
	if x.Config.TellInCallback {
		ctx.TellCollect(msg, func([]types.WrapperMsg) { ctx.TellSuccess(result) })
		return
	}
	c := make(chan struct{}, 1)
	if !ctx.TellCollect(msg, func([]types.WrapperMsg) { c <- struct{}{} }) {
		return
	}
	// 汇合等待限 1s，前驱全部送达时不触发
	timeoutCtx, cancel := context.WithTimeout(ctx.GetContext(), time.Second)
	defer cancel()
	select {
	case <-timeoutCtx.Done():
		if x.Config.SilentOnCancel && ctx.GetContext().Err() != nil {
			return
		}
		ctx.TellFailure(msg, timeoutCtx.Err())
		return
	case <-c:
	}
	if x.Config.Panic {
		panic("business panicked")
	}
	time.Sleep(time.Duration(x.Config.WorkMs) * time.Millisecond)
	if x.Config.Fail {
		ctx.TellFailure(msg, fmt.Errorf("business failed"))
		return
	}
	ctx.TellSuccess(result)
}

// TestJoinWaitsCustomCollectPredecessor 自定义汇合组件作为前驱时的提前放行回归：
// 它收齐前驱后仍在处理（续流在途），另一支路先到时下游 join 不得放行，
// 否则它的结果到达后被丢弃。
//
//	fork → fast(100ms) → C ─────────┐
//	fork → C              ↑         │ C 收齐后业务处理 200ms
//	fork → other(150ms) → otherOut → J2 → end
func TestJoinWaitsCustomCollectPredecessor(t *testing.T) {
	_ = Registry.Register(&testCollectNode{})
	const chainId = "join_custom_collect_pred_test"
	dsl := buildJoinTestDsl(chainId, []string{
		`{"id":"fork","type":"fork"}`,
		`{"id":"fast","type":"delay","configuration":{"delayMs":"100"}}`,
		`{"id":"other","type":"delay","configuration":{"delayMs":"150"}}`,
		jsSourceNode("otherOut"),
		`{"id":"C","type":"test/collect","configuration":{"workMs":200}}`,
		`{"id":"J2","type":"join","configuration":{"mergeToMap":true}}`,
		jsSourceNode("end"),
	}, [][3]string{
		{"fork", "fast", "Success"}, {"fork", "C", "Success"}, {"fork", "other", "Success"},
		{"fast", "C", "Success"},
		{"other", "otherOut", "Success"},
		{"otherOut", "J2", "Success"}, {"C", "J2", "Success"},
		{"J2", "end", "Success"},
	})

	rec := runJoinBranchChain(t, chainId, []byte(dsl), 2*time.Second)

	merged := parseMergeMap(t, rec.output("J2"))
	assert.True(t, merged["C"] == "C", "J2 合并结果应含自定义汇合组件的输出，实际 %v", merged)
	assert.True(t, merged["otherOut"] == "otherOut", "J2 合并结果应含 otherOut，实际 %v", merged)
	endAt, ok := rec.elapsed("end")
	assert.True(t, ok, "end 应执行")
	assert.True(t, endAt >= 300*time.Millisecond, "end 应在 C 处理完成之后执行，实际 %v", endAt)
}

// TestJoinWaitsCustomCollectAncestor 自定义汇合组件在前驱祖先链上的提前放行回归：
// 前驱 M 看似普通节点，但它上游的汇合续流在途时，下游 join 不得把 M
// 当作条件分支未执行而放行。
//
//	fork → A → C ──→ M ──┐
//	fork → C      ↑      │ C 收齐后业务处理 200ms，其余即时
//	fork → B ───────────→ J2 → end
func TestJoinWaitsCustomCollectAncestor(t *testing.T) {
	_ = Registry.Register(&testCollectNode{})
	const chainId = "join_custom_collect_ancestor_test"
	dsl := buildJoinTestDsl(chainId, []string{
		`{"id":"fork","type":"fork"}`,
		jsSourceNode("A"),
		`{"id":"C","type":"test/collect","configuration":{"workMs":200}}`,
		jsSourceNode("M"),
		jsSourceNode("B"),
		`{"id":"J2","type":"join","configuration":{"mergeToMap":true}}`,
		jsSourceNode("end"),
	}, [][3]string{
		{"fork", "A", "Success"}, {"fork", "C", "Success"}, {"fork", "B", "Success"},
		{"A", "C", "Success"},
		{"C", "M", "Success"},
		{"M", "J2", "Success"}, {"B", "J2", "Success"},
		{"J2", "end", "Success"},
	})

	rec := runJoinBranchChain(t, chainId, []byte(dsl), 2*time.Second)

	merged := parseMergeMap(t, rec.output("J2"))
	assert.True(t, merged["M"] == "M", "J2 合并结果应含 M，实际 %v", merged)
	assert.True(t, merged["B"] == "B", "J2 合并结果应含 B，实际 %v", merged)
}

// TestJoinCustomCollectFailureReleasesDownstream 自定义汇合组件处理失败、不向
// Success 下游续流：下游 join 须在它的子树排空时按排空兜底放行，不能等到自身超时。
//
//	fork → C ──Failure（无边）   C 收齐后业务处理 200ms 失败
//	fork → other(100ms) → otherOut → J2(timeout=1) → end
func TestJoinCustomCollectFailureReleasesDownstream(t *testing.T) {
	_ = Registry.Register(&testCollectNode{})
	const chainId = "join_custom_collect_failure_test"
	dsl := buildJoinTestDsl(chainId, []string{
		`{"id":"fork","type":"fork"}`,
		`{"id":"C","type":"test/collect","configuration":{"workMs":200,"fail":true}}`,
		`{"id":"other","type":"delay","configuration":{"delayMs":"100"}}`,
		jsSourceNode("otherOut"),
		`{"id":"J2","type":"join","configuration":{"mergeToMap":true,"timeout":1}}`,
		jsSourceNode("end"),
	}, [][3]string{
		{"fork", "C", "Success"}, {"fork", "other", "Success"},
		{"other", "otherOut", "Success"},
		{"otherOut", "J2", "Success"},
		{"J2", "end", "Success"},
	})

	rec := runJoinBranchChain(t, chainId, []byte(dsl), 2*time.Second)

	endAt, ok := rec.elapsed("end")
	assert.True(t, ok, "J2 应在 C 排空后放行，end 应执行")
	assert.True(t, endAt < time.Second, "end 不应等到 J2 超时，实际 %v", endAt)
	merged := parseMergeMap(t, rec.output("J2"))
	assert.True(t, merged["otherOut"] == "otherOut", "J2 合并结果应含 otherOut，实际 %v", merged)
	_, hasC := merged["C"]
	assert.False(t, hasC, "失败的汇合组件不应出现在 J2 合并结果中，实际 %v", merged)
}

// TestJoinNestedFastBranchesNotReleasedEarly 内置 join 两级嵌套、各支路耗时相当：
// 内层 join 刚触发、续流尚在途，外层 join 的另一支路已到，
// 外层 join 不得只合并先到的一支。
// 异步与同步等待两种发送方式各跑一批。
//
//	fork → A → J1 ──┐
//	fork → J1      │  全部即时
//	fork → B ─────→ J2 → end
func TestJoinNestedFastBranchesNotReleasedEarly(t *testing.T) {
	const chainId = "join_nested_fast_test"
	dsl := buildJoinTestDsl(chainId, []string{
		`{"id":"fork","type":"fork"}`,
		jsSourceNode("A"),
		`{"id":"J1","type":"join"}`,
		jsSourceNode("B"),
		`{"id":"J2","type":"join","configuration":{"mergeToMap":true}}`,
		jsSourceNode("end"),
	}, [][3]string{
		{"fork", "A", "Success"}, {"fork", "J1", "Success"}, {"fork", "B", "Success"},
		{"A", "J1", "Success"},
		{"J1", "J2", "Success"}, {"B", "J2", "Success"},
		{"J2", "end", "Success"},
	})
	e, err := New(chainId, []byte(dsl), WithConfig(NewConfig(types.WithDefaultPool())))
	assert.Nil(t, err)
	defer Del(chainId)

	// 单条消息的分支先后由协程池调度决定，靠批量暴露
	const total = 50
	var lost int
	check := func(i int, rec *joinBranchRecorder) {
		merged := parseMergeMap(t, rec.output("J2"))
		_, hasJ1 := merged["J1"]
		_, hasB := merged["B"]
		if !hasJ1 || !hasB {
			lost++
			if lost <= 3 {
				t.Logf("第 %d 条消息 J2 合并结果缺支：%v", i, merged)
			}
		}
	}
	for i := 0; i < total; i++ {
		rec := newJoinBranchRecorder()
		completed := make(chan struct{})
		e.OnMsg(types.NewMsg(0, "T", types.JSON, nil, "{}"),
			types.WithOnNodeCompleted(rec.onComplete),
			types.WithOnRuleChainCompleted(func(types.RuleContext, types.RuleChainRunSnapshot) { close(completed) }))
		select {
		case <-completed:
		case <-time.After(2 * time.Second):
			t.Fatalf("第 %d 条消息未完成", i)
		}
		check(i, rec)
	}

	// 同步等待下单子节点跳转内联执行，续流在途的窗口形态不同
	for i := 0; i < total; i++ {
		rec := newJoinBranchRecorder()
		tail := newJoinCompletionRecorder("end")
		returned := make(chan struct{})
		go func() {
			defer close(returned)
			e.OnMsgAndWait(types.NewMsg(0, "T", types.JSON, nil, "{}"),
				types.WithOnNodeCompleted(rec.onComplete),
				types.WithOnEnd(tail.onEnd))
		}()
		select {
		case <-returned:
		case <-time.After(2 * time.Second):
			t.Fatalf("第 %d 条消息同步等待未返回", i)
		}
		check(i, rec)
		tail.mu.Lock()
		_, tailDone := tail.done["end"]
		tail.mu.Unlock()
		assert.True(t, tailDone, "第 %d 条消息同步等待早于尾部节点返回", i)
	}
	assert.True(t, lost == 0, "%d/%d 条消息 J2 丢失分支", lost, total*2)
}

// TestJoinCustomCollectInSubChain 子链内的自定义汇合组件配合快支路：子链有独立的
// 观察者，规则须同样成立，否则 flow 节点汇总到的子链尾部结果缺支
//
//	flow(join_custom_collect_sub) → out
//	  子链：fork → A → C ──→ M ──┐
//	        fork → C      ↑     │ C 收齐后业务处理 50ms，其余即时
//	        fork → B ──────────→ J2 → tailSub
func TestJoinCustomCollectInSubChain(t *testing.T) {
	_ = Registry.Register(&testCollectNode{})
	sub := buildJoinTestDsl("join_custom_collect_sub", []string{
		`{"id":"fork","type":"fork"}`,
		jsSourceNode("A"),
		`{"id":"C","type":"test/collect","configuration":{"workMs":50}}`,
		jsSourceNode("M"),
		jsSourceNode("B"),
		`{"id":"J2","type":"join","configuration":{"mergeToMap":true}}`,
		`{"id":"tailSub","type":"jsTransform","configuration":{"jsScript":"msg=JSON.stringify(msg); return {'msg':msg,'metadata':metadata,'msgType':msgType,'dataType':dataType};"}}`,
	}, [][3]string{
		{"fork", "A", "Success"}, {"fork", "C", "Success"}, {"fork", "B", "Success"},
		{"A", "C", "Success"},
		{"C", "M", "Success"},
		{"M", "J2", "Success"}, {"B", "J2", "Success"},
		{"J2", "tailSub", "Success"},
	})
	config := NewConfig(types.WithDefaultPool())
	_, err := New("join_custom_collect_sub", []byte(sub), WithConfig(config))
	assert.Nil(t, err)
	defer Del("join_custom_collect_sub")

	dsl := `{"ruleChain":{"id":"join_custom_collect_flow_test"},"metadata":{"nodes":[
	  {"id":"f","type":"flow","configuration":{"extend":false,"targetId":"join_custom_collect_sub"}},
	  {"id":"out","type":"jsTransform","configuration":{"jsScript":"return {'msg':msg,'metadata':metadata,'msgType':msgType,'dataType':dataType};"}}
	],"connections":[{"fromId":"f","toId":"out","type":"Success"}]}}`
	rec := runJoinBranchChain(t, "join_custom_collect_flow_test", []byte(dsl), 2*time.Second)

	var branches []struct {
		Msg struct {
			Data string `json:"data"`
		} `json:"msg"`
	}
	assert.Nil(t, json.Unmarshal([]byte(rec.output("out")), &branches))
	assert.True(t, len(branches) == 1, "flow 输出应只含子链尾部一个分支，实际 %s", rec.output("out"))
	data := ""
	if len(branches) == 1 {
		data = branches[0].Msg.Data
	}
	assert.True(t, strings.Contains(data, `"M":"M"`) && strings.Contains(data, `"B":"B"`),
		"子链 J2 的合并结果须含 M 与 B，实际 %s", data)
}

// TestForLoopBodyCustomCollect 循环体内自定义汇合组件配合快支路：每轮的观察者独立，
// 每轮的合并结果都须集齐
//
//	for(1..3, mode=1) → bodyFork → A → C ──→ J2 → tail
//	                             bodyFork → C  ↑ ↑    C 收齐后业务处理 20ms
//	                             bodyFork → B ──┘      for → out
func TestForLoopBodyCustomCollect(t *testing.T) {
	_ = Registry.Register(&testCollectNode{})
	pass := func(id string) string {
		return fmt.Sprintf(`{"id":%q,"type":"jsTransform","configuration":{"jsScript":"return {'msg':msg,'metadata':metadata,'msgType':msgType,'dataType':dataType};"}}`, id)
	}
	dsl := buildJoinTestDsl("join_loop_custom_collect_test", []string{
		`{"id":"forNode","type":"for","configuration":{"range":"1..3","do":"bodyFork","mode":1}}`,
		`{"id":"bodyFork","type":"fork"}`,
		jsSourceNode("A"),
		`{"id":"C","type":"test/collect","configuration":{"workMs":20}}`,
		jsSourceNode("B"),
		`{"id":"J2","type":"join","configuration":{"mergeToMap":true,"timeout":5}}`,
		pass("tail"),
		pass("out"),
	}, [][3]string{
		{"bodyFork", "A", "Success"}, {"bodyFork", "C", "Success"}, {"bodyFork", "B", "Success"},
		{"A", "C", "Success"},
		{"C", "J2", "Success"}, {"B", "J2", "Success"},
		{"J2", "tail", "Success"},
		{"forNode", "out", "Success"},
	})

	mergedList, _ := runLoopJoinChain(t, "join_loop_custom_collect_test", dsl)
	assert.True(t, len(mergedList) == 3, "三轮迭代应各产出一次合并，实际 %d 次：%v", len(mergedList), mergedList)
	for i, m := range mergedList {
		assert.True(t, m["C"] == "C" && m["B"] == "B", "第 %d 轮合并须集齐 C 与 B，实际 %v", i, m)
	}
}

// TestJoinCustomCollectPanicsAfterCollect 自定义汇合组件收齐后 panic、不再续流：
// 它登记的汇合须随之结清，链完成回调才能触发；异常收尾不得多扣父计数
//
//	fork → A → C ──(panic)    C 单前驱，首条到达即触发，收齐后 panic
//	fork → B(100ms) → end
func TestJoinCustomCollectPanicsAfterCollect(t *testing.T) {
	_ = Registry.Register(&testCollectNode{})
	const chainId = "join_custom_collect_panic_test"
	dsl := buildJoinTestDsl(chainId, []string{
		`{"id":"fork","type":"fork"}`,
		jsSourceNode("A"),
		`{"id":"C","type":"test/collect","configuration":{"panic":true}}`,
		`{"id":"B","type":"delay","configuration":{"delayMs":"100"}}`,
		`{"id":"end","type":"end"}`,
	}, [][3]string{
		{"fork", "A", "Success"}, {"fork", "B", "Success"},
		{"A", "C", "Success"},
		{"B", "end", "Success"},
	})
	e, err := New(chainId, []byte(dsl), WithConfig(NewConfig(types.WithDefaultPool())))
	assert.Nil(t, err)
	defer Del(chainId)

	rec := newJoinCompletionRecorder("end")
	runJoinCompletionChain(t, e, types.NewMsg(0, "T", types.JSON, nil, "{}"), rec, false)
	rec.assertCompletedAfterTails(t)
}

// TestJoinCustomCollectTellsInCallback 自定义汇合组件直接在汇合回调里 tell 下游：
// 单前驱汇合首条到达即触发，同步等待模式下这段续流内联执行、在回调返回前就跑完。
// 汇合的登记须先于触发，回调须在观察者锁外执行，否则结清丢失或重入死锁
//
//	fork → A → C ──→ endC    C 单前驱，回调里直接 tell
//	fork → B(100ms) → endB
func TestJoinCustomCollectTellsInCallback(t *testing.T) {
	_ = Registry.Register(&testCollectNode{})
	const chainId = "join_custom_collect_callback_test"
	dsl := buildJoinTestDsl(chainId, []string{
		`{"id":"fork","type":"fork"}`,
		jsSourceNode("A"),
		`{"id":"C","type":"test/collect","configuration":{"tellInCallback":true}}`,
		`{"id":"endC","type":"end"}`,
		`{"id":"B","type":"delay","configuration":{"delayMs":"100"}}`,
		`{"id":"endB","type":"end"}`,
	}, [][3]string{
		{"fork", "A", "Success"}, {"fork", "B", "Success"},
		{"A", "C", "Success"},
		{"C", "endC", "Success"},
		{"B", "endB", "Success"},
	})
	e, err := New(chainId, []byte(dsl), WithConfig(NewConfig(types.WithDefaultPool())))
	assert.Nil(t, err)
	defer Del(chainId)

	// 不设 OnEnd，尾部的结清同步发生
	for i := 0; i < 20; i++ {
		rec := newJoinBranchRecorder()
		returned := make(chan struct{})
		go func() {
			defer close(returned)
			e.OnMsgAndWait(types.NewMsg(0, "T", types.JSON, nil, "{}"), types.WithOnNodeCompleted(rec.onComplete))
		}()
		select {
		case <-returned:
		case <-time.After(2 * time.Second):
			t.Fatalf("第 %d 条消息同步等待未返回", i)
		}
		_, endC := rec.elapsed("endC")
		_, endB := rec.elapsed("endB")
		assert.True(t, endC && endB, "第 %d 条消息同步等待返回时尾部节点未全部执行：endC=%v endB=%v", i, endC, endB)
	}
}

// TestJoinCustomCollectSilentOnCancel 自定义汇合组件等待前驱期间上下文被取消
// （引擎停机）而直接返回、不 tell：它登记的汇合须随之结清，其余分支排空后
// 链完成回调才能触发
//
//	fork → A(150ms) → C        C 等 A；停机取消上下文后 C 直接返回
//	fork → C
//	fork → B(50ms) → end
func TestJoinCustomCollectSilentOnCancel(t *testing.T) {
	_ = Registry.Register(&testCollectNode{})
	const chainId = "join_custom_collect_cancel_test"
	dsl := buildJoinTestDsl(chainId, []string{
		`{"id":"fork","type":"fork"}`,
		`{"id":"A","type":"delay","configuration":{"delayMs":"150"}}`,
		`{"id":"C","type":"test/collect","configuration":{"silentOnCancel":true}}`,
		`{"id":"B","type":"delay","configuration":{"delayMs":"50"}}`,
		`{"id":"end","type":"end"}`,
	}, [][3]string{
		{"fork", "A", "Success"}, {"fork", "C", "Success"}, {"fork", "B", "Success"},
		{"A", "C", "Success"},
		{"B", "end", "Success"},
	})
	e, err := New(chainId, []byte(dsl), WithConfig(NewConfig(types.WithDefaultPool())))
	assert.Nil(t, err)
	defer Del(chainId)

	completed := make(chan struct{})
	e.OnMsg(types.NewMsg(0, "T", types.JSON, nil, "{}"),
		types.WithOnRuleChainCompleted(func(types.RuleContext, types.RuleChainRunSnapshot) { close(completed) }))

	// 优雅等待 50ms 后强制取消：此刻 C 在等 A
	time.Sleep(30 * time.Millisecond)
	stopCtx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	e.Stop(stopCtx)

	select {
	case <-completed:
	case <-time.After(2 * time.Second):
		t.Fatal("链完成回调未触发")
	}
}

// TestJoinFastBranchesHighVolume 各支路即时的多级 join：汇合触发后立即续流、立即
// 排空，开边与关边高度并发。批量并发下同步等待不得挂死、不得早于尾部节点返回，
// 合并结果不得缺支
//
//	fork → A → J1 ──┐
//	fork → J1       │
//	fork → B → J2 ──┼→ J3 → end
//	fork → J2       │
//	fork → C ───────┘
func TestJoinFastBranchesHighVolume(t *testing.T) {
	const chainId = "join_fast_high_volume_test"
	dsl := buildJoinTestDsl(chainId, []string{
		`{"id":"fork","type":"fork"}`,
		jsSourceNode("A"),
		`{"id":"J1","type":"join"}`,
		jsSourceNode("B"),
		`{"id":"J2","type":"join"}`,
		jsSourceNode("C"),
		`{"id":"J3","type":"join","configuration":{"mergeToMap":true}}`,
		jsSourceNode("end"),
	}, [][3]string{
		{"fork", "A", "Success"}, {"fork", "J1", "Success"},
		{"fork", "B", "Success"}, {"fork", "J2", "Success"},
		{"fork", "C", "Success"},
		{"A", "J1", "Success"}, {"B", "J2", "Success"},
		{"J1", "J3", "Success"}, {"J2", "J3", "Success"}, {"C", "J3", "Success"},
		{"J3", "end", "Success"},
	})
	e, err := New(chainId, []byte(dsl), WithConfig(NewConfig(types.WithDefaultPool())))
	assert.Nil(t, err)
	defer Del(chainId)

	var hangs, early, lost int32
	var wg sync.WaitGroup
	workers := 8
	perWorker := 50
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		go func() {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				rec := newJoinCompletionRecorder("end")
				outs := newJoinBranchRecorder()
				returned := make(chan struct{})
				go func() {
					defer close(returned)
					e.OnMsgAndWait(types.NewMsg(0, "T", types.JSON, nil, "{}"),
						types.WithOnEnd(rec.onEnd),
						types.WithOnNodeCompleted(outs.onComplete))
				}()
				select {
				case <-returned:
					rec.mu.Lock()
					done := len(rec.done)
					rec.mu.Unlock()
					if done == 0 {
						atomic.AddInt32(&early, 1)
					}
					var merged map[string]interface{}
					if json.Unmarshal([]byte(outs.output("J3")), &merged) != nil {
						atomic.AddInt32(&lost, 1)
					} else {
						if _, ok := merged["J1"]; !ok {
							atomic.AddInt32(&lost, 1)
						}
						if _, ok := merged["J2"]; !ok {
							atomic.AddInt32(&lost, 1)
						}
						if merged["C"] != "C" {
							atomic.AddInt32(&lost, 1)
						}
					}
				case <-time.After(5 * time.Second):
					atomic.AddInt32(&hangs, 1)
					return
				}
			}
		}()
	}
	wg.Wait()
	assert.True(t, atomic.LoadInt32(&hangs) == 0, "同步等待挂死 %d 次", atomic.LoadInt32(&hangs))
	assert.True(t, atomic.LoadInt32(&early) == 0, "同步等待早于尾部节点返回 %d 次", atomic.LoadInt32(&early))
	assert.True(t, atomic.LoadInt32(&lost) == 0, "J3 合并结果缺支 %d 次", atomic.LoadInt32(&lost))
}

// testTellThenPanic 续流已发出后 panic 的普通节点
type testTellThenPanic struct{}

func (*testTellThenPanic) Type() string                                 { return "test/tell-then-panic" }
func (*testTellThenPanic) New() types.Node                              { return &testTellThenPanic{} }
func (*testTellThenPanic) Init(types.Config, types.Configuration) error { return nil }
func (*testTellThenPanic) Destroy()                                     {}

func (*testTellThenPanic) OnMsg(ctx types.RuleContext, msg types.RuleMsg) {
	ctx.TellSuccess(msg)
	panic("panicked after tell")
}

// TestNodePanicsAfterTellNoEarlyCompletion 节点把续流发出去之后 panic：
// 在途子节点尚未跑完，异常收尾不得把本条边多结清一次，链完成回调须等慢尾部
//
//	fork → P(tell 后 panic) ──→ slow(300ms)   P 派发后立即 panic
//	fork → B(50ms) ──→ bTail
func TestNodePanicsAfterTellNoEarlyCompletion(t *testing.T) {
	_ = Registry.Register(&testTellThenPanic{})
	const chainId = "panic_after_tell_test"
	dsl := buildJoinTestDsl(chainId, []string{
		`{"id":"fork","type":"fork"}`,
		`{"id":"P","type":"test/tell-then-panic"}`,
		jsSourceNode("slow"),
		`{"id":"B","type":"delay","configuration":{"delayMs":"50"}}`,
		jsSourceNode("bTail"),
	}, [][3]string{
		{"fork", "P", "Success"}, {"fork", "B", "Success"},
		{"P", "slow", "Success"},
		{"B", "bTail", "Success"},
	})
	e, err := New(chainId, []byte(dsl), WithConfig(NewConfig(types.WithDefaultPool())))
	assert.Nil(t, err)
	defer Del(chainId)

	rec := newJoinCompletionRecorder("slow", "bTail")
	runJoinCompletionChain(t, e, types.NewMsg(0, "T", types.JSON, nil, "{}"), rec, false)
	rec.assertCompletedAfterTails(t)
}

// TestJoinCollectCallbackPanicNoHang 汇合回调 panic：多前驱汇合的回调在后到的
// 前驱上下文上执行，panic 落不到 owner 头上，owner 刚被触发打开的边必须就地收尾，
// 否则祖先计数永不归零，链完成回调永远不触发
//
//	fork → A ──→ C        C 两前驱，汇合回调直接 panic 后 OnMsg 返回
//	fork → C        ↑
//	fork → B(50ms) ──→ end
func TestJoinCollectCallbackPanicNoHang(t *testing.T) {
	_ = Registry.Register(&testCollectNode{})
	const chainId = "collect_callback_panic_test"
	dsl := buildJoinTestDsl(chainId, []string{
		`{"id":"fork","type":"fork"}`,
		jsSourceNode("A"),
		`{"id":"C","type":"test/collect","configuration":{"panicInCallback":true}}`,
		`{"id":"B","type":"delay","configuration":{"delayMs":"50"}}`,
		`{"id":"end","type":"end"}`,
	}, [][3]string{
		{"fork", "A", "Success"}, {"fork", "C", "Success"}, {"fork", "B", "Success"},
		{"A", "C", "Success"},
		{"B", "end", "Success"},
	})
	e, err := New(chainId, []byte(dsl), WithConfig(NewConfig(types.WithDefaultPool())))
	assert.Nil(t, err)
	defer Del(chainId)

	rec := newJoinCompletionRecorder("end")
	runJoinCompletionChain(t, e, types.NewMsg(0, "T", types.JSON, nil, "{}"), rec, false)
	rec.assertCompletedAfterTails(t)
}
