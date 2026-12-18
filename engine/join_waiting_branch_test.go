package engine

import (
	"testing"
	"time"

	"github.com/rulego/rulego/api/types"
	"github.com/rulego/rulego/test/assert"
)

// testSuspendNode 以 DoOnEnd(msg, nil, "") 挂起，续流由另一次执行完成
type testSuspendNode struct{}

func (n *testSuspendNode) Type() string                                     { return "test/suspend" }
func (n *testSuspendNode) New() types.Node                                  { return &testSuspendNode{} }
func (n *testSuspendNode) Init(_ types.Config, _ types.Configuration) error { return nil }
func (n *testSuspendNode) OnMsg(ctx types.RuleContext, msg types.RuleMsg) {
	ctx.DoOnEnd(msg, nil, "")
}
func (n *testSuspendNode) Destroy() {}

// testSuspendTypedNode 同上，以 DoOnEnd(msg, nil, types.Suspend) 挂起
type testSuspendTypedNode struct{}

func (n *testSuspendTypedNode) Type() string                                     { return "test/suspendTyped" }
func (n *testSuspendTypedNode) New() types.Node                                  { return &testSuspendTypedNode{} }
func (n *testSuspendTypedNode) Init(_ types.Config, _ types.Configuration) error { return nil }
func (n *testSuspendTypedNode) OnMsg(ctx types.RuleContext, msg types.RuleMsg) {
	ctx.DoOnEnd(msg, nil, types.Suspend)
}
func (n *testSuspendTypedNode) Destroy() {}

// testSuspendResumeNode 挂起后延迟 ResumeMs 在同一轮执行里续流
type testSuspendResumeNode struct {
	ResumeMs int `json:"resumeMs"`
	resumed  bool
}

func (n *testSuspendResumeNode) Type() string                                     { return "test/suspendResume" }
func (n *testSuspendResumeNode) New() types.Node                                  { return &testSuspendResumeNode{} }
func (n *testSuspendResumeNode) Init(_ types.Config, _ types.Configuration) error { return nil }
func (n *testSuspendResumeNode) OnMsg(ctx types.RuleContext, msg types.RuleMsg) {
	if n.resumed {
		ctx.TellSuccess(msg)
		return
	}
	n.resumed = true
	ctx.DoOnEnd(msg, nil, types.Suspend)
	ctx.TellSelf(msg, int64(n.ResumeMs))
}
func (n *testSuspendResumeNode) Destroy() {}

func runSuspendedJoinChain(t *testing.T, chainId string, nodes []string, conns [][3]string) (*joinBranchRecorder, *RuleEngine) {
	t.Helper()
	_ = Registry.Register(&testSuspendNode{})
	_ = Registry.Register(&testSuspendTypedNode{})
	_ = Registry.Register(&testSuspendResumeNode{})
	rec := newJoinBranchRecorder()
	ruleEngine, err := New(chainId, []byte(buildJoinTestDsl(chainId, nodes, conns)),
		WithConfig(NewConfig(types.WithDefaultPool())))
	assert.Nil(t, err)
	ruleEngine.OnMsg(types.NewMsg(0, "TEST_MSG_TYPE", types.JSON, nil, `{"temperature":60}`),
		types.WithOnNodeCompleted(rec.onComplete))
	return rec, ruleEngine.(*RuleEngine)
}

// TestJoinWaitsSuspendedPredecessor 挂起的前驱不算"条件分支未执行"：
//
//	fork → S(挂起) ──┐
//	fork → B ────────→ J(timeout=1) → end
//
// B 送达后 fork 随 S 挂起而排空，但 S 的分支并未完成，J 不得放行
func TestJoinWaitsSuspendedPredecessor(t *testing.T) {
	const chainId = "join_suspended_pred_test"
	rec, eng := runSuspendedJoinChain(t, chainId, []string{
		`{"id":"fork","type":"fork"}`,
		`{"id":"S","type":"test/suspend"}`,
		jsSourceNode("B"),
		`{"id":"J","type":"join","configuration":{"mergeToMap":true,"timeout":1}}`,
		jsSourceNode("end"),
	}, [][3]string{
		{"fork", "S", "Success"}, {"fork", "B", "Success"},
		{"S", "J", "Success"}, {"B", "J", "Success"},
		{"J", "end", "Success"},
	})
	defer Del(chainId)
	time.Sleep(2 * time.Second)

	_, ran := rec.elapsed("B")
	assert.True(t, ran, "B 应已送达 join")
	_, ok := rec.elapsed("end")
	assert.False(t, ok, "挂起分支未完成，join 不得放行")
	assert.True(t, eng.GetActiveOperations() == 0, "join 超时结束后本次执行应无在途消息，实际 %d", eng.GetActiveOperations())
}

// TestJoinWaitsSuspendedAncestor 挂起节点的下游前驱尚未派发，同样不能放行（显式
// types.Suspend 挂起）：
//
//	fork → S(挂起) → A ──┐
//	fork → B ────────────→ J(timeout=1) → end
//
// A 从未派发，只看前驱自身会把它当作条件分支未执行
func TestJoinWaitsSuspendedAncestor(t *testing.T) {
	const chainId = "join_suspended_ancestor_test"
	rec, _ := runSuspendedJoinChain(t, chainId, []string{
		`{"id":"fork","type":"fork"}`,
		`{"id":"S","type":"test/suspendTyped"}`,
		jsSourceNode("A"),
		jsSourceNode("B"),
		`{"id":"J","type":"join","configuration":{"mergeToMap":true,"timeout":1}}`,
		jsSourceNode("end"),
	}, [][3]string{
		{"fork", "S", "Success"}, {"fork", "B", "Success"},
		{"S", "A", "Success"},
		{"A", "J", "Success"}, {"B", "J", "Success"},
		{"J", "end", "Success"},
	})
	defer Del(chainId)
	time.Sleep(2 * time.Second)

	_, ran := rec.elapsed("B")
	assert.True(t, ran, "B 应已送达 join")
	_, ok := rec.elapsed("end")
	assert.False(t, ok, "挂起节点下游的前驱未送达，join 不得放行")
}

// TestJoinRestoreRunWaitsSuspendedNode 多节点恢复执行：恢复父节点随恢复节点排空
// 被标记完成，其中挂起的恢复节点不得被当作未执行而让下游 join 放行
//
//	fork → [A, S(挂起)] → J(timeout=1) → end，从 A、S 恢复执行
func TestJoinRestoreRunWaitsSuspendedNode(t *testing.T) {
	const chainId = "join_restore_suspended_test"
	_ = Registry.Register(&testSuspendTypedNode{})
	rec := newJoinBranchRecorder()
	ruleEngine, err := New(chainId, []byte(buildJoinTestDsl(chainId, []string{
		`{"id":"fork","type":"fork"}`,
		jsSourceNode("A"),
		`{"id":"S","type":"test/suspendTyped"}`,
		`{"id":"J","type":"join","configuration":{"mergeToMap":true,"timeout":1}}`,
		jsSourceNode("end"),
	}, [][3]string{
		{"fork", "A", "Success"}, {"fork", "S", "Success"},
		{"A", "J", "Success"}, {"S", "J", "Success"},
		{"J", "end", "Success"},
	})), WithConfig(NewConfig(types.WithDefaultPool())))
	assert.Nil(t, err)
	eng := ruleEngine.(*RuleEngine)
	defer Del(chainId)
	ruleEngine.OnMsg(types.NewMsg(0, "TEST_MSG_TYPE", types.JSON, nil, `{"temperature":60}`),
		types.WithRestoreNodes(types.ExecuteNode("A"), types.ExecuteNode("S")),
		types.WithOnNodeCompleted(rec.onComplete))
	time.Sleep(2 * time.Second)

	_, ran := rec.elapsed("A")
	assert.True(t, ran, "恢复节点 A 应已送达 join")
	_, ok := rec.elapsed("end")
	assert.False(t, ok, "恢复执行里挂起的恢复节点未完成，join 不得放行")
	assert.True(t, eng.GetActiveOperations() == 0,
		"join 超时结束后本次执行应无在途消息，实际 %d", eng.GetActiveOperations())
}

// TestJoinIgnoresSuspendedBypassBranch 不连入 join 的挂起分支不参与等待：
//
//	fork → S(挂起) → X（旁路，不连入 J）
//	fork → B ───────────────────────── J(timeout=3) → end
func TestJoinIgnoresSuspendedBypassBranch(t *testing.T) {
	const chainId = "join_suspended_bypass_test"
	rec, _ := runSuspendedJoinChain(t, chainId, []string{
		`{"id":"fork","type":"fork"}`,
		`{"id":"S","type":"test/suspend"}`,
		jsSourceNode("X"),
		jsSourceNode("B"),
		`{"id":"J","type":"join","configuration":{"mergeToMap":true,"timeout":3}}`,
		jsSourceNode("end"),
	}, [][3]string{
		{"fork", "S", "Success"}, {"fork", "B", "Success"},
		{"S", "X", "Success"},
		{"B", "J", "Success"},
		{"J", "end", "Success"},
	})
	defer Del(chainId)
	time.Sleep(time.Second)

	merged := parseMergeMap(t, rec.output("J"))
	_, hasB := merged["B"]
	assert.True(t, hasB, "J 应收齐 B 并放行，实际 %v", merged)
	_, ok := rec.elapsed("end")
	assert.True(t, ok, "J 下游应执行")
}

// TestJoinFiresAfterSuspendedPredecessorDelivers 挂起的前驱在同一轮执行里续流送达后
// 正常放行，合并结果齐全：
//
//	fork → S(挂起，300ms 后续流) → SOut ──┐
//	fork → B ──────────────────────────→ J(timeout=3) → end
func TestJoinFiresAfterSuspendedPredecessorDelivers(t *testing.T) {
	const chainId = "join_suspended_resume_test"
	rec, eng := runSuspendedJoinChain(t, chainId, []string{
		`{"id":"fork","type":"fork"}`,
		`{"id":"S","type":"test/suspendResume","configuration":{"resumeMs":300}}`,
		jsSourceNode("SOut"),
		jsSourceNode("B"),
		`{"id":"J","type":"join","configuration":{"mergeToMap":true,"timeout":3}}`,
		jsSourceNode("end"),
	}, [][3]string{
		{"fork", "S", "Success"}, {"fork", "B", "Success"},
		{"S", "SOut", "Success"},
		{"SOut", "J", "Success"}, {"B", "J", "Success"},
		{"J", "end", "Success"},
	})
	defer Del(chainId)
	time.Sleep(2 * time.Second)

	merged := parseMergeMap(t, rec.output("J"))
	assert.True(t, merged["SOut"] == "SOut", "前驱续流送达后合并结果应含 SOut，实际 %v", merged)
	assert.True(t, merged["B"] == "B", "合并结果应含 B，实际 %v", merged)
	_, ok := rec.elapsed("end")
	assert.True(t, ok, "前驱到齐后 join 应放行")
	assert.True(t, eng.GetActiveOperations() == 0, "执行结束后应无在途消息，实际 %d", eng.GetActiveOperations())
}

// TestJoinWaitsSuspendedBranchContinuation 挂起节点同一轮续流后，续流仍在途时 join
// 不得按排空兜底放行：续流不占祖先计数，只靠停住标记挡住
//
//	fork → S(挂起，300ms 后续流) → D(400ms) → Slow ──┐
//	fork → B ────────────────────────────────────────→ J(timeout=3) → end
func TestJoinWaitsSuspendedBranchContinuation(t *testing.T) {
	const chainId = "join_suspended_continuation_test"
	rec, eng := runSuspendedJoinChain(t, chainId, []string{
		`{"id":"fork","type":"fork"}`,
		`{"id":"S","type":"test/suspendResume","configuration":{"resumeMs":300}}`,
		`{"id":"D","type":"delay","configuration":{"delayMs":"400"}}`,
		jsSourceNode("Slow"),
		jsSourceNode("B"),
		`{"id":"J","type":"join","configuration":{"mergeToMap":true,"timeout":3}}`,
		jsSourceNode("end"),
	}, [][3]string{
		{"fork", "S", "Success"}, {"fork", "B", "Success"},
		{"S", "D", "Success"}, {"D", "Slow", "Success"},
		{"Slow", "J", "Success"}, {"B", "J", "Success"},
		{"J", "end", "Success"},
	})
	defer Del(chainId)
	time.Sleep(2 * time.Second)

	merged := parseMergeMap(t, rec.output("J"))
	assert.True(t, merged["Slow"] == "Slow", "续流到齐后合并结果应含 Slow，实际 %v", merged)
	assert.True(t, merged["B"] == "B", "合并结果应含 B，实际 %v", merged)
	atJoin, ok := rec.elapsed("end")
	assert.True(t, ok, "续流到齐后 join 应放行")
	if tSlow, ran := rec.elapsed("Slow"); ran {
		assert.True(t, atJoin >= tSlow, "join 不得早于 Slow 完成放行")
	}
	assert.True(t, eng.GetActiveOperations() == 0, "执行结束后应无在途消息，实际 %d", eng.GetActiveOperations())
}
