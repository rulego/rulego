package flow_test

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/rulego/rulego"
	"github.com/rulego/rulego/api/types"
	"github.com/rulego/rulego/engine"
)

// Exercise the public TellFlow callbacks in the real engine. The state-machine
// tests separately control overlap and races without sleeps.
func TestSharedFlowRealEngine(t *testing.T) {
	for _, extend := range []bool{false, true} {
		for _, missing := range []bool{false, true} {
			t.Run(fmt.Sprintf("extend=%t/missing=%t", extend, missing), func(t *testing.T) {
				parentID := fmt.Sprintf("shared_real_%t_%t", extend, missing)
				childID := parentID + "_child"
				engine.DefaultPool.Del(parentID)
				engine.DefaultPool.Del(childID)
				t.Cleanup(func() { engine.DefaultPool.Del(parentID); engine.DefaultPool.Del(childID) })
				if !missing {
					child := fmt.Sprintf(`{"ruleChain":{"id":%q},"metadata":{"nodes":[{"id":"result","type":"jsTransform","configuration":{"jsScript":"metadata.ready='yes';metadata.publicOrigin='child';return {msg:msg,metadata:metadata,msgType:msgType};"}}],"connections":[]}}`, childID)
					if _, err := rulego.New(childID, []byte(child)); err != nil {
						t.Fatal(err)
					}
				}
				parent := fmt.Sprintf(`{"ruleChain":{"id":%q},"metadata":{"nodes":[{"id":"shared","type":"flow","configuration":{"targetId":%q,"sharedKey":"${metadata.key}","sharedCallerMetadata":["publicOrigin"],"extend":%t}}],"connections":[]}}`, parentID, childID, extend)
				e, err := rulego.New(parentID, []byte(parent))
				if err != nil {
					t.Fatal(err)
				}
				type result struct {
					msg      types.RuleMsg
					err      error
					relation string
				}
				results := make(chan result, 4)
				msg := types.NewMsg(0, "TEST", types.JSON, types.BuildMetadata(map[string]string{"key": "profile-v1-access-member", "publicOrigin": "caller"}), `{"value":1}`)
				e.OnMsg(msg, types.WithOnEnd(func(_ types.RuleContext, msg types.RuleMsg, err error, relation string) {
					results <- result{msg, err, relation}
				}))
				select {
				case r := <-results:
					if missing {
						if r.relation != types.Failure || !errors.Is(r.err, types.ErrRuleChainNotFound) {
							t.Fatalf("missing chain result: %+v", r)
						}
					} else if r.err != nil || r.relation != types.Success || r.msg.Metadata.GetValue("ready") != "yes" || r.msg.Metadata.GetValue("publicOrigin") != "caller" {
						t.Fatalf("child result: %+v", r)
					}
				case <-time.After(time.Second):
					t.Fatal("child callback did not resolve within 1s; must not wait for owner deadline")
				}
			})
		}
	}
}
