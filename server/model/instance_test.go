package model

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/rulego/rulego/api/types"
	"github.com/rulego/rulego/server/internal/constants"
	"github.com/rulego/rulego/utils/str"
)

// 实例 DSL 的绑定结果与引擎初始化一致：id 换成实例 id、指向原链 id 的端点路由跟着
// 改写而指向其他链的不动、参数同名覆盖缺省沿用；实例数组与下线标记不带入
func TestExpandInstanceDSL(t *testing.T) {
	chainDef := `{
	  "ruleChain": {"id": "tpl", "name": "tpl", "disabled": true,
	    "configuration": {"vars": {"limit": "5", "from": "0"}},
	    "additionalInfo": {"instances": [{"key": "g1", "enabled": true}]}},
	  "metadata": {
	    "endpoints": [{"id": "e1", "type": "endpoint/schedule", "configuration": {}, "routers": [
	      {"from": {"path": "*/5 * * * * *"}, "to": {"path": "chain:tpl:n1"}},
	      {"from": {"path": "*/7 * * * * *"}, "to": {"path": "chain:other:n1"}}
	    ]}],
	    "nodes": [{"id": "n1", "type": "log", "name": "l"}]
	  }
	}`
	out, err := ExpandInstanceDSL([]byte(chainDef), ChainInstance{Key: "g1", Vars: map[string]string{"limit": "100"}}, "tpl@g1")
	if err != nil {
		t.Fatal(err)
	}
	var def types.RuleChain
	if err := json.Unmarshal(out, &def); err != nil {
		t.Fatal(err)
	}
	if def.RuleChain.ID != "tpl@g1" || def.RuleChain.Disabled {
		t.Errorf("id=%q disabled=%v, want id=tpl@g1 disabled=false", def.RuleChain.ID, def.RuleChain.Disabled)
	}
	routers := def.Metadata.Endpoints[0].Routers
	if routers[0].To.Path != "chain:tpl@g1:n1" || routers[1].To.Path != "chain:other:n1" {
		t.Errorf("routes = [%s %s], want [chain:tpl@g1:n1 chain:other:n1]", routers[0].To.Path, routers[1].To.Path)
	}
	vars := str.ToStringMapString(def.RuleChain.Configuration[types.Vars])
	if vars["limit"] != "100" || vars["from"] != "0" {
		t.Errorf("vars = %v, want limit=100 from=0", vars)
	}
	if _, ok := def.RuleChain.AdditionalInfo[constants.KeyInstances]; ok {
		t.Error("instance list must not be carried into the expanded DSL")
	}
}

// 必填变量没值但链有默认值时实例合法（引擎缺省沿用链默认值），两边都空才拒绝
func TestValidateInstancesRequiredVarFallsBackToChainDefault(t *testing.T) {
	def := &types.RuleChain{
		RuleChain: types.RuleChainBaseInfo{
			Configuration: types.Configuration{
				types.Vars: map[string]interface{}{"from": "1"},
			},
			AdditionalInfo: map[string]interface{}{
				constants.KeyParams: map[string]interface{}{"required": []string{"from", "to"}},
			},
		},
	}
	cases := []struct {
		name    string
		vars    map[string]string
		wantErr bool
	}{
		{name: "instance provides all values", vars: map[string]string{"from": "2", "to": "9"}},
		{name: "instance omits var with chain default", vars: map[string]string{"to": "9"}},
		{name: "both default and instance empty", vars: map[string]string{}, wantErr: true},
	}
	for _, c := range cases {
		err := ValidateInstances(def, []ChainInstance{{Key: "g1", Vars: c.vars}})
		if c.wantErr {
			if err == nil || !strings.Contains(err.Error(), "missing required var") {
				t.Errorf("%s: err = %v, want missing required var", c.name, err)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: unexpected error: %v", c.name, err)
		}
	}
}
