package rule

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/rulego/rulego/api/types"
	"github.com/rulego/rulego/server/model"
	"github.com/rulego/rulego/utils/str"
)

// varsTestChainDsl 带 vars 默认值、exprFilter 引用 `${vars.limit}` 的链
const varsTestChainDsl = `{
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

// topicTestChainDsl 引用没有默认值的 `${vars.topic}`：实例不给 topic 就不该启动
const topicTestChainDsl = `{
  "ruleChain": {"id": "tpl", "name": "tplChain"},
  "metadata": {
    "firstNodeIndex": 0,
    "nodes": [
      {"id": "n1", "type": "jsTransform", "name": "t", "configuration": {"jsScript": "metadata.topic='${vars.topic}'; return {'msg':msg,'metadata':metadata,'msgType':msgType};"}}
    ]
  }
}`

func saveChain(t *testing.T, m *Module, chainId, dsl string) {
	t.Helper()
	if err := m.SaveAndLoad("admin", chainId, []byte(dsl)); err != nil {
		t.Fatalf("SaveAndLoad(%s): %v", chainId, err)
	}
}

func startModule(t *testing.T) *Module {
	t.Helper()
	m, _ := setupRuleModule(t)
	t.Cleanup(func() { m.Stop(context.Background()) })
	if err := m.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	return m
}

// assertInPool 引擎是否在池里
func assertInPool(t *testing.T, m *Module, engineId string, want bool) {
	t.Helper()
	if _, ok := m.GetEngine("admin", engineId); ok != want {
		t.Errorf("engine %s in pool = %v, want %v", engineId, !want, want)
	}
}

// runFilter 往 exprFilter 链发一条消息，返回分支名
func runFilter(t *testing.T, m *Module, engineId string, value int) string {
	t.Helper()
	re, ok := m.GetEngine("admin", engineId)
	if !ok {
		t.Fatalf("engine %s not in pool", engineId)
	}
	relation := make(chan string, 1)
	re.OnMsgAndWait(types.NewMsg(0, "TEST", types.JSON, types.NewMetadata(), fmt.Sprintf(`{"value":%d}`, value)),
		types.WithOnEnd(func(_ types.RuleContext, _ types.RuleMsg, err error, relationType string) {
			relation <- relationType
		}))
	return <-relation
}

// storedInstances 存储里的实例列表
func storedInstances(t *testing.T, m *Module, chainId string) []model.ChainInstance {
	t.Helper()
	def := storedDef(t, m, chainId)
	return model.ParseInstances(&def)
}

// TestInstanceLifecycle 普通链→首个实例替换链本身→参数生效→启停→更新→删光后保持下线
func TestInstanceLifecycle(t *testing.T) {
	m := startModule(t)
	const chainId = "tpl"
	saveChain(t, m, chainId, varsTestChainDsl)
	assertInPool(t, m, chainId, true)

	if err := m.CreateInstance("admin", chainId, model.ChainInstance{Key: "g1", Enabled: true, Vars: map[string]string{"limit": "10"}}); err != nil {
		t.Fatalf("CreateInstance: %v", err)
	}
	assertInPool(t, m, chainId, false)
	assertInPool(t, m, "tpl@g1", true)
	if relation := runFilter(t, m, "tpl@g1", 15); relation != "True" {
		t.Errorf("instance limit 10: value 15 -> %s, want True", relation)
	}

	// 整池重载（组件/配置热更走的路径）不丢实例参数
	ue, _ := m.getUserEngine("admin")
	ue.Pool().Reload()
	if relation := runFilter(t, m, "tpl@g1", 5); relation != "False" {
		t.Errorf("after pool reload: value 5 -> %s, want False", relation)
	}

	// 查看实例：id 已归一、参数已合并、不带实例数组
	dsl, err := m.Get("admin", "tpl@g1")
	if err != nil {
		t.Fatalf("Get(instance): %v", err)
	}
	var def types.RuleChain
	if err := json.Unmarshal(dsl, &def); err != nil {
		t.Fatal(err)
	}
	if def.RuleChain.ID != "tpl@g1" {
		t.Errorf("instance dsl id = %q, want tpl@g1", def.RuleChain.ID)
	}
	if vars := str.ToStringMapString(def.RuleChain.Configuration["vars"]); vars["limit"] != "10" {
		t.Errorf("instance dsl vars = %v, want limit=10", vars)
	}
	if _, has := def.RuleChain.AdditionalInfo["instances"]; has {
		t.Error("instance dsl must not carry the instances array")
	}

	// 链列表只返回链；实例摘要挂在链上并带实时运行状态
	list, total, err := m.List("admin", "", nil, nil, "", 50, 1)
	if err != nil || total != 1 || len(list) != 1 {
		t.Fatalf("List = %d items, total %d, err %v; want 1 chain only", len(list), total, err)
	}
	metas, ok := list[0].RuleChain.AdditionalInfo["instances"].([]model.InstanceMeta)
	if !ok || len(metas) != 1 || metas[0].Key != "g1" || !metas[0].Running {
		t.Fatalf("chain summary instances = %+v, want g1 running", list[0].RuleChain.AdditionalInfo["instances"])
	}

	// 停用：出池、enabled 落盘
	if err := m.OperateInstance("admin", chainId, "g1", "stop"); err != nil {
		t.Fatalf("OperateInstance(stop): %v", err)
	}
	assertInPool(t, m, "tpl@g1", false)
	if instances := storedInstances(t, m, chainId); instances[0].Enabled {
		t.Error("stopped instance should be persisted as enabled=false")
	}
	if err := m.OperateInstance("admin", chainId, "g1", "start"); err != nil {
		t.Fatalf("OperateInstance(start): %v", err)
	}
	assertInPool(t, m, "tpl@g1", true)

	// 更新参数：运行中的实例按新参数重建
	if err := m.UpdateInstance("admin", chainId, "g1", model.ChainInstance{Key: "g1", Enabled: true, Vars: map[string]string{"limit": "3"}}); err != nil {
		t.Fatalf("UpdateInstance: %v", err)
	}
	if relation := runFilter(t, m, "tpl@g1", 5); relation != "True" {
		t.Errorf("instance limit 3: value 5 -> %s, want True", relation)
	}

	// 更新为停用：不能照样部署
	if err := m.UpdateInstance("admin", chainId, "g1", model.ChainInstance{Key: "g1", Enabled: false, Vars: map[string]string{"limit": "3"}}); err != nil {
		t.Fatalf("UpdateInstance(disabled): %v", err)
	}
	assertInPool(t, m, "tpl@g1", false)

	// 新建停用的实例同样不部署
	if err := m.CreateInstance("admin", chainId, model.ChainInstance{Key: "g2", Enabled: false}); err != nil {
		t.Fatalf("CreateInstance(disabled): %v", err)
	}
	assertInPool(t, m, "tpl@g2", false)

	// 删光：链回到没有实例的状态并保持下线
	for _, key := range []string{"g1", "g2"} {
		if err := m.DeleteInstance("admin", chainId, key); err != nil {
			t.Fatalf("DeleteInstance(%s): %v", key, err)
		}
	}
	if instances := storedInstances(t, m, chainId); len(instances) != 0 {
		t.Errorf("instances after deleting all: %+v", instances)
	}
	stored, _ := m.GetAsRuleChain("admin", chainId)
	if !stored.RuleChain.Disabled {
		t.Error("chain should stay offline after its last instance is deleted")
	}
	assertInPool(t, m, chainId, false)

	// 之后按普通链部署
	if err := m.Deploy("admin", chainId); err != nil {
		t.Fatalf("Deploy: %v", err)
	}
	assertInPool(t, m, chainId, true)
}

// TestInstanceChainSaveKeepsInstances 链保存（编辑器整包回写）不改实例：
// 提交里的实例是打开那一刻的旧值
func TestInstanceChainSaveKeepsInstances(t *testing.T) {
	m := startModule(t)
	const chainId = "tpl"
	saveChain(t, m, chainId, varsTestChainDsl)
	for _, key := range []string{"g1", "g2"} {
		if err := m.CreateInstance("admin", chainId, model.ChainInstance{Key: key, Enabled: true, Vars: map[string]string{"limit": "10"}}); err != nil {
			t.Fatalf("CreateInstance(%s): %v", key, err)
		}
	}
	if err := m.OperateInstance("admin", chainId, "g1", "stop"); err != nil {
		t.Fatalf("OperateInstance(stop): %v", err)
	}

	// 不带实例、带着过期实例数组的保存，都不能让实例回退或让停掉的重启
	saveChain(t, m, chainId, varsTestChainDsl)
	stale := strings.Replace(varsTestChainDsl, `"name": "tplChain"`, `"name": "tplChain", "additionalInfo": {"instances": [{"key": "old", "enabled": true, "vars": {"limit": "1"}}]}`, 1)
	saveChain(t, m, chainId, stale)

	if instances := storedInstances(t, m, chainId); len(instances) != 2 {
		t.Fatalf("chain save must keep stored instances, got %+v", instances)
	}
	assertInPool(t, m, "tpl@g1", false)
	assertInPool(t, m, "tpl@g2", true)
	assertInPool(t, m, "tpl@old", false)

	// 新建的链接受提交的实例（导入、复制）
	withInstances := strings.Replace(varsTestChainDsl, `"name": "tplChain"`, `"name": "tplChain", "additionalInfo": {"instances": [{"key": "c", "enabled": true, "vars": {"limit": "10"}}]}`, 1)
	saveChain(t, m, "tpl-copy", withInstances)
	assertInPool(t, m, "tpl-copy@c", true)
}

// TestInstanceStaleEnginesStopped 定义里删掉的实例、链下线与删除，运行中的引擎都要跟着下线
func TestInstanceStaleEnginesStopped(t *testing.T) {
	m := startModule(t)
	const chainId = "tpl"
	saveChain(t, m, chainId, varsTestChainDsl)
	for _, key := range []string{"1-10", "11-20"} {
		if err := m.CreateInstance("admin", chainId, model.ChainInstance{Key: key, Enabled: true}); err != nil {
			t.Fatalf("CreateInstance(%s): %v", key, err)
		}
	}
	ue, _ := m.getUserEngine("admin")

	// 绕过实例接口改文件（等价于回滚到不含该实例的旧版本）后重新部署
	def := storedDef(t, m, chainId)
	remaining := model.ParseInstances(&def)[:1]
	model.SetInstances(&def, remaining)
	b, _ := json.Marshal(def)
	if err := ue.RuleStore().Save("admin", chainId, b); err != nil {
		t.Fatal(err)
	}
	if err := m.Deploy("admin", chainId); err != nil {
		t.Fatalf("Deploy: %v", err)
	}
	assertInPool(t, m, "tpl@1-10", true)
	assertInPool(t, m, "tpl@11-20", false)

	// 同一条链里另有一条 id 以 链id@ 开头的普通链，不能被误停
	saveChain(t, m, "tpl@plain", varsTestChainDsl)
	if err := m.Undeploy("admin", chainId); err != nil {
		t.Fatalf("Undeploy: %v", err)
	}
	assertInPool(t, m, "tpl@1-10", false)
	assertInPool(t, m, "tpl@plain", true)

	if err := m.Deploy("admin", chainId); err != nil {
		t.Fatalf("Deploy: %v", err)
	}
	if err := m.Delete("admin", chainId); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	assertInPool(t, m, "tpl@1-10", false)
}

// TestInstanceRestartRestoresRunningSet 重启后恢复的运行集合与重启前一致：
// 链整体下线时保留的「启用」实例，在任一实例把链带回上线时一起恢复
func TestInstanceRestartRestoresRunningSet(t *testing.T) {
	m := startModule(t)
	const chainId = "tpl"
	saveChain(t, m, chainId, varsTestChainDsl)
	for _, key := range []string{"a", "b"} {
		if err := m.CreateInstance("admin", chainId, model.ChainInstance{Key: key, Enabled: true, Vars: map[string]string{"limit": "10"}}); err != nil {
			t.Fatalf("CreateInstance(%s): %v", key, err)
		}
	}
	if err := m.Undeploy("admin", chainId); err != nil {
		t.Fatalf("Undeploy: %v", err)
	}
	assertInPool(t, m, "tpl@a", false)
	assertInPool(t, m, "tpl@b", false)

	if err := m.OperateInstance("admin", chainId, "a", "start"); err != nil {
		t.Fatalf("OperateInstance(start a): %v", err)
	}
	assertInPool(t, m, "tpl@a", true)
	assertInPool(t, m, "tpl@b", true)

	restart := func() {
		m.Stop(context.Background())
		if err := m.Start(context.Background()); err != nil {
			t.Fatalf("Start: %v", err)
		}
	}
	restart()
	assertInPool(t, m, "tpl@a", true)
	assertInPool(t, m, "tpl@b", true)
	assertInPool(t, m, chainId, false)

	// 单独停掉的实例重启后不恢复
	if err := m.OperateInstance("admin", chainId, "b", "stop"); err != nil {
		t.Fatalf("OperateInstance(stop b): %v", err)
	}
	restart()
	assertInPool(t, m, "tpl@a", true)
	assertInPool(t, m, "tpl@b", false)

	// 链整体下线后重启：都不恢复
	if err := m.Undeploy("admin", chainId); err != nil {
		t.Fatalf("Undeploy: %v", err)
	}
	restart()
	assertInPool(t, m, "tpl@a", false)
}

// TestInstanceDeployFailureReverts 引用到的变量缺值时实例启动失败：
// 新实例保留为停用，运行中的实例恢复原参数继续跑
func TestInstanceDeployFailureReverts(t *testing.T) {
	m := startModule(t)
	const chainId = "tpl"
	saveChain(t, m, chainId, topicTestChainDsl)

	err := m.CreateInstance("admin", chainId, model.ChainInstance{Key: "g1", Enabled: true})
	if err == nil || !strings.Contains(err.Error(), "topic") {
		t.Fatalf("instance without topic should fail to deploy, got: %v", err)
	}
	if instances := storedInstances(t, m, chainId); len(instances) != 1 || instances[0].Enabled {
		t.Errorf("failed new instance should be kept as disabled, got %+v", instances)
	}
	assertInPool(t, m, "tpl@g1", false)

	if err := m.UpdateInstance("admin", chainId, "g1", model.ChainInstance{Key: "g1", Enabled: true, Vars: map[string]string{"topic": "t1"}}); err != nil {
		t.Fatalf("UpdateInstance: %v", err)
	}
	assertInPool(t, m, "tpl@g1", true)

	// 运行中改成缺参数：报错、参数回退、原引擎继续跑
	err = m.UpdateInstance("admin", chainId, "g1", model.ChainInstance{Key: "g1", Enabled: true})
	if err == nil {
		t.Fatal("update without topic should fail")
	}
	if instances := storedInstances(t, m, chainId); instances[0].Vars["topic"] != "t1" || !instances[0].Enabled {
		t.Errorf("running instance should revert to previous params, got %+v", instances)
	}
	re, _ := m.GetEngine("admin", "tpl@g1")
	if vars := re.(interface{ Vars() map[string]string }).Vars(); vars["topic"] != "t1" {
		t.Errorf("engine vars after failed update = %v, want topic=t1", vars)
	}

	// 链保存引入实例没有的变量：落库前拒绝，文件不变
	before, _ := m.Get("admin", chainId)
	newLogic := strings.Replace(topicTestChainDsl, "${vars.topic}", "${vars.topic}/${vars.extra}", 1)
	if err := m.SaveAndLoad("admin", chainId, []byte(newLogic)); err == nil || !strings.Contains(err.Error(), "extra") {
		t.Fatalf("chain save with a var the instance lacks should be rejected, got: %v", err)
	}
	after, _ := m.Get("admin", chainId)
	if string(before) != string(after) {
		t.Error("rejected chain save must not change the stored chain")
	}
}

// TestInstanceApiAmbiguity 实例运行 id 与链 id 的边界：
// 运行期操作认实例 id，存储类操作只认链
func TestInstanceApiAmbiguity(t *testing.T) {
	m := startModule(t)
	const chainId = "tpl"
	saveChain(t, m, chainId, varsTestChainDsl)
	if err := m.CreateInstance("admin", chainId, model.ChainInstance{Key: "g1", Enabled: true, Vars: map[string]string{"limit": "10"}}); err != nil {
		t.Fatalf("CreateInstance: %v", err)
	}

	// 链的启停接口传实例 id：按实例启停处理
	if err := m.Undeploy("admin", "tpl@g1"); err != nil {
		t.Fatalf("Undeploy(instance): %v", err)
	}
	assertInPool(t, m, "tpl@g1", false)
	if err := m.Deploy("admin", "tpl@g1"); err != nil {
		t.Fatalf("Deploy(instance): %v", err)
	}
	assertInPool(t, m, "tpl@g1", true)

	// 实例 id 不能当链保存、改基础信息、改配置
	if err := m.SaveAndLoad("admin", "tpl@g1", []byte(varsTestChainDsl)); err == nil {
		t.Error("saving with an instance id should be rejected")
	}
	if err := m.SaveBaseInfo("admin", "tpl@g1", types.RuleChainBaseInfo{Name: "x"}); err == nil {
		t.Error("SaveBaseInfo with an instance id should be rejected")
	}
	if err := m.SaveConfiguration("admin", "tpl@g1", "vars", map[string]interface{}{"limit": "1"}); err == nil {
		t.Error("SaveConfiguration with an instance id should be rejected")
	}
	if _, err := m.GetAsRuleChain("admin", "tpl@g1"); err == nil {
		t.Error("no chain file should be created for an instance id")
	}

	// 链的基础信息变更：运行中的实例重建后生效，实例自己的参数不变
	if err := m.SaveBaseInfo("admin", chainId, types.RuleChainBaseInfo{
		Name: "renamed", Root: true,
		Configuration: types.Configuration{"vars": map[string]interface{}{"limit": "5"}},
	}); err != nil {
		t.Fatalf("SaveBaseInfo: %v", err)
	}
	re, _ := m.GetEngine("admin", "tpl@g1")
	if name := re.Definition().RuleChain.Name; name != "renamed" {
		t.Errorf("instance definition name = %q, want renamed", name)
	}
	if relation := runFilter(t, m, "tpl@g1", 8); relation != "False" {
		t.Errorf("instance keeps its own limit 10 instead of the chain default 5: value 8 -> %s, want False", relation)
	}

	// 链配置新增变量：实例没有覆盖它，重建后取到链默认值
	if err := m.SaveConfiguration("admin", chainId, "vars", map[string]interface{}{"limit": "5", "extra": "e"}); err != nil {
		t.Fatalf("SaveConfiguration: %v", err)
	}
	re, _ = m.GetEngine("admin", "tpl@g1")
	vars := re.(interface{ Vars() map[string]string }).Vars()
	if _, ok := vars["extra"]; ok {
		t.Error("vars() holds only instance params")
	}
	if extra := str.ToStringMapString(re.Definition().RuleChain.Configuration["vars"])["extra"]; extra != "e" {
		t.Errorf("instance should take the new chain default var, extra = %q", extra)
	}
}

// TestInstanceCreateConflicts 键与现有实例重复、实例运行 id 与已有链同名，都拒绝
func TestInstanceCreateConflicts(t *testing.T) {
	m := startModule(t)
	const chainId = "tpl"
	saveChain(t, m, chainId, varsTestChainDsl)

	inst := model.ChainInstance{Key: "1-10", Enabled: true}
	if err := m.CreateInstance("admin", chainId, inst); err != nil {
		t.Fatalf("CreateInstance: %v", err)
	}
	if err := m.CreateInstance("admin", chainId, inst); err == nil {
		t.Error("duplicated key should be rejected")
	}

	// 实例运行 id 与已有链同名：引擎池是同一个命名空间
	saveChain(t, m, "tpl@41-50", varsTestChainDsl)
	if err := m.CreateInstance("admin", chainId, model.ChainInstance{Key: "41-50", Enabled: true}); err == nil {
		t.Error("instance id conflicting with an existing chain should be rejected")
	}
}

// TestInstanceValidation 键、必填声明与重复键的校验
func TestInstanceValidation(t *testing.T) {
	m := startModule(t)
	const chainId = "tpl"
	dsl := strings.Replace(varsTestChainDsl, `"name": "tplChain"`, `"name": "tplChain",
    "additionalInfo": {"params": {"required": ["rangeFrom"]}, "instances": [{"key": "a", "enabled": true, "vars": {"rangeFrom": "1"}}]}`, 1)
	saveChain(t, m, chainId, dsl)
	assertInPool(t, m, "tpl@a", true)

	for name, inst := range map[string]model.ChainInstance{
		"missing required": {Key: "b", Enabled: true},
		"duplicate key":    {Key: "a", Enabled: true, Vars: map[string]string{"rangeFrom": "2"}},
		"separator in key": {Key: "b@c", Enabled: true, Vars: map[string]string{"rangeFrom": "2"}},
		"dot in key":       {Key: "b.c", Enabled: true, Vars: map[string]string{"rangeFrom": "2"}},
	} {
		if err := m.CreateInstance("admin", chainId, inst); err == nil {
			t.Errorf("%s: should be rejected", name)
		}
	}

	dup := strings.Replace(varsTestChainDsl, `"name": "tplChain"`, `"name": "tplChain",
    "additionalInfo": {"instances": [{"key": "x", "enabled": true}, {"key": "x", "enabled": true}]}`, 1)
	if err := m.SaveAndLoad("admin", "tpl2", []byte(dup)); err == nil {
		t.Error("duplicate instance keys in chain DSL should be rejected")
	}
}

// TestSaveBaseInfoCarriesInstances 基础信息保存整体替换 additionalInfo，不能洗掉实例
func TestSaveBaseInfoCarriesInstances(t *testing.T) {
	m := startModule(t)
	const chainId = "tpl"
	saveChain(t, m, chainId, varsTestChainDsl)
	if err := m.CreateInstance("admin", chainId, model.ChainInstance{Key: "g1", Enabled: true, Vars: map[string]string{"limit": "9"}}); err != nil {
		t.Fatalf("CreateInstance: %v", err)
	}
	if err := m.SaveBaseInfo("admin", chainId, types.RuleChainBaseInfo{Name: "renamed", Root: true, AdditionalInfo: map[string]interface{}{"instances": []interface{}{}}}); err != nil {
		t.Fatalf("SaveBaseInfo: %v", err)
	}
	if instances := storedInstances(t, m, chainId); len(instances) != 1 || instances[0].Vars["limit"] != "9" {
		t.Errorf("base info save must keep instances, got %+v", instances)
	}
	assertInPool(t, m, "tpl@g1", true)
}

func storedDef(t *testing.T, m *Module, chainId string) types.RuleChain {
	t.Helper()
	def, err := m.GetAsRuleChain("admin", chainId)
	if err != nil {
		t.Fatalf("GetAsRuleChain(%s): %v", chainId, err)
	}
	return def
}

// TestChainSaveRebuildsRunningInstances 保存模板（链 DSL）后运行中的实例全量重建：
// 新逻辑立即对每个实例生效，参数不变
func TestChainSaveRebuildsRunningInstances(t *testing.T) {
	m := startModule(t)
	const chainId = "tpl"
	saveChain(t, m, chainId, varsTestChainDsl)
	if err := m.CreateInstance("admin", chainId, model.ChainInstance{Key: "g1", Enabled: true, Vars: map[string]string{"limit": "100"}}); err != nil {
		t.Fatalf("CreateInstance: %v", err)
	}
	if relation := runFilter(t, m, "tpl@g1", 50); relation != "False" {
		t.Fatalf("instance limit 100: value 50 -> %s, want False", relation)
	}

	// 模板改动（比较符反转）保存：实例没动过，也必须换成新逻辑
	flipped := strings.Replace(varsTestChainDsl, "msg.value > ${vars.limit}", "msg.value < ${vars.limit}", 1)
	saveChain(t, m, chainId, flipped)
	if relation := runFilter(t, m, "tpl@g1", 50); relation != "True" {
		t.Errorf("after template save: value 50 -> %s, want True (new logic must be live)", relation)
	}
	// 参数没被模板保存动过
	if insts := storedInstances(t, m, chainId); len(insts) != 1 || insts[0].Vars["limit"] != "100" {
		t.Errorf("template save must not touch instance params: %+v", insts)
	}
}

// TestTryRun 试跑：临时变量烘焙进当次运行、不落库不进引擎池、实例 id 拒绝
func TestTryRun(t *testing.T) {
	m := startModule(t)
	const chainId = "tpl"
	saveChain(t, m, chainId, topicTestChainDsl)

	msg := types.NewMsg(0, "TEST", types.JSON, types.NewMetadata(), "{}")
	out, err := m.TryRun("admin", chainId, map[string]string{"topic": "t1"}, msg)
	if err != nil {
		t.Fatalf("TryRun: %v", err)
	}
	if got := out.Metadata.GetValue("topic"); got != "t1" {
		t.Errorf("baked topic = %q, want t1", got)
	}
	// 不留痕：不建实例、不动存储（链本身是否在池由有无实例决定，与试跑无关）
	if insts := storedInstances(t, m, chainId); len(insts) != 0 {
		t.Errorf("try must not create instances: %+v", insts)
	}

	// 实例 id 不给试跑：它的取值就是实例参数，直接 execute 链id@键
	if err := m.CreateInstance("admin", chainId, model.ChainInstance{Key: "g1", Enabled: true, Vars: map[string]string{"topic": "t2"}}); err != nil {
		t.Fatalf("CreateInstance: %v", err)
	}
	if _, err := m.TryRun("admin", "tpl@g1", nil, msg); err == nil {
		t.Error("TryRun on an instance id should be rejected")
	}
}
