package flow

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/rulego/rulego/api/types"
	"github.com/rulego/rulego/components/base"
	"github.com/rulego/rulego/utils/el"
)

const (
	sharedMaxWorks       = 16
	sharedMaxSubscribers = 32
	sharedMaxOutputBytes = 1 << 20
	sharedMaxTimeoutMs   = 60000
)

// Keys are opaque to this component. Instance state, caller chain/node and the
// resolved target isolate work even if graph-supplied keys happen to coincide.
type sharedFlowKey struct {
	chain, node, target, start, opaque string
}

type sharedFlowResult struct {
	msg      types.RuleMsg
	relation string
	err      error
}

type sharedCallerMetadataValue struct {
	value   string
	present bool
}

type sharedFlowWork struct {
	key         sharedFlowKey
	ctx         context.Context
	cancel      context.CancelFunc
	done        chan struct{}
	subscribers int
	terminal    bool
	seed        types.RuleMsg
	outputs     []types.WrapperMsg
	outputBytes int
	result      sharedFlowResult
}

// Keep context values for child nodes without inheriting the first caller's
// cancellation/deadline. The owner supplies its own bounded deadline. This also
// preserves support for the module's Go 1.20 minimum.
type sharedValueContext struct{ context.Context }

func (sharedValueContext) Deadline() (time.Time, bool) { return time.Time{}, false }
func (sharedValueContext) Done() <-chan struct{}       { return nil }
func (sharedValueContext) Err() error                  { return nil }

func (x *ChainNode) initShared() error {
	if strings.TrimSpace(x.Config.SharedKey) == "" {
		return errors.New("shared flow key must not be blank")
	}
	if x.Config.SharedTimeoutMs == 0 {
		x.Config.SharedTimeoutMs = sharedMaxTimeoutMs
	}
	if x.Config.SharedTimeoutMs < 1 || x.Config.SharedTimeoutMs > sharedMaxTimeoutMs {
		return errors.New("shared flow timeout must be between 1 and 60000 ms")
	}
	seen := make(map[string]bool, len(x.Config.SharedCallerMetadata))
	for _, key := range x.Config.SharedCallerMetadata {
		if strings.TrimSpace(key) == "" || strings.TrimSpace(key) != key || seen[key] {
			return errors.New("shared caller metadata keys must be unique nonempty strings without surrounding whitespace")
		}
		seen[key] = true
	}
	tpl, err := el.NewTemplate(x.Config.SharedKey)
	if err != nil {
		return err
	}
	x.sharedKeyTemplate = tpl
	x.sharedPending = make(map[sharedFlowKey]*sharedFlowWork)
	return nil
}

func (x *ChainNode) tellShared(ctx types.RuleContext, msg types.RuleMsg, chain, start string) {
	caller := ctx.GetContext()
	if caller == nil {
		caller = context.Background()
	}
	if err := caller.Err(); err != nil {
		ctx.TellFailure(msg, err)
		return
	}
	keyValue, err := x.sharedKeyTemplate.Execute(base.NodeUtils.GetEvnAndMetadata(ctx, msg))
	if err != nil {
		ctx.TellFailure(msg, err)
		return
	}
	opaque, ok := keyValue.(string)
	if !ok || strings.TrimSpace(opaque) == "" {
		ctx.TellFailure(msg, errors.New("shared flow key must resolve to a nonempty string"))
		return
	}
	key := sharedFlowKey{node: ctx.GetSelfId(), target: chain, start: start, opaque: opaque}
	if current := ctx.RuleChain(); current != nil {
		key.chain = current.GetNodeId().Id
	}
	callerMetadata := x.snapshotSharedCallerMetadata(msg)
	metadataBytes := 0
	for key, value := range callerMetadata {
		metadataBytes += len(key) + len(value.value)
	}
	if metadataBytes > sharedMaxOutputBytes {
		ctx.TellFailure(types.NewMsg(0, msg.Type, msg.DataType, nil, ""), errors.New("shared caller metadata limit exceeded"))
		return
	}
	x.sharedMu.Lock()
	if x.sharedDestroyed {
		x.sharedMu.Unlock()
		ctx.TellFailure(msg, errors.New("shared flow node is destroyed"))
		return
	}
	work := x.sharedPending[key]
	created := work == nil
	if created {
		if len(x.sharedPending) >= sharedMaxWorks {
			x.sharedMu.Unlock()
			ctx.TellFailure(msg, errors.New("shared flow work limit exceeded"))
			return
		}
		owner, cancel := context.WithTimeout(sharedValueContext{caller}, time.Duration(x.Config.SharedTimeoutMs)*time.Millisecond)
		work = &sharedFlowWork{key: key, ctx: owner, cancel: cancel, done: make(chan struct{}), seed: msg.Copy()}
		x.sharedPending[key] = work
	}
	if work.subscribers >= sharedMaxSubscribers {
		x.sharedMu.Unlock()
		ctx.TellFailure(msg, errors.New("shared flow subscriber limit exceeded"))
		return
	}
	work.subscribers++
	x.sharedMu.Unlock()
	// Return from OnMsg so subscriber waits cannot occupy all engine pool workers
	// needed to execute the child chain. There are at most 16*32 waits per instance.
	go x.waitShared(ctx, msg, caller, work, callerMetadata)
	if created {
		go func() {
			select {
			case <-work.ctx.Done():
				x.finishShared(work, sharedFlowResult{msg: work.seed, err: work.ctx.Err()})
			case <-work.done:
			}
		}()
		opts := []types.RuleContextOption{types.WithContext(work.ctx),
			types.WithOnEnd(func(child types.RuleContext, output types.RuleMsg, err error, relation string) {
				x.collectShared(work, child.GetSelfId(), output, err, relation)
			}), types.WithOnAllNodeCompleted(func() { x.completeShared(work) })}
		if start != "" {
			opts = append(opts, types.WithStartNode(start))
		}
		ctx.TellFlow(chain, msg.Copy(), opts...)
	}
}

func (x *ChainNode) snapshotSharedCallerMetadata(msg types.RuleMsg) map[string]sharedCallerMetadataValue {
	if len(x.Config.SharedCallerMetadata) == 0 {
		return nil
	}
	snapshot := make(map[string]sharedCallerMetadataValue, len(x.Config.SharedCallerMetadata))
	for _, key := range x.Config.SharedCallerMetadata {
		snapshot[key] = sharedCallerMetadataValue{}
	}
	if msg.Metadata != nil {
		msg.Metadata.ForEach(func(key, value string) bool {
			if _, selected := snapshot[key]; selected {
				snapshot[key] = sharedCallerMetadataValue{value: value, present: true}
			}
			return true
		})
	}
	return snapshot
}

func (x *ChainNode) waitShared(ctx types.RuleContext, input types.RuleMsg, caller context.Context, work *sharedFlowWork, callerMetadata map[string]sharedCallerMetadataValue) {
	select {
	case <-caller.Done():
		x.sharedMu.Lock()
		if !work.terminal {
			work.subscribers--
			if work.subscribers == 0 {
				x.finishSharedLocked(work, sharedFlowResult{msg: work.seed, err: context.Canceled})
			}
		}
		x.sharedMu.Unlock()
		ctx.TellFailure(input, caller.Err())
		return
	case <-work.done:
	}
	if err := caller.Err(); err != nil {
		ctx.TellFailure(input, err)
		return
	}
	// Closing done publishes the immutable result. Each subscriber receives its
	// own metadata and payload copy, so downstream mutations do not leak.
	result := work.result
	output := result.msg.Copy()
	for key, value := range callerMetadata {
		if value.present {
			output.Metadata.PutValue(key, value.value)
		} else {
			output.Metadata.Delete(key)
		}
	}
	if len(callerMetadata) != 0 {
		errorBytes := 0
		if result.err != nil {
			errorBytes = len(result.err.Error())
		}
		if encoded, err := json.Marshal(output); err != nil || len(encoded)+errorBytes > sharedMaxOutputBytes {
			ctx.TellFailure(types.NewMsg(0, input.Type, input.DataType, nil, ""), errors.New("shared flow output limit exceeded"))
			return
		}
	}
	if result.err != nil || result.relation == types.Failure {
		ctx.TellFailure(output, result.err)
	} else {
		ctx.TellNext(output, result.relation)
	}
}

func (x *ChainNode) collectShared(work *sharedFlowWork, node string, output types.RuleMsg, err error, relation string) {
	x.sharedMu.Lock()
	defer x.sharedMu.Unlock()
	if work.terminal || x.sharedPending[work.key] != work {
		return
	}
	if ownerErr := work.ctx.Err(); ownerErr != nil {
		x.finishSharedLocked(work, sharedFlowResult{msg: work.seed, err: ownerErr})
		return
	}
	if err != nil || relation == types.Failure {
		if err == nil {
			err = errors.New("shared child flow failed")
		}
		x.finishSharedLocked(work, sharedFlowResult{msg: output.Copy(), err: err})
		return
	}
	copy := output.Copy()
	encoded, encodeErr := json.Marshal(copy)
	if encodeErr != nil || len(encoded)+work.outputBytes > sharedMaxOutputBytes {
		x.finishSharedLocked(work, sharedFlowResult{msg: work.seed, err: errors.New("shared flow output limit exceeded")})
		return
	}
	work.outputBytes += len(encoded)
	if x.Config.Extend && len(work.outputs) != 0 {
		x.finishSharedLocked(work, sharedFlowResult{msg: work.seed, err: errors.New("shared extend flow requires exactly one child output")})
		return
	}
	work.outputs = append(work.outputs, types.WrapperMsg{Msg: copy, NodeId: node})
	work.result = sharedFlowResult{msg: copy, relation: relation}
}

func (x *ChainNode) completeShared(work *sharedFlowWork) {
	x.sharedMu.Lock()
	defer x.sharedMu.Unlock()
	if work.terminal || x.sharedPending[work.key] != work {
		return
	}
	if err := work.ctx.Err(); err != nil {
		x.finishSharedLocked(work, sharedFlowResult{msg: work.seed, err: err})
		return
	}
	if len(work.outputs) == 0 {
		x.finishSharedLocked(work, sharedFlowResult{msg: work.seed, err: errors.New("shared child flow completed without output")})
		return
	}
	result := work.result
	if !x.Config.Extend {
		merged := work.seed.Copy()
		for i := range work.outputs {
			work.outputs[i].Msg.Metadata.ForEach(func(k, v string) bool { merged.Metadata.PutValue(k, v); return true })
			work.outputs[i].Msg.Metadata.Clear()
		}
		encoded, err := json.Marshal(work.outputs)
		if err != nil {
			x.finishSharedLocked(work, sharedFlowResult{msg: work.seed, err: err})
			return
		}
		merged.DataType = types.JSON
		merged.SetData(string(encoded))
		result = sharedFlowResult{msg: merged, relation: types.Success}
	}
	encoded, err := json.Marshal(result.msg)
	if err != nil || len(encoded) > sharedMaxOutputBytes {
		x.finishSharedLocked(work, sharedFlowResult{msg: work.seed, err: errors.New("shared flow output limit exceeded")})
		return
	}
	x.finishSharedLocked(work, result)
}

func (x *ChainNode) finishShared(work *sharedFlowWork, result sharedFlowResult) {
	x.sharedMu.Lock()
	defer x.sharedMu.Unlock()
	x.finishSharedLocked(work, result)
}

func (x *ChainNode) finishSharedLocked(work *sharedFlowWork, result sharedFlowResult) {
	if work.terminal || x.sharedPending[work.key] != work {
		return
	}
	// Failure payloads are bounded as well, including a failing child's output
	// or a large input used as the fallback message. Never broadcast huge data
	// just because the terminal relation is Failure.
	errorBytes := 0
	if result.err != nil {
		errorBytes = len(result.err.Error())
	}
	if encoded, err := json.Marshal(result.msg); err != nil || len(encoded)+errorBytes > sharedMaxOutputBytes {
		result.msg = types.NewMsg(0, work.seed.Type, work.seed.DataType, nil, "")
		result.err = errors.New("shared flow output limit exceeded")
		result.relation = types.Failure
	}
	work.terminal = true
	work.result = result
	// Retire this generation and request cleanup before exposing terminal state.
	delete(x.sharedPending, work.key)
	work.cancel()
	work.outputs = nil
	close(work.done)
}

func (x *ChainNode) destroyShared() {
	x.sharedMu.Lock()
	defer x.sharedMu.Unlock()
	x.sharedDestroyed = true
	for _, work := range x.sharedPending {
		x.finishSharedLocked(work, sharedFlowResult{msg: work.seed, err: errors.New("shared flow node was destroyed")})
	}
}
