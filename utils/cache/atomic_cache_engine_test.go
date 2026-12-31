package cache_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/rulego/rulego"
	"github.com/rulego/rulego/api/types"
	"github.com/rulego/rulego/engine"
	"github.com/rulego/rulego/utils/cache"
)

func atomicEngine(t *testing.T, id, script string, backing types.Cache) types.RuleEngine {
	t.Helper()
	engine.DefaultPool.Del(id)
	t.Cleanup(func() { engine.DefaultPool.Del(id) })
	definition := map[string]interface{}{
		"ruleChain": map[string]interface{}{"id": id},
		"metadata":  map[string]interface{}{"nodes": []interface{}{map[string]interface{}{"id": "atomic", "type": "jsTransform", "configuration": map[string]interface{}{"jsScript": script}}}, "connections": []interface{}{}},
	}
	dsl, err := json.Marshal(definition)
	if err != nil {
		t.Fatal(err)
	}
	config := engine.NewConfig()
	if backing != nil {
		config.Cache = backing
	}
	e, err := rulego.New(id, dsl, rulego.WithConfig(config))
	if err != nil {
		t.Fatal(err)
	}
	return e
}

type atomicEngineResult struct {
	msg      types.RuleMsg
	err      error
	relation string
}

func atomicEngineReceive(t *testing.T, results <-chan atomicEngineResult) atomicEngineResult {
	t.Helper()
	select {
	case r := <-results:
		return r
	case <-time.After(5 * time.Second):
		t.Fatal("real Goja atomic cache invocation did not finish")
		return atomicEngineResult{}
	}
}
func TestAtomicCacheRealGojaChainCache(t *testing.T) {
	const script = `
var c=$ctx.ChainCache();
if(typeof c.CompareAndMutate!=='function')throw new Error('atomic method hidden by Cache return interface');
if(c.CompareAndMutate({},[],{},[],'1ms')!==true)throw new Error('empty capability probe failed');
if(c.CompareAndMutate({},['latest','alias'],{latest:'A',alias:'A',number:1,storedNil:null},[],'')!==true)throw new Error('initial group failed');
if(c.CompareAndMutate({latest:'A',alias:'A',number:1,storedNil:null},[],{latest:'B',alias:'B'},[],'0')!==true)throw new Error('exact scalar group failed');
if(c.CompareAndMutate({latest:'A'},[],{alias:'stale'},['latest'],'')!==false)throw new Error('conflict lost');
if(c.CompareAndMutate({},['storedNil'],{alias:'stale'},[],'')!==false)throw new Error('stored nil treated as missing');
var threw=false;try{c.CompareAndMutate({},[],{alias:'stale'},['latest'],'invalid-ttl');}catch(e){threw=true;}
if(!threw||c.Get('latest')!=='B'||c.Get('alias')!=='B')throw new Error('invalid TTL partially committed');
metadata.atomic='ok';return {msg:msg,metadata:metadata,msgType:msgType};`
	// nil config cache exercises the actual default host cache; a concrete local
	// cache additionally proves the same bridge with an explicitly injected owner.
	for _, useDefault := range []bool{true, false} {
		id := fmt.Sprintf("atomic_js_%t", useDefault)
		var backing types.Cache
		actual := cache.DefaultCache
		if !useDefault {
			actual = cache.NewMemoryCacheWithCap(time.Minute, 4)
			backing = actual
			t.Cleanup(actual.StopGC)
		}
		e := atomicEngine(t, id, script, backing)
		results := make(chan atomicEngineResult, 1)
		e.OnMsg(types.NewMsg(0, "TEST", types.JSON, nil, `{}`), types.WithOnEnd(func(_ types.RuleContext, msg types.RuleMsg, err error, relation string) {
			results <- atomicEngineResult{msg, err, relation}
		}))
		r := atomicEngineReceive(t, results)
		if r.err != nil || r.relation != types.Success || r.msg.Metadata.GetValue("atomic") != "ok" {
			t.Fatalf("actual Goja bridge failed: %+v", r)
		}
		if value, err := actual.Get(id + types.NamespaceSeparator + "latest"); err != nil || value != "B" {
			t.Fatal("ChainCache did not mutate its actual namespaced owner")
		}
	}
}

type baseOnlyCache struct{ types.Cache }

func TestAtomicCacheRealGojaUnsupportedFails(t *testing.T) {
	memory := cache.NewMemoryCache(time.Minute)
	t.Cleanup(memory.StopGC)
	e := atomicEngine(t, "atomic_js_unsupported", `var c=$ctx.ChainCache();c.CompareAndMutate({},[],{latest:'bad'},[],'');return {msg:msg,metadata:metadata,msgType:msgType};`, baseOnlyCache{memory})
	results := make(chan atomicEngineResult, 1)
	e.OnMsg(types.NewMsg(0, "TEST", types.JSON, nil, `{}`), types.WithOnEnd(func(_ types.RuleContext, msg types.RuleMsg, err error, relation string) {
		results <- atomicEngineResult{msg, err, relation}
	}))
	r := atomicEngineReceive(t, results)
	if r.relation != types.Failure || r.err == nil || !strings.Contains(r.err.Error(), types.ErrAtomicCacheNotSupported.Error()) {
		t.Fatalf("unsupported custom cache did not fail explicitly: %+v", r)
	}
	if len(memory.GetByPrefix("")) != 0 {
		t.Fatal("unsupported cache silently fell back to non-atomic writes")
	}
}

func TestAtomicCacheRealGojaConcurrentVMs(t *testing.T) {
	id := "atomic_js_concurrent"
	memory := cache.NewMemoryCache(time.Minute)
	t.Cleanup(memory.StopGC)
	script := `var c=$ctx.ChainCache();var applied=c.CompareAndMutate({latest:'0',alias:'0'},[],{latest:msg.value,alias:msg.value},[],'');metadata.applied=String(applied);return {msg:msg,metadata:metadata,msgType:msgType};`
	e := atomicEngine(t, id, script, memory)
	owner := cache.NewNamespaceCache(memory, id+types.NamespaceSeparator)
	if ok, err := owner.CompareAndMutate(nil, nil, map[string]interface{}{"latest": "0", "alias": "0"}, nil, ""); !ok || err != nil {
		t.Fatal(err)
	}
	results := make(chan atomicEngineResult, 32)
	for i := 1; i <= 32; i++ {
		e.OnMsg(types.NewMsg(0, "TEST", types.JSON, nil, fmt.Sprintf(`{"value":"%d"}`, i)), types.WithOnEnd(func(_ types.RuleContext, msg types.RuleMsg, err error, relation string) {
			results <- atomicEngineResult{msg, err, relation}
		}))
	}
	winners := 0
	for i := 0; i < 32; i++ {
		r := atomicEngineReceive(t, results)
		if r.err != nil || r.relation != types.Success {
			t.Fatal(r.err)
		}
		if r.msg.Metadata.GetValue("applied") == "true" {
			winners++
		}
	}
	values := owner.GetByPrefix("")
	if winners != 1 || values["latest"] != values["alias"] || values["latest"] == "0" {
		t.Fatalf("concurrent Goja VMs broke atomic group: winners=%d values=%v", winners, values)
	}
}
