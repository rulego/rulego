package engine

// 宿主状态作用域（Config.StateScopes / StateProvider）单测。

import (
	"context"
	"sync"
	"testing"

	"github.com/rulego/rulego/api/types"
	"github.com/rulego/rulego/test/assert"
)

// fakeStateProvider 按 metadata 的 entity 键解析实体，缺省回退到链变量 entity；
// 返回值表并计数查询
type fakeStateProvider struct {
	mu    sync.Mutex
	calls int
	table map[string]map[string]any
}

func (p *fakeStateProvider) Get(_ context.Context, q types.StateQuery) map[string]any {
	p.mu.Lock()
	p.calls++
	p.mu.Unlock()
	code := q.Metadata["entity"]
	if code == "" {
		code = q.Vars["entity"]
	}
	if code == "" {
		return nil
	}
	return p.table[code]
}

func (p *fakeStateProvider) callCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

func (p *fakeStateProvider) set(code string, values map[string]any) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.table[code] = values
}

// scopeFilterChainDsl 单节点表达式过滤：snap.limit > 100
var scopeFilterChainDsl = `{
  "ruleChain": {"id": "scope1", "name": "scopeChain"},
  "metadata": {
    "firstNodeIndex": 0,
    "nodes": [
      {"id": "n1", "type": "exprFilter", "name": "f", "configuration": {"expr": "snap.limit > 100"}}
    ]
  }
}`

// scopeJsChainDsl 单节点 JS 过滤：snap.limit > 100
var scopeJsChainDsl = `{
  "ruleChain": {"id": "scope5", "name": "scopeJsChain"},
  "metadata": {
    "firstNodeIndex": 0,
    "nodes": [
      {"id": "n1", "type": "jsFilter", "name": "f", "configuration": {"jsScript": "return snap.limit > 100;"}}
    ]
  }
}`

// scopeVarsChainDsl 链变量绑定实体：消息不带 metadata 实体键时由 provider 按 vars 解析
var scopeVarsChainDsl = `{
  "ruleChain": {"id": "scope3", "name": "scopeChain3", "configuration": {"vars": {"entity": "e1"}}},
  "metadata": {
    "firstNodeIndex": 0,
    "nodes": [
      {"id": "n1", "type": "exprFilter", "name": "f", "configuration": {"expr": "snap.limit > 100"}}
    ]
  }
}`

// scopeLenChainDsl 表达式只看作用域本身：len(snap) == 0，
// 区分「注入了空表」与「没注入（snap 未知变量报错）」
var scopeLenChainDsl = `{
  "ruleChain": {"id": "scope4", "name": "scopeChain4"},
  "metadata": {
    "firstNodeIndex": 0,
    "nodes": [
      {"id": "n1", "type": "exprFilter", "name": "f", "configuration": {"expr": "len(snap) == 0"}}
    ]
  }
}`

// runScopeMsg 跑一条消息，返回结束时的 relationType 与错误
func runScopeMsg(t *testing.T, e types.RuleEngine, msg types.RuleMsg) (string, error) {
	t.Helper()
	var mu sync.Mutex
	var relation string
	var endErr error
	e.OnMsgAndWait(msg, types.WithOnEnd(func(_ types.RuleContext, _ types.RuleMsg, err error, relationType string) {
		mu.Lock()
		defer mu.Unlock()
		relation = relationType
		endErr = err
	}))
	return relation, endErr
}

func newScopeMsg(metadata *types.Metadata) types.RuleMsg {
	return types.NewMsg(0, "TEST", types.JSON, metadata, `{"value":1}`)
}

// newScopeEngine 用给定 DSL 建注册了 snap 作用域的引擎
func newScopeEngine(t *testing.T, dsl string, p types.StateProvider) *RuleEngine {
	t.Helper()
	e, err := NewRuleEngine("scope", []byte(dsl), types.WithConfig(NewConfig(types.WithStateScope("snap", p))))
	assert.Nil(t, err)
	t.Cleanup(func() { e.Stop(context.Background()) })
	return e
}

// TestStateScopeFilter 作用域值命中走 True/False
func TestStateScopeFilter(t *testing.T) {
	p := &fakeStateProvider{table: map[string]map[string]any{
		"e1": {"limit": 150},
		"e2": {"limit": 50},
	}}
	e := newScopeEngine(t, scopeFilterChainDsl, p)

	relation, endErr := runScopeMsg(t, e, newScopeMsg(types.BuildMetadata(map[string]string{"entity": "e1"})))
	assert.Nil(t, endErr)
	assert.Equal(t, types.True, relation)

	relation, endErr = runScopeMsg(t, e, newScopeMsg(types.BuildMetadata(map[string]string{"entity": "e2"})))
	assert.Nil(t, endErr)
	assert.Equal(t, types.False, relation)
}

// TestStateScopeNotRegistered 未注册作用域：名字不存在按未知变量处理，
// 行为与不注册时完全一致
func TestStateScopeNotRegistered(t *testing.T) {
	e, err := NewRuleEngine("scope", []byte(scopeFilterChainDsl))
	assert.Nil(t, err)
	defer e.Stop(context.Background())

	_, endErr := runScopeMsg(t, e, newScopeMsg(types.BuildMetadata(map[string]string{"entity": "e1"})))
	assert.True(t, endErr != nil, "expect unknown variable error, got nil")
}

// TestStateScopeMissingValuesEmptyMap provider 查不到实体返回 nil：按空作用域
// 注入，表达式取键得 null 不报错
func TestStateScopeMissingValuesEmptyMap(t *testing.T) {
	p := &fakeStateProvider{table: map[string]map[string]any{}}
	e := newScopeEngine(t, scopeLenChainDsl, p)

	// 实体不存在 → len(snap) == 0 走 True；若未注入则 snap 是未知变量，直接 Failure
	for _, metadata := range []*types.Metadata{
		types.BuildMetadata(map[string]string{"entity": "ghost"}),
		types.NewMetadata(),
	} {
		relation, endErr := runScopeMsg(t, e, newScopeMsg(metadata))
		assert.Nil(t, endErr)
		assert.Equal(t, types.True, relation)
	}
}

// TestStateScopeLiveSnapshot 求值期实时读 provider：宿主置换快照后下一条消息
// 即见新值，无需重载
func TestStateScopeLiveSnapshot(t *testing.T) {
	p := &fakeStateProvider{table: map[string]map[string]any{"e1": {"limit": 150}}}
	e := newScopeEngine(t, scopeFilterChainDsl, p)
	msg := newScopeMsg(types.BuildMetadata(map[string]string{"entity": "e1"}))

	relation, endErr := runScopeMsg(t, e, msg)
	assert.Nil(t, endErr)
	assert.Equal(t, types.True, relation)
	callsAfterFirst := p.callCount()

	p.set("e1", map[string]any{"limit": 50})
	relation, endErr = runScopeMsg(t, e, msg)
	assert.Nil(t, endErr)
	assert.Equal(t, types.False, relation)
	assert.True(t, p.callCount() > callsAfterFirst, "provider must be re-read on the next message")
}

// TestStateScopeVarsFallback 消息不带实体键时 provider 按链变量解析
func TestStateScopeVarsFallback(t *testing.T) {
	p := &fakeStateProvider{table: map[string]map[string]any{"e1": {"limit": 150}}}
	e := newScopeEngine(t, scopeVarsChainDsl, p)

	relation, endErr := runScopeMsg(t, e, newScopeMsg(types.NewMetadata()))
	assert.Nil(t, endErr)
	assert.Equal(t, types.True, relation)
}

// TestStateScopeWinsOverMetadata 作用域名与 metadata 键同名：以作用域为准
func TestStateScopeWinsOverMetadata(t *testing.T) {
	p := &fakeStateProvider{table: map[string]map[string]any{"e1": {"limit": 150}}}
	e := newScopeEngine(t, scopeFilterChainDsl, p)

	metadata := types.BuildMetadata(map[string]string{"entity": "e1", "snap": "stray-envelope-value"})
	relation, endErr := runScopeMsg(t, e, newScopeMsg(metadata))
	assert.Nil(t, endErr)
	assert.Equal(t, types.True, relation)
}

// TestStateScopeJsFilter JS 脚本同样按消息取到作用域；VM 池化复用，连续消息
// 之间不残留上一条的值，实体不存在时是空表而不是上一条的值
func TestStateScopeJsFilter(t *testing.T) {
	p := &fakeStateProvider{table: map[string]map[string]any{
		"e1": {"limit": 150},
		"e2": {"limit": 50},
	}}
	e := newScopeEngine(t, scopeJsChainDsl, p)

	run := func(entity string) string {
		relation, endErr := runScopeMsg(t, e, newScopeMsg(types.BuildMetadata(map[string]string{"entity": entity})))
		assert.Nil(t, endErr)
		return relation
	}
	assert.Equal(t, types.True, run("e1"))
	assert.Equal(t, types.False, run("e2"))
	assert.Equal(t, types.True, run("e1"))
	assert.Equal(t, types.False, run("e2"))
}

// TestStateScopeJsEmptyScope JS 里实体不存在时作用域是空表
func TestStateScopeJsEmptyScope(t *testing.T) {
	p := &fakeStateProvider{table: map[string]map[string]any{"e1": {"limit": 150}}}
	e := newScopeEngine(t, `{
  "ruleChain": {"id": "scope6", "name": "scopeJsChain6"},
  "metadata": {
    "firstNodeIndex": 0,
    "nodes": [
      {"id": "n1", "type": "jsFilter", "name": "f", "configuration": {"jsScript": "return Object.keys(snap).length == 0;"}}
    ]
  }
}`, p)

	relation, endErr := runScopeMsg(t, e, newScopeMsg(types.BuildMetadata(map[string]string{"entity": "e1"})))
	assert.Nil(t, endErr)
	assert.Equal(t, types.False, relation)

	relation, endErr = runScopeMsg(t, e, newScopeMsg(types.NewMetadata()))
	assert.Nil(t, endErr)
	assert.Equal(t, types.True, relation)
}

// TestStateScopeJsFilterConcurrent 并发执行时各消息只读到自己的作用域值：
// VM 从池里取用，作用域随消息注入，不能串到别的消息上
func TestStateScopeJsFilterConcurrent(t *testing.T) {
	p := &fakeStateProvider{table: map[string]map[string]any{
		"e1": {"limit": 150},
		"e2": {"limit": 50},
	}}
	e := newScopeEngine(t, scopeJsChainDsl, p)

	const rounds = 200
	var wg sync.WaitGroup
	for i := 0; i < rounds; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			entity, want := "e1", types.True
			if i%2 == 1 {
				entity, want = "e2", types.False
			}
			var mu sync.Mutex
			var relation string
			e.OnMsgAndWait(newScopeMsg(types.BuildMetadata(map[string]string{"entity": entity})),
				types.WithOnEnd(func(_ types.RuleContext, _ types.RuleMsg, err error, relationType string) {
					mu.Lock()
					defer mu.Unlock()
					relation = relationType
				}))
			mu.Lock()
			got := relation
			mu.Unlock()
			if got != want {
				t.Errorf("entity %s: relation = %s, want %s", entity, got, want)
			}
		}(i)
	}
	wg.Wait()
}

// TestStateScopeComponentField 运行期求值的组件字段与表达式环境同源：
// metadataTransform 的表达式写在配置里，逐消息求值，同样取得到作用域
func TestStateScopeComponentField(t *testing.T) {
	p := &fakeStateProvider{table: map[string]map[string]any{"e1": {"limit": 150}}}
	e := newScopeEngine(t, `{
  "ruleChain": {"id": "scope7", "name": "scopeChain7"},
  "metadata": {
    "firstNodeIndex": 0,
    "nodes": [
      {"id": "n1", "type": "metadataTransform", "name": "m",
       "configuration": {"mapping": {"limit": "snap.limit"}, "isNew": false}}
    ]
  }
}`, p)

	var mu sync.Mutex
	var out types.RuleMsg
	e.OnMsgAndWait(newScopeMsg(types.BuildMetadata(map[string]string{"entity": "e1"})),
		types.WithOnEnd(func(_ types.RuleContext, msg types.RuleMsg, err error, _ string) {
			mu.Lock()
			defer mu.Unlock()
			out = msg
		}))
	mu.Lock()
	got := out.Metadata.GetValue("limit")
	mu.Unlock()
	if got != "150" {
		t.Errorf("metadata.limit = %q, want 150 read from the scope", got)
	}
}

// TestValidateStateScopeName 作用域名：须是标识符，不是 JS 保留字，不与内置环境键重名
func TestValidateStateScopeName(t *testing.T) {
	for _, name := range []string{
		"", "a.b", "1abc", "my-snap", "my snap", "class", "undefined",
		"vars", "global", "msg", "metadata", "id", "ts", "data", "msgType", "dataType",
	} {
		assert.True(t, types.ValidateStateScopeName(name) != nil, "expect error for scope name %q", name)
	}
	assert.Nil(t, types.ValidateStateScopeName("snap"))
	assert.Nil(t, types.ValidateStateScopeName("_s2"))
}

// TestStateScopeRejectedAtEngineInit NewConfig 丢弃选项错误，直接写进
// Config.StateScopes 的非法名字或缺 provider 要在引擎初始化时报错
func TestStateScopeRejectedAtEngineInit(t *testing.T) {
	p := &fakeStateProvider{}
	cases := map[string]map[string]types.StateProvider{
		"reserved name": {"msg": p},
		"dotted name":   {"a.b": p},
		"nil provider":  {"snap": nil},
	}
	for name, scopes := range cases {
		config := NewConfig()
		config.StateScopes = scopes
		_, err := NewRuleEngine("scope", []byte(scopeFilterChainDsl), types.WithConfig(config))
		assert.True(t, err != nil, "%s: expect init error, got nil", name)
	}
}
