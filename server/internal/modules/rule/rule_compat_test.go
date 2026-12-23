package rule

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/rulego/rulego/api/types"
	"github.com/rulego/rulego/server/model"
)

func TestSaveAndLoad_DraftSkipsFullBuildAndDeployValidates(t *testing.T) {
	m := startModule(t)
	// exprFilter 空 expr 在 Init 阶段失败
	badNode := `"nodes":[{"id":"n1","type":"exprFilter","configuration":{}}]`

	draft := []byte(`{"ruleChain":{"id":"draft-bad","name":"draft-bad","disabled":true},"metadata":{` + badNode + `,"connections":[]}}`)
	if err := m.SaveAndLoad("admin", "draft-bad", draft); err != nil {
		t.Fatalf("disabled draft with bad node Init should save: %v", err)
	}
	if _, ok := m.GetEngine("admin", "draft-bad"); ok {
		t.Fatal("disabled draft should not enter pool")
	}
	if err := m.Deploy("admin", "draft-bad"); err == nil {
		t.Fatal("deploying invalid chain should fail")
	}
	if _, ok := m.GetEngine("admin", "draft-bad"); ok {
		t.Fatal("failed deploy should not put chain in pool")
	}
	// 失败后存储保持 disabled
	def := storedDef(t, m, "draft-bad")
	if !def.RuleChain.Disabled {
		t.Error("failed deploy should keep stored chain disabled")
	}

	online := []byte(`{"ruleChain":{"id":"online-bad","name":"online-bad"},"metadata":{` + badNode + `,"connections":[]}}`)
	if err := m.SaveAndLoad("admin", "online-bad", online); err == nil || !strings.Contains(err.Error(), "validate chain") {
		t.Fatalf("online save with bad node Init should fail validation, err=%v", err)
	}

	unknown := []byte(`{"ruleChain":{"id":"unknown-node","name":"unknown-node","disabled":true},"metadata":{"nodes":[{"id":"n1","type":"no/such/node"}],"connections":[]}}`)
	if err := m.SaveAndLoad("admin", "unknown-node", unknown); err == nil || !strings.Contains(err.Error(), "component not found") {
		t.Fatalf("unknown node type should fail structure validation, err=%v", err)
	}
}

func TestSaveAndLoad_InstancesKeyPreservedWhenCustomValue(t *testing.T) {
	m := startModule(t)
	custom := []byte(`{
		"ruleChain": {"id": "custom-key", "name": "custom-key", "additionalInfo": {"instances": {"note": "legacy"}}},
		"metadata": {"nodes": [], "connections": []}
	}`)
	if err := m.SaveAndLoad("admin", "custom-key", custom); err != nil {
		t.Fatalf("SaveAndLoad custom key: %v", err)
	}
	got := storedDef(t, m, "custom-key")
	if got.RuleChain.AdditionalInfo["instances"] == nil {
		t.Fatal("custom non-instance instances key should be preserved")
	}
	raw, _ := json.Marshal(got.RuleChain.AdditionalInfo["instances"])
	if string(raw) != `{"note":"legacy"}` {
		t.Fatalf("custom instances value = %s", raw)
	}

	// 提交合法实例数组到已有链：沿用存储（无实例），不落库
	inject := []byte(`{
		"ruleChain": {"id": "custom-key", "name": "custom-key", "additionalInfo": {"instances": [{"key": "k1", "enabled": true}]}},
		"metadata": {"nodes": [], "connections": []}
	}`)
	if err := m.SaveAndLoad("admin", "custom-key", inject); err != nil {
		t.Fatalf("SaveAndLoad with instances on existing chain: %v", err)
	}
	got = storedDef(t, m, "custom-key")
	if len(model.ParseInstances(&got)) != 0 {
		t.Fatalf("submitted instances must not be applied to existing chain: %+v", got.RuleChain.AdditionalInfo)
	}
}

func TestRuleModule_SaveBaseInfoRejectsAtSignOnNewChain(t *testing.T) {
	m, _ := setupRuleModule(t)
	if err := m.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	err := m.SaveBaseInfo("admin", "legacy@id", types.RuleChainBaseInfo{Name: "x", Disabled: true})
	if err == nil || !strings.Contains(err.Error(), "@ is reserved") {
		t.Fatalf("new chain via /base with @ should be rejected, err=%v", err)
	}
}
