package flow

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/rulego/rulego/api/types"
	"github.com/rulego/rulego/test"
)

func sharedCallerSubscribe(n *ChainNode, calls chan sharedTestInvocation, metadata map[string]string) (context.CancelFunc, <-chan sharedFlowResult, types.RuleMsg) {
	caller, cancel := context.WithCancel(context.Background())
	results := make(chan sharedFlowResult, 2)
	ctx := test.NewRuleContext(types.NewConfig(), func(msg types.RuleMsg, relation string, err error) { results <- sharedFlowResult{msg, relation, err} })
	ctx.SetContext(caller)
	msg := types.NewMsg(0, "TEST", types.TEXT, types.BuildMetadata(metadata), "input")
	n.OnMsg(&sharedTestCaller{ctx, calls, "node"}, msg)
	return cancel, results, msg
}

func TestSharedFlowCallerMetadata(t *testing.T) {
	for _, extend := range []bool{true, false} {
		for _, failure := range []bool{false, true} {
			n := &ChainNode{}
			if err := n.Init(types.NewConfig(), types.Configuration{
				"targetId": "child", "sharedKey": "${metadata.key}", "extend": extend,
				"sharedCallerMetadata": []string{"publicOrigin", "callerField"},
			}); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(n.Destroy)
			calls := make(chan sharedTestInvocation, 4)
			cancelA, resultA, inputA := sharedCallerSubscribe(n, calls, map[string]string{"key": "same", "publicOrigin": "https://a.example", "callerField": "a", "source": "old-a"})
			defer cancelA()
			call := sharedTestCall(t, calls)
			cancelB, resultB, _ := sharedCallerSubscribe(n, calls, map[string]string{"key": "same", "publicOrigin": "https://b.example", "callerField": "b", "source": "old-b"})
			defer cancelB()
			cancelAbsent, resultAbsent, _ := sharedCallerSubscribe(n, calls, map[string]string{"key": "same"})
			defer cancelAbsent()
			cancelEmpty, resultEmpty, _ := sharedCallerSubscribe(n, calls, map[string]string{"key": "same", "publicOrigin": "", "callerField": ""})
			defer cancelEmpty()
			if len(calls) != 0 {
				t.Fatal("presentation differences multiplied child work")
			}
			// Restore the subscription-time snapshot, not a later view of caller input.
			inputA.Metadata.PutValue("publicOrigin", "https://mutated.example")
			output := call.msg.Copy()
			output.SetData("shared-output")
			output.Metadata.PutValue("publicOrigin", "https://child.example")
			output.Metadata.PutValue("callerField", "child")
			output.Metadata.PutValue("source", "fresh-source")
			output.Metadata.PutValue("revision", "fresh-revision")
			var childErr error
			relation := types.Success
			if failure {
				childErr = errors.New("child refused")
				relation = types.Failure
			}
			call.ctx.GetEndFunc()(call.ctx, output, childErr, relation)
			call.ctx.(*sharedTestChild).completed()
			for _, tc := range []struct {
				result        <-chan sharedFlowResult
				origin, field string
				present       bool
			}{
				{resultA, "https://a.example", "a", true}, {resultB, "https://b.example", "b", true},
				{resultAbsent, "", "", false}, {resultEmpty, "", "", true},
			} {
				r := sharedTestReceive(t, tc.result)
				if r.relation != relation || !errors.Is(r.err, childErr) {
					t.Fatalf("changed child terminal: %+v", r)
				}
				if r.msg.Metadata.GetValue("publicOrigin") != tc.origin || r.msg.Metadata.Has("publicOrigin") != tc.present || r.msg.Metadata.GetValue("callerField") != tc.field || r.msg.Metadata.Has("callerField") != tc.present {
					t.Fatalf("caller metadata leaked: %+v", r.msg.Metadata.Values())
				}
				if r.msg.Metadata.GetValue("source") != "fresh-source" || r.msg.Metadata.GetValue("revision") != "fresh-revision" {
					t.Fatal("unlisted derived metadata overwritten by caller input")
				}
			}
		}
	}
}

func TestSharedFlowCallerMetadataDefaultAndNonShared(t *testing.T) {
	for _, shared := range []bool{true, false} {
		n := &ChainNode{}
		configuration := types.Configuration{"targetId": "child", "extend": true}
		if shared {
			configuration["sharedKey"] = "same"
		} else {
			configuration["sharedCallerMetadata"] = []string{"publicOrigin"}
		}
		if err := n.Init(types.NewConfig(), configuration); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(n.Destroy)
		calls := make(chan sharedTestInvocation, 2)
		cancelA, resultA, _ := sharedCallerSubscribe(n, calls, map[string]string{"publicOrigin": "a"})
		defer cancelA()
		first := sharedTestCall(t, calls)
		cancelB, resultB, _ := sharedCallerSubscribe(n, calls, map[string]string{"publicOrigin": "b"})
		defer cancelB()
		invocations := []sharedTestInvocation{first}
		if !shared {
			invocations = append(invocations, sharedTestCall(t, calls))
		} else if len(calls) != 0 {
			t.Fatal("default shared work multiplied")
		}
		for _, call := range invocations {
			output := call.msg.Copy()
			output.Metadata.PutValue("publicOrigin", "child")
			call.ctx.GetEndFunc()(call.ctx, output, nil, types.Success)
			if shared {
				call.ctx.(*sharedTestChild).completed()
			}
		}
		for _, results := range []<-chan sharedFlowResult{resultA, resultB} {
			if result := sharedTestReceive(t, results); result.msg.Metadata.GetValue("publicOrigin") != "child" {
				t.Fatal("unconfigured/non-shared metadata behavior changed")
			}
		}
	}
}

func TestSharedFlowCallerMetadataConfiguration(t *testing.T) {
	for _, fields := range [][]string{{""}, {"  "}, {" publicOrigin"}, {"publicOrigin", "publicOrigin"}} {
		n := &ChainNode{}
		if err := n.Init(types.NewConfig(), types.Configuration{"targetId": "child", "sharedKey": "same", "sharedCallerMetadata": fields}); err == nil {
			t.Fatalf("invalid fields accepted: %q", fields)
		}
	}
}

func TestSharedFlowCallerMetadataOutputLimit(t *testing.T) {
	n := &ChainNode{}
	if err := n.Init(types.NewConfig(), types.Configuration{"targetId": "child", "sharedKey": "same", "extend": true, "sharedCallerMetadata": []string{"publicOrigin"}}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(n.Destroy)
	calls := make(chan sharedTestInvocation, 1)
	cancelGood, good, _ := sharedCallerSubscribe(n, calls, map[string]string{"publicOrigin": "small"})
	defer cancelGood()
	call := sharedTestCall(t, calls)
	cancelLarge, large, _ := sharedCallerSubscribe(n, calls, map[string]string{"publicOrigin": strings.Repeat("x", 700000)})
	defer cancelLarge()
	sharedTestEnd(call, strings.Repeat("y", 400000), nil, types.Success, true)
	if sharedTestReceive(t, good).err != nil {
		t.Fatal("oversized peer metadata failed healthy subscriber")
	}
	if r := sharedTestReceive(t, large); r.err == nil || !strings.Contains(r.err.Error(), "output limit") {
		t.Fatal("per-caller restoration escaped shared output limit")
	}
}
