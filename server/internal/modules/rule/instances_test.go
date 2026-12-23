package rule

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rulego/rulego/api/types"
	rulegoengine "github.com/rulego/rulego/engine"
	"github.com/rulego/rulego/server/app"
	"github.com/rulego/rulego/server/config"
	"github.com/rulego/rulego/server/internal/runlogutil"
	"github.com/rulego/rulego/server/model"
	"github.com/rulego/rulego/server/services"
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

// saveLegacyChain 直接写存储并部署，模拟历史上含 @ 的链 id
func saveLegacyChain(t *testing.T, m *Module, chainId, dsl string) {
	t.Helper()
	ue, err := m.getUserEngine("admin")
	if err != nil {
		t.Fatalf("getUserEngine: %v", err)
	}
	var rc types.RuleChain
	if err := json.Unmarshal([]byte(dsl), &rc); err != nil {
		t.Fatalf("unmarshal legacy chain: %v", err)
	}
	rc.RuleChain.ID = chainId
	b, err := json.Marshal(rc)
	if err != nil {
		t.Fatal(err)
	}
	if err := ue.RuleStore().Save("admin", chainId, b); err != nil {
		t.Fatalf("save legacy chain %s: %v", chainId, err)
	}
	if err := m.Deploy("admin", chainId); err != nil {
		t.Fatalf("deploy legacy chain %s: %v", chainId, err)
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

// assertDefaultExecutor 池里按链 id 常驻的是默认执行器：在线、端点关闭
func assertDefaultExecutor(t *testing.T, m *Module, chainId string) {
	t.Helper()
	re, ok := m.GetEngine("admin", chainId)
	if !ok {
		t.Fatalf("default executor %s not in pool", chainId)
	}
	if eng, ok := re.(*rulegoengine.RuleEngine); !ok || eng.Config.EndpointEnabled {
		t.Errorf("engine %s should be the default executor with endpoints disabled", chainId)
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

// TestInstanceLifecycle 普通链→首个实例后链本身换成默认执行器→参数生效→启停→更新→删光后恢复普通链
func TestInstanceLifecycle(t *testing.T) {
	m := startModule(t)
	const chainId = "tpl"
	saveChain(t, m, chainId, varsTestChainDsl)
	assertInPool(t, m, chainId, true)

	if err := m.CreateInstance("admin", chainId, model.ChainInstance{Key: "g1", Enabled: true, Vars: map[string]string{"limit": "10"}}); err != nil {
		t.Fatalf("CreateInstance: %v", err)
	}
	assertDefaultExecutor(t, m, chainId)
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
	if err := m.CreateInstances("admin", chainId, []model.ChainInstance{{Key: "1-10", Enabled: true}, {Key: "11-20", Enabled: true}}); err != nil {
		t.Fatalf("CreateInstances: %v", err)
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

	// 同一条链里另有一条 id 以 链id@ 开头的历史普通链，不能被误停
	saveLegacyChain(t, m, "tpl@plain", varsTestChainDsl)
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
	assertDefaultExecutor(t, m, chainId)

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
	if !strings.Contains(err.Error(), "instance g1") {
		t.Errorf("error must name the failed instance key: %v", err)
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

// TestCreateInstances 批量新建实例：整批生效或整批拒绝（键重复、与已有链重名），
// 不改变链的上线状态
func TestCreateInstances(t *testing.T) {
	m := startModule(t)
	const chainId = "tpl"
	saveChain(t, m, chainId, varsTestChainDsl)

	batch := []model.ChainInstance{
		{Key: "1-10", Enabled: true, Vars: map[string]string{"limit": "10"}},
		{Key: "11-20", Enabled: false},
	}
	if err := m.CreateInstances("admin", chainId, batch); err != nil {
		t.Fatalf("CreateInstances: %v", err)
	}
	assertInPool(t, m, "tpl@1-10", true)
	assertInPool(t, m, "tpl@11-20", false)
	assertDefaultExecutor(t, m, chainId)
	if instances := storedInstances(t, m, chainId); len(instances) != 2 || instances[1].Name != "11-20" {
		t.Errorf("stored instances = %+v, want 2 with name defaulting to key", instances)
	}

	// 键与现有实例重复：整批拒绝，批里的新键也不落库
	if err := m.CreateInstances("admin", chainId, []model.ChainInstance{{Key: "1-10"}, {Key: "21-30"}}); err == nil {
		t.Error("duplicated key should reject the whole batch")
	}
	assertInPool(t, m, "tpl@21-30", false)

	// 实例运行 id 与已有链同名：引擎池是同一个命名空间
	saveLegacyChain(t, m, "tpl@41-50", varsTestChainDsl)
	if err := m.CreateInstances("admin", chainId, []model.ChainInstance{{Key: "41-50"}}); err == nil {
		t.Error("instance id conflicting with an existing chain should be rejected")
	}
	if instances := storedInstances(t, m, chainId); len(instances) != 2 {
		t.Errorf("a rejected batch must not change instances, got %+v", instances)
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

// TestInstanceEditKeepsChainOffline 链下线时增改实例不隐式上线整条链，
// 只有 OperateInstance(start) 才显式上线
func TestInstanceEditKeepsChainOffline(t *testing.T) {
	m := startModule(t)
	const chainId = "tpl"
	saveChain(t, m, chainId, varsTestChainDsl)
	if err := m.Undeploy("admin", chainId); err != nil {
		t.Fatalf("Undeploy: %v", err)
	}
	assertInPool(t, m, chainId, false)

	// 链下线时新增 enabled 实例：链保持下线，实例不启动
	if err := m.CreateInstance("admin", chainId, model.ChainInstance{Key: "g1", Enabled: true, Vars: map[string]string{"limit": "10"}}); err != nil {
		t.Fatalf("CreateInstance: %v", err)
	}
	if !storedDef(t, m, chainId).RuleChain.Disabled {
		t.Error("CreateInstance must not bring a disabled chain online")
	}
	assertInPool(t, m, "tpl@g1", false)
	assertInPool(t, m, chainId, false)

	// 更新实例为 enabled 同样不上线
	if err := m.UpdateInstance("admin", chainId, "g1", model.ChainInstance{Key: "g1", Enabled: true, Vars: map[string]string{"limit": "20"}}); err != nil {
		t.Fatalf("UpdateInstance: %v", err)
	}
	if !storedDef(t, m, chainId).RuleChain.Disabled {
		t.Error("UpdateInstance must not bring a disabled chain online")
	}
	assertInPool(t, m, "tpl@g1", false)

	// start 显式上线：链恢复运行，enabled 实例一起启动
	if err := m.OperateInstance("admin", chainId, "g1", "start"); err != nil {
		t.Fatalf("OperateInstance(start): %v", err)
	}
	if storedDef(t, m, chainId).RuleChain.Disabled {
		t.Error("OperateInstance(start) should bring the chain online")
	}
	assertInPool(t, m, "tpl@g1", true)

	// 再下线后批量新建 enabled 实例同样不上线：启停标记保留，链上线后一起启动
	if err := m.Undeploy("admin", chainId); err != nil {
		t.Fatalf("Undeploy: %v", err)
	}
	if err := m.CreateInstances("admin", chainId, []model.ChainInstance{{Key: "41-50", Enabled: true}}); err != nil {
		t.Fatalf("CreateInstances: %v", err)
	}
	if !storedDef(t, m, chainId).RuleChain.Disabled {
		t.Error("CreateInstances must not bring a disabled chain online")
	}
	assertInPool(t, m, "tpl@41-50", false)
	if inst, ok := model.FindInstance(storedInstances(t, m, chainId), "41-50"); !ok || !inst.Enabled {
		t.Errorf("instance should keep its enabled flag, got %+v", inst)
	}
	if err := m.Deploy("admin", chainId); err != nil {
		t.Fatalf("Deploy: %v", err)
	}
	assertInPool(t, m, "tpl@41-50", true)
}

// TestInstancedChainRunsByChainId 带实例的链按链 id 照常可执行：承接的是池里的默认
// 执行器，用链默认值，与实例互不影响；链下线后默认执行器与实例一并出池
func TestInstancedChainRunsByChainId(t *testing.T) {
	m := startModule(t)
	const chainId = "tpl"
	saveChain(t, m, chainId, varsTestChainDsl)
	if err := m.CreateInstance("admin", chainId, model.ChainInstance{Key: "g1", Enabled: true, Vars: map[string]string{"limit": "100"}}); err != nil {
		t.Fatalf("CreateInstance: %v", err)
	}
	assertDefaultExecutor(t, m, chainId)

	// 链默认值 limit=5：50 > 5；实例按自己的 limit=100 判定
	if relation := runFilter(t, m, chainId, 50); relation != "True" {
		t.Errorf("execute by chain id: value 50 -> %s, want True (chain default limit 5)", relation)
	}
	if relation := runFilter(t, m, "tpl@g1", 50); relation != "False" {
		t.Errorf("instance limit 100: value 50 -> %s, want False", relation)
	}
	// REST、MCP 走的模块入口同样通
	msg := types.NewMsg(0, "TEST", types.JSON, types.NewMetadata(), `{"value":50}`)
	if err := m.ExecuteAndWait("admin", chainId, msg); err != nil {
		t.Fatalf("ExecuteAndWait(%s): %v", chainId, err)
	}
	if err := m.Execute("admin", chainId, msg); err != nil {
		t.Fatalf("Execute(%s): %v", chainId, err)
	}

	// 下线后 not found：未上线不能调试
	if err := m.Undeploy("admin", chainId); err != nil {
		t.Fatalf("Undeploy: %v", err)
	}
	assertInPool(t, m, chainId, false)
	err := m.ExecuteAndWait("admin", chainId, msg)
	if err == nil || !strings.Contains(err.Error(), "not found") {
		t.Errorf("offline instanced chain should be not found, got %v", err)
	}
}

// TestInstancedChainSavesKeepInstances 带实例的链改基础信息、链配置都落在存储 DSL 上：
// 池里的默认执行器拿的是剥掉实例的定义，改它会把实例洗掉；改完在跑的实例按新定义重建
func TestInstancedChainSavesKeepInstances(t *testing.T) {
	m := startModule(t)
	const chainId = "tpl"
	saveChain(t, m, chainId, varsTestChainDsl)
	if err := m.CreateInstance("admin", chainId, model.ChainInstance{Key: "g1", Enabled: true, Vars: map[string]string{"limit": "100"}}); err != nil {
		t.Fatalf("CreateInstance: %v", err)
	}

	if err := m.SaveBaseInfo("admin", chainId, types.RuleChainBaseInfo{
		Name:          "renamed",
		Root:          true,
		Configuration: types.Configuration{types.Vars: map[string]interface{}{"limit": "5"}},
	}); err != nil {
		t.Fatalf("SaveBaseInfo: %v", err)
	}
	if instances := storedInstances(t, m, chainId); len(instances) != 1 || instances[0].Key != "g1" {
		t.Fatalf("instances after SaveBaseInfo = %+v, want g1 kept", instances)
	}
	ue, _ := m.getUserEngine("admin")
	re, ok := ue.GetEngine("tpl@g1")
	if !ok {
		t.Fatal("instance must keep running after SaveBaseInfo")
	}
	if def := re.Definition(); def.RuleChain.Name != "renamed" {
		t.Errorf("running instance name = %q, want renamed (rebuilt with the new base info)", def.RuleChain.Name)
	}

	if err := m.SaveConfiguration("admin", chainId, types.Vars, map[string]interface{}{"limit": "200"}); err != nil {
		t.Fatalf("SaveConfiguration: %v", err)
	}
	if instances := storedInstances(t, m, chainId); len(instances) != 1 || instances[0].Key != "g1" {
		t.Fatalf("instances after SaveConfiguration = %+v, want g1 kept", instances)
	}
	// 默认执行器按新的链默认值（200）判定：150 不再大于阈值
	assertDefaultExecutor(t, m, chainId)
	if relation := runFilter(t, m, chainId, 150); relation != "False" {
		t.Errorf("after SaveConfiguration: value 150 -> %s, want False (new default limit 200)", relation)
	}
	// 实例参数不被链默认值覆盖：实例仍是 limit=100，150 大于它
	if relation := runFilter(t, m, "tpl@g1", 150); relation != "True" {
		t.Errorf("instance limit 100: value 150 -> %s, want True", relation)
	}
}

// globalTestChainDsl 引用 ${global.threshold} 的链
const globalTestChainDsl = `{
  "ruleChain": {"id": "tpl", "name": "tplChain"},
  "metadata": {
    "firstNodeIndex": 0,
    "nodes": [
      {"id": "n1", "type": "exprFilter", "name": "f", "configuration": {"expr": "msg.value > ${global.threshold}"}}
    ]
  }
}`

// TestInstancedChainGlobalReloadKeepsEndpointsOff 改 global 触发的重载带着用户的引擎配置
// （端点开着），默认执行器重载后端点必须保持关闭，否则会和实例重复触发
func TestInstancedChainGlobalReloadKeepsEndpointsOff(t *testing.T) {
	m := startModule(t)
	const chainId = "tpl"
	m.engine.PropagateGlobal(map[string]string{"threshold": "5"}, []string{"threshold"})
	saveChain(t, m, chainId, globalTestChainDsl)
	if err := m.CreateInstance("admin", chainId, model.ChainInstance{Key: "g1", Enabled: true}); err != nil {
		t.Fatalf("CreateInstance: %v", err)
	}

	m.engine.PropagateGlobal(map[string]string{"threshold": "9"}, []string{"threshold"})
	assertDefaultExecutor(t, m, chainId)
	if relation := runFilter(t, m, chainId, 7); relation != "False" {
		t.Errorf("after global reload: value 7 -> %s, want False (threshold 9)", relation)
	}
}

// capturingRunLog 截获运行记录回调里的链 id
type capturingRunLog struct {
	mu  sync.Mutex
	ids []string
}

func (c *capturingRunLog) SaveRunLog(_ string, _ types.RuleContext, snapshot types.RuleChainRunSnapshot, _ runlogutil.Level, _ string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ids = append(c.ids, snapshot.RuleChain.RuleChain.ID)
	return nil
}

func (c *capturingRunLog) List(string, string, time.Time, time.Time, int, int) ([]model.Event, int, error) {
	return nil, 0, nil
}
func (c *capturingRunLog) Get(string, string) (model.Event, error) { return model.Event{}, nil }
func (c *capturingRunLog) Delete(string, string) error             { return nil }
func (c *capturingRunLog) DeleteByChainId(string, string) error    { return nil }

func (c *capturingRunLog) recorded() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.ids...)
}

// startModuleWithRunLog 开启运行记录并截获回调的模块实例
func startModuleWithRunLog(t *testing.T) (*Module, *capturingRunLog) {
	t.Helper()
	capture := &capturingRunLog{}
	m, _ := setupRuleModuleWith(t, func(cfg *config.Config, container *app.Container) {
		cfg.RunLogMode = "summary"
		if err := container.Register(services.KeyRunLogService, services.RunLogService(capture)); err != nil {
			t.Fatalf("register run log service: %v", err)
		}
	})
	t.Cleanup(func() { m.Stop(context.Background()) })
	if err := m.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	return m, capture
}

// TestTryRunArchivesRunLogUnderChain 试跑引擎的 id 每次都是新的，运行记录要归档回
// 链 id：按引擎 id 落库就成了链的运行记录列表永远查不到的记录
func TestTryRunArchivesRunLogUnderChain(t *testing.T) {
	m, capture := startModuleWithRunLog(t)
	const chainId = "tpl"
	saveChain(t, m, chainId, varsTestChainDsl)
	msg := types.NewMsg(0, "TEST", types.JSON, types.NewMetadata(), `{"value":1}`)

	if _, err := m.TryRun("admin", chainId, nil, msg); err != nil {
		t.Fatalf("TryRun: %v", err)
	}
	// 对照：池内引擎（链在线且无实例）的记录本来就是链 id
	if err := m.ExecuteAndWait("admin", chainId, msg); err != nil {
		t.Fatalf("ExecuteAndWait: %v", err)
	}

	deadline := time.Now().Add(3 * time.Second)
	for len(capture.recorded()) < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if ids := capture.recorded(); len(ids) != 2 || ids[0] != chainId || ids[1] != chainId {
		t.Errorf("run log chain ids = %v, want [%s %s] (try run archived under the chain)", ids, chainId, chainId)
	}
}

// TestListInstancesPaged 分页、keywords 过滤、全量口径统计与 size 上限；
// 列表按 key 数字感知排序（g2 在 g10 前）
func TestListInstancesPaged(t *testing.T) {
	m := startModule(t)
	const chainId = "tpl"
	saveChain(t, m, chainId, varsTestChainDsl)
	// 插入顺序故意乱；g1 启用会跑起来，其余停用
	first := []model.ChainInstance{
		{Key: "g10", Enabled: false},
		{Key: "g1", Enabled: true, Vars: map[string]string{"limit": "10"}},
		{Key: "alpha", Name: "Alpha One", Enabled: false},
		{Key: "g2", Name: "beta", Enabled: false},
	}
	for _, inst := range first {
		if err := m.CreateInstance("admin", chainId, inst); err != nil {
			t.Fatalf("CreateInstance(%s): %v", inst.Key, err)
		}
	}
	keys := func(res model.InstanceListResult) []string {
		out := make([]string, 0, len(res.Items))
		for _, s := range res.Items {
			out = append(out, s.Key)
		}
		return out
	}

	// 不分页返回全部，按 key 数字感知排序
	res, err := m.ListInstancesPaged("admin", chainId, 1, 0, "")
	if err != nil {
		t.Fatalf("ListInstancesPaged: %v", err)
	}
	wantOrder := []string{"alpha", "g1", "g2", "g10"}
	if got := keys(res); !reflect.DeepEqual(got, wantOrder) {
		t.Errorf("items order = %v, want %v", got, wantOrder)
	}
	if res.Total != 4 || res.Size != 0 || res.Page != 1 {
		t.Errorf("no-pagination result = page %d size %d total %d, want 1/0/4", res.Page, res.Size, res.Total)
	}
	if res.RunningTotal != 1 || res.StoppedTotal != 3 {
		t.Errorf("counts = running %d stopped %d, want 1/3", res.RunningTotal, res.StoppedTotal)
	}

	// 分页：每页 2 条，页内顺序保持；total 不随页变化
	res, err = m.ListInstancesPaged("admin", chainId, 2, 2, "")
	if err != nil {
		t.Fatalf("ListInstancesPaged(page 2): %v", err)
	}
	if got := keys(res); !reflect.DeepEqual(got, []string{"g2", "g10"}) {
		t.Errorf("page 2 items = %v, want [g2 g10]", got)
	}
	if res.Total != 4 {
		t.Errorf("page 2 total = %d, want 4", res.Total)
	}

	// page 超界返回空 items（不是 nil），统计仍是全量口径
	res, err = m.ListInstancesPaged("admin", chainId, 3, 2, "")
	if err != nil {
		t.Fatalf("ListInstancesPaged(page overflow): %v", err)
	}
	if res.Items == nil || len(res.Items) != 0 {
		t.Errorf("page overflow items = %+v, want empty non-nil slice", res.Items)
	}
	if res.Total != 4 || res.RunningTotal != 1 || res.StoppedTotal != 3 {
		t.Errorf("page overflow counts = total %d running %d stopped %d, want 4/1/3", res.Total, res.RunningTotal, res.StoppedTotal)
	}

	// keywords 不区分大小写，键与名都参与匹配；统计字段不受过滤影响
	res, err = m.ListInstancesPaged("admin", chainId, 1, 0, "BETA")
	if err != nil {
		t.Fatalf("ListInstancesPaged(keywords): %v", err)
	}
	if got := keys(res); !reflect.DeepEqual(got, []string{"g2"}) {
		t.Errorf("keywords=BETA items = %v, want [g2]", got)
	}
	if res.Total != 1 || res.RunningTotal != 1 || res.StoppedTotal != 3 {
		t.Errorf("keywords counts = total %d running %d stopped %d, want 1/1/3", res.Total, res.RunningTotal, res.StoppedTotal)
	}
	res, _ = m.ListInstancesPaged("admin", chainId, 1, 0, "alpha")
	if got := keys(res); !reflect.DeepEqual(got, []string{"alpha"}) {
		t.Errorf("keywords=alpha items = %v, want [alpha]", got)
	}

	// 过滤 + 分页叠加：过滤后共 3 条（g1/g2/g10），第 2 页只剩 g10
	res, _ = m.ListInstancesPaged("admin", chainId, 2, 2, "g")
	if got := keys(res); !reflect.DeepEqual(got, []string{"g10"}) {
		t.Errorf("keywords=g page 2 items = %v, want [g10]", got)
	}
	if res.Total != 3 {
		t.Errorf("keywords=g total = %d, want 3", res.Total)
	}

	// size 超上限钳到 MaxInstancePageSize
	res, _ = m.ListInstancesPaged("admin", chainId, 1, model.MaxInstancePageSize+1, "")
	if res.Size != model.MaxInstancePageSize || len(res.Items) != 4 {
		t.Errorf("oversize result = size %d items %d, want size %d items 4", res.Size, len(res.Items), model.MaxInstancePageSize)
	}

	// 旧接口同源：返回全部且已排序
	items, err := m.ListInstances("admin", chainId)
	if err != nil {
		t.Fatalf("ListInstances: %v", err)
	}
	for i, s := range items {
		if s.Key != wantOrder[i] {
			t.Errorf("ListInstances[%d] = %s, want %s", i, s.Key, wantOrder[i])
		}
	}
}

// TestCompareNatural 数字感知比较：数字段按数值比，不按字典序
func TestCompareNatural(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"g2", "g10", -1},
		{"g10", "g2", 1},
		{"1-10", "2-3", -1},
		{"alpha", "g1", -1},
		{"a2b", "a10b", -1},
		{"x2y", "x2z", -1},
		{"abc", "abc", 0},
		{"01", "1", 0}, // 数值相等视为相同，稳定性交给排序
		{"", "a", -1},
		{"a", "", 1},
		// 大数不溢出：按长度比较
		{"99999999999999999999", "100000000000000000", 1},
	}
	for _, c := range cases {
		if got := compareNatural(c.a, c.b); got != c.want {
			t.Errorf("compareNatural(%q, %q) = %d, want %d", c.a, c.b, got, c.want)
		}
	}
}
