package flow

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rulego/rulego/api/types"
	"github.com/rulego/rulego/test"
)

type sharedTestInvocation struct {
	ctx types.RuleContext
	msg types.RuleMsg
}
type sharedTestCaller struct {
	types.RuleContext
	invocations chan sharedTestInvocation
	node        string
}

func (c *sharedTestCaller) GetSelfId() string { return c.node }
func (c *sharedTestCaller) TellFlow(_ string, msg types.RuleMsg, opts ...types.RuleContextOption) {
	child := &sharedTestChild{RuleContext: test.NewRuleContext(types.NewConfig(), nil)}
	for _, opt := range opts {
		opt(child)
	}
	c.invocations <- sharedTestInvocation{child, msg}
}
func sharedTestNode(t *testing.T, extend bool, timeout int) *ChainNode {
	t.Helper()
	n := &ChainNode{}
	err := n.Init(types.NewConfig(), types.Configuration{
		"targetId": "child", "sharedKey": "${metadata.key}", "extend": extend, "sharedTimeoutMs": timeout,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(n.Destroy)
	return n
}
func sharedTestSubscribe(n *ChainNode, calls chan sharedTestInvocation, key string, node string) (context.CancelFunc, <-chan sharedFlowResult) {
	c, cancel := context.WithCancel(context.Background())
	results := make(chan sharedFlowResult, 2)
	base := test.NewRuleContext(types.NewConfig(), func(msg types.RuleMsg, relation string, err error) { results <- sharedFlowResult{msg, relation, err} })
	base.SetContext(c)
	msg := types.NewMsg(0, "TEST", types.TEXT, types.BuildMetadata(map[string]string{"key": key}), "input")
	n.OnMsg(&sharedTestCaller{base, calls, node}, msg)
	return cancel, results
}
func sharedTestReceive(t *testing.T, results <-chan sharedFlowResult) sharedFlowResult {
	t.Helper()
	select {
	case result := <-results:
		return result
	case <-time.After(time.Second):
		t.Fatal("subscriber did not terminalize")
		return sharedFlowResult{}
	}
}
func sharedTestCall(t *testing.T, calls <-chan sharedTestInvocation) sharedTestInvocation {
	t.Helper()
	select {
	case call := <-calls:
		return call
	case <-time.After(time.Second):
		t.Fatal("child not invoked")
		return sharedTestInvocation{}
	}
}
func sharedTestEnd(call sharedTestInvocation, data string, err error, relation string, complete bool) {
	msg := call.msg.Copy()
	msg.SetData(data)
	call.ctx.GetEndFunc()(call.ctx, msg, err, relation)
	if complete {
		// The test context has no getter for this public callback. Capture the
		// completion independently below via its setter adapter.
		call.ctx.(*sharedTestChild).completed()
	}
}

// Capture exactly the public WithOnAllNodeCompleted callback without depending
// on engine internals or its scheduling behavior.
type sharedTestChild struct {
	types.RuleContext
	completed func()
}

func (c *sharedTestChild) SetOnAllNodeCompleted(f func()) { c.completed = f }

func TestSharedFlowConcurrentPendingOnly(t *testing.T) {
	n := sharedTestNode(t, true, 60000)
	calls := make(chan sharedTestInvocation, 32)
	results := make([]<-chan sharedFlowResult, 16)
	var wg sync.WaitGroup
	for i := range results {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			cancel, r := sharedTestSubscribe(n, calls, "same", "node")
			t.Cleanup(cancel)
			results[i] = r
		}(i)
	}
	wg.Wait()
	call := sharedTestCall(t, calls)
	if len(calls) != 0 {
		t.Fatal("equivalent pending work executed more than once")
	}
	sharedTestEnd(call, "ready", nil, types.Success, true)
	var outputs []types.RuleMsg
	for _, r := range results {
		result := sharedTestReceive(t, r)
		if result.err != nil || result.msg.GetData() != "ready" {
			t.Fatalf("bad shared output: %+v", result)
		}
		outputs = append(outputs, result.msg)
		select {
		case <-r:
			t.Fatal("subscriber received duplicate terminal")
		default:
		}
	}
	// Mutating one subscriber's metadata cannot change another's copy.
	outputs[0].Metadata.PutValue("private", "changed")
	if outputs[1].Metadata.GetValue("private") != "" {
		t.Fatal("metadata shared between subscribers")
	}
	cancel, r := sharedTestSubscribe(n, calls, "same", "node")
	defer cancel()
	second := sharedTestCall(t, calls)
	sharedTestEnd(second, "fresh", nil, types.Success, true)
	result := sharedTestReceive(t, r)
	if result.msg.GetData() != "fresh" {
		t.Fatal("persisted a result after terminal")
	}
}

func TestSharedFlowCallerCancellation(t *testing.T) {
	n := sharedTestNode(t, true, 60000)
	calls := make(chan sharedTestInvocation, 4)
	firstCancel, first := sharedTestSubscribe(n, calls, "same", "node")
	call := sharedTestCall(t, calls)
	waiterCancel, waiter := sharedTestSubscribe(n, calls, "same", "node")
	lastCancel, last := sharedTestSubscribe(n, calls, "same", "node")
	defer lastCancel()
	firstCancel()
	waiterCancel()
	if !errors.Is(sharedTestReceive(t, first).err, context.Canceled) || !errors.Is(sharedTestReceive(t, waiter).err, context.Canceled) {
		t.Fatal("canceled callers did not fail")
	}
	if call.ctx.GetContext().Err() != nil {
		t.Fatal("first/waiter cancellation stopped remaining work")
	}
	sharedTestEnd(call, "survived", nil, types.Success, true)
	result := sharedTestReceive(t, last)
	if result.msg.GetData() != "survived" {
		t.Fatal("remaining subscriber did not succeed")
	}
}

func TestSharedFlowAllCancelAndOldGeneration(t *testing.T) {
	n := sharedTestNode(t, true, 60000)
	calls := make(chan sharedTestInvocation, 4)
	cancel, r := sharedTestSubscribe(n, calls, "same", "node")
	old := sharedTestCall(t, calls)
	cancel()
	sharedTestReceive(t, r)
	select {
	case <-old.ctx.GetContext().Done():
	case <-time.After(time.Second):
		t.Fatal("owner was not canceled")
	}
	n.sharedMu.Lock()
	pending := len(n.sharedPending)
	n.sharedMu.Unlock()
	if pending != 0 {
		t.Fatal("canceled pending entry remained")
	}
	cancel2, r2 := sharedTestSubscribe(n, calls, "same", "node")
	defer cancel2()
	fresh := sharedTestCall(t, calls)
	sharedTestEnd(old, "stale", nil, types.Success, true)
	select {
	case <-r2:
		t.Fatal("old callback resolved new generation")
	default:
	}
	sharedTestEnd(fresh, "new", nil, types.Success, true)
	result := sharedTestReceive(t, r2)
	if result.msg.GetData() != "new" {
		t.Fatal("new generation result lost")
	}
}

func TestSharedFlowFailureAndCleanup(t *testing.T) {
	n := sharedTestNode(t, true, 60000)
	calls := make(chan sharedTestInvocation, 4)
	c1, r1 := sharedTestSubscribe(n, calls, "same", "node")
	defer c1()
	call := sharedTestCall(t, calls)
	c2, r2 := sharedTestSubscribe(n, calls, "same", "node")
	defer c2()
	want := errors.New("child refused")
	sharedTestEnd(call, "failed", want, types.Failure, false)
	if !errors.Is(sharedTestReceive(t, r1).err, want) || !errors.Is(sharedTestReceive(t, r2).err, want) {
		t.Fatal("failure not broadcast immediately")
	}
	c3, r3 := sharedTestSubscribe(n, calls, "same", "node")
	defer c3()
	next := sharedTestCall(t, calls)
	n.Destroy()
	if sharedTestReceive(t, r3).err == nil || next.ctx.GetContext().Err() == nil {
		t.Fatal("shutdown did not cancel work")
	}
	c4, r4 := sharedTestSubscribe(n, calls, "different", "node")
	defer c4()
	if sharedTestReceive(t, r4).err == nil {
		t.Fatal("destroyed node accepted work")
	}
}

func TestSharedFlowLimits(t *testing.T) {
	t.Run("subscribers", func(t *testing.T) {
		n := sharedTestNode(t, true, 60000)
		calls := make(chan sharedTestInvocation, 40)
		for i := 0; i < 32; i++ {
			cancel, _ := sharedTestSubscribe(n, calls, "same", "node")
			t.Cleanup(cancel)
		}
		cancel, r := sharedTestSubscribe(n, calls, "same", "node")
		defer cancel()
		if result := sharedTestReceive(t, r); result.err == nil || !strings.Contains(result.err.Error(), "subscriber limit") {
			t.Fatal("33rd subscriber accepted")
		}
	})
	t.Run("works and namespaces", func(t *testing.T) {
		n := sharedTestNode(t, true, 60000)
		calls := make(chan sharedTestInvocation, 20)
		for i := 0; i < 16; i++ {
			cancel, _ := sharedTestSubscribe(n, calls, "same", strings.Repeat("n", i+1))
			t.Cleanup(cancel)
		}
		if len(calls) != 16 {
			t.Fatal("different node namespace coalesced")
		}
		cancel, r := sharedTestSubscribe(n, calls, "different", "node")
		defer cancel()
		if result := sharedTestReceive(t, r); result.err == nil || !strings.Contains(result.err.Error(), "work limit") {
			t.Fatal("17th work accepted")
		}
	})
	t.Run("output", func(t *testing.T) {
		n := sharedTestNode(t, true, 60000)
		calls := make(chan sharedTestInvocation, 1)
		cancel, r := sharedTestSubscribe(n, calls, "same", "node")
		defer cancel()
		call := sharedTestCall(t, calls)
		sharedTestEnd(call, strings.Repeat("x", 1<<20), nil, types.Success, true)
		if sharedTestReceive(t, r).err == nil {
			t.Fatal("oversize output accepted")
		}
	})
	t.Run("deadline", func(t *testing.T) {
		n := sharedTestNode(t, true, 20)
		calls := make(chan sharedTestInvocation, 1)
		cancel, r := sharedTestSubscribe(n, calls, "same", "node")
		defer cancel()
		call := sharedTestCall(t, calls)
		if !errors.Is(sharedTestReceive(t, r).err, context.DeadlineExceeded) || call.ctx.GetContext().Err() == nil {
			t.Fatal("owner deadline not enforced")
		}
	})
}

func TestSharedFlowMergedAndSingleOutput(t *testing.T) {
	for _, extend := range []bool{true, false} {
		n := sharedTestNode(t, extend, 60000)
		calls := make(chan sharedTestInvocation, 1)
		cancel, r := sharedTestSubscribe(n, calls, "same", "node")
		defer cancel()
		call := sharedTestCall(t, calls)
		sharedTestEnd(call, "one", nil, types.Success, false)
		sharedTestEnd(call, "two", nil, types.True, true)
		result := sharedTestReceive(t, r)
		if extend {
			if result.err == nil {
				t.Fatal("multiple direct outputs accepted")
			}
		} else if result.err != nil || !strings.Contains(result.msg.GetData(), "one") || !strings.Contains(result.msg.GetData(), "two") {
			t.Fatalf("merge failed: %+v", result)
		}
	}
}

func TestSharedFlowConfiguration(t *testing.T) {
	for _, configuration := range []types.Configuration{
		{"sharedKey": "  "}, {"sharedKey": "x", "sharedTimeoutMs": -1}, {"sharedKey": "x", "sharedTimeoutMs": 60001},
	} {
		n := &ChainNode{}
		if n.Init(types.NewConfig(), configuration) == nil {
			t.Fatalf("invalid config accepted: %+v", configuration)
		}
	}
}

func TestSharedFlowOpaqueKeyIsolation(t *testing.T) {
	n := sharedTestNode(t, true, 60000)
	calls := make(chan sharedTestInvocation, 4)
	for _, key := range []string{"profile-a/member-0/access-a", "profile-b/member-0/access-a", "profile-a/member-1/access-a", "profile-a/member-0/access-b"} {
		cancel, _ := sharedTestSubscribe(n, calls, key, "same-node")
		t.Cleanup(cancel)
	}
	if len(calls) != 4 {
		t.Fatal("unequal opaque keys coalesced")
	}
}

func TestSharedFlowNoOutputOrNamelessFailure(t *testing.T) {
	for _, noOutput := range []bool{true, false} {
		n := sharedTestNode(t, true, 60000)
		calls := make(chan sharedTestInvocation, 1)
		cancel, results := sharedTestSubscribe(n, calls, "same", "node")
		defer cancel()
		call := sharedTestCall(t, calls)
		if noOutput {
			call.ctx.(*sharedTestChild).completed()
		} else {
			sharedTestEnd(call, "failed", nil, types.Failure, true)
		}
		if sharedTestReceive(t, results).err == nil {
			t.Fatal("undefined terminal was successful")
		}
	}
}

func TestSharedFlowPreservesValuesAndDeadline(t *testing.T) {
	n := sharedTestNode(t, true, 60000)
	calls := make(chan sharedTestInvocation, 1)
	key := struct{}{}
	parent, cancel := context.WithTimeout(context.WithValue(context.Background(), key, "scope"), time.Minute)
	defer cancel()
	base := test.NewRuleContext(types.NewConfig(), func(types.RuleMsg, string, error) {})
	base.SetContext(parent)
	n.OnMsg(&sharedTestCaller{base, calls, "node"}, types.NewMsg(0, "TEST", types.TEXT, types.BuildMetadata(map[string]string{"key": "same"}), "input"))
	call := sharedTestCall(t, calls)
	deadline, _ := call.ctx.GetContext().Deadline()
	if call.ctx.GetContext().Value(key) != "scope" {
		t.Fatal("owner lost context values")
	}
	cancel2, _ := sharedTestSubscribe(n, calls, "same", "node")
	defer cancel2()
	unchanged, _ := call.ctx.GetContext().Deadline()
	if deadline != unchanged {
		t.Fatal("subscriber renewed owner deadline")
	}
}
