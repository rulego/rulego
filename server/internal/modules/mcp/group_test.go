package mcp

import (
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/rulego/rulego"
	"github.com/rulego/rulego/api/types"
	"github.com/rulego/rulego/server/config"
)

func TestParseToolFilter(t *testing.T) {
	tests := []struct {
		name           string
		tools          []string
		wantAllowed    map[string]bool
		wantExcluded   []string
		wantAllAllowed bool
	}{
		{
			name:           "empty means all allowed",
			tools:          []string{},
			wantAllowed:    nil,
			wantExcluded:   nil,
			wantAllAllowed: true,
		},
		{
			name:           "wildcard means all allowed",
			tools:          []string{"*"},
			wantAllowed:    nil,
			wantExcluded:   nil,
			wantAllAllowed: true,
		},
		{
			name:           "specific tools",
			tools:          []string{"save_rule_chain", "get_rule_chain"},
			wantAllowed:    map[string]bool{"save_rule_chain": true, "get_rule_chain": true},
			wantExcluded:   nil,
			wantAllAllowed: false,
		},
		{
			name:           "exclude prefix",
			tools:          []string{"*", "-test_*"},
			wantAllowed:    nil,
			wantExcluded:   []string{"test_"},
			wantAllAllowed: false,
		},
		{
			name:           "mixed include and exclude",
			tools:          []string{"save_rule_chain", "get_rule_chain", "-internal_*"},
			wantAllowed:    map[string]bool{"save_rule_chain": true, "get_rule_chain": true},
			wantExcluded:   []string{"internal_"},
			wantAllAllowed: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			allowed, excluded := parseToolFilter(tt.tools)

			if tt.wantAllAllowed {
				if allowed != nil {
					t.Errorf("parseToolFilter() allowed = %v, want nil for all allowed", allowed)
				}
				return
			}

			if len(tt.wantAllowed) > 0 {
				if len(allowed) != len(tt.wantAllowed) {
					t.Errorf("parseToolFilter() allowed count = %d, want %d", len(allowed), len(tt.wantAllowed))
				}
				for k := range tt.wantAllowed {
					if !allowed[k] {
						t.Errorf("parseToolFilter() missing allowed tool: %s", k)
					}
				}
			}

			if len(tt.wantExcluded) > 0 {
				if len(excluded) != len(tt.wantExcluded) {
					t.Errorf("parseToolFilter() excluded count = %d, want %d", len(excluded), len(tt.wantExcluded))
				}
			}
		})
	}
}

func TestIsToolAllowed(t *testing.T) {
	tests := []struct {
		name           string
		toolName       string
		allowedTools   map[string]bool
		excludedPrefix []string
		want           bool
	}{
		{
			name:           "no filter means all allowed",
			toolName:       "any_tool",
			allowedTools:   nil,
			excludedPrefix: nil,
			want:           true,
		},
		{
			name:           "in allowed list",
			toolName:       "save_rule_chain",
			allowedTools:   map[string]bool{"save_rule_chain": true, "get_rule_chain": true},
			excludedPrefix: nil,
			want:           true,
		},
		{
			name:           "not in allowed list",
			toolName:       "delete_rule_chain",
			allowedTools:   map[string]bool{"save_rule_chain": true, "get_rule_chain": true},
			excludedPrefix: nil,
			want:           false,
		},
		{
			name:           "excluded by prefix",
			toolName:       "test_chain1",
			allowedTools:   nil,
			excludedPrefix: []string{"test_"},
			want:           false,
		},
		{
			name:           "not excluded by prefix",
			toolName:       "my_chain",
			allowedTools:   nil,
			excludedPrefix: []string{"test_"},
			want:           true,
		},
		{
			name:           "in allowed but excluded",
			toolName:       "test_save",
			allowedTools:   map[string]bool{"test_save": true},
			excludedPrefix: []string{"test_"},
			want:           false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := isToolAllowed(tt.toolName, tt.allowedTools, tt.excludedPrefix)
			if got != tt.want {
				t.Errorf("isToolAllowed(%q) = %v, want %v", tt.toolName, got, tt.want)
			}
		})
	}
}

func TestContainsToolType(t *testing.T) {
	tests := []struct {
		name     string
		allowed  map[string]bool
		toolType string
		want     bool
	}{
		{
			name:     "nil means all",
			allowed:  nil,
			toolType: "rules",
			want:     true,
		},
		{
			name:     "empty means all",
			allowed:  map[string]bool{},
			toolType: "rules",
			want:     true,
		},
		{
			name:     "contains type",
			allowed:  map[string]bool{"rules": true, "components": true},
			toolType: "rules",
			want:     true,
		},
		{
			name:     "not contains type",
			allowed:  map[string]bool{"rules": true},
			toolType: "components",
			want:     false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := containsToolType(tt.allowed, tt.toolType)
			if got != tt.want {
				t.Errorf("containsToolType(%v, %q) = %v, want %v", tt.allowed, tt.toolType, got, tt.want)
			}
		})
	}
}

func TestInitGroups(t *testing.T) {
	m := New()
	m.cfg = &config.Config{
		MCP: config.MCPConfig{
			Groups: map[string]string{
				"rules":      "save_rule_chain,get_rule_chain,list_rule_chains",
				"components": "*,-test_*",
				"chains":     "*",
			},
		},
	}

	m.initGroups()

	if len(m.groups) != 3 {
		t.Errorf("initGroups() created %d groups, want 3", len(m.groups))
	}

	rulesGroup, ok := m.groups["rules"]
	if !ok {
		t.Fatal("rules group not found")
	}
	if len(rulesGroup.Tools) != 3 {
		t.Errorf("rules group has %d tools, want 3", len(rulesGroup.Tools))
	}

	componentsGroup, ok := m.groups["components"]
	if !ok {
		t.Fatal("components group not found")
	}
	if len(componentsGroup.Tools) != 2 {
		t.Errorf("components group has %d tools, want 2", len(componentsGroup.Tools))
	}
}

func TestIsGroupExists(t *testing.T) {
	m := New()
	m.groups = map[string]*MCPGroup{
		"rules":      {Name: "rules", Tools: []string{"*"}},
		"components": {Name: "components", Tools: []string{"*"}},
	}

	tests := []struct {
		name      string
		groupName string
		want      bool
	}{
		{"default always exists", "default", true},
		{"existing group", "rules", true},
		{"non-existing group", "unknown", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := m.isGroupExists(tt.groupName)
			if got != tt.want {
				t.Errorf("isGroupExists(%q) = %v, want %v", tt.groupName, got, tt.want)
			}
		})
	}
}

// getOrCreateGroupState 曾在持有写锁期间经 loadGroupTools→registerMCPTool 重入 m.mu.Lock
// （sync.RWMutex 不可重入），首个命中管理 API 工具的分组请求即自死锁并卡死整个 MCP 服务。
func TestGetOrCreateGroupStateRuleApiTools(t *testing.T) {
	m := New()
	m.cfg = &config.Config{
		MCP: config.MCPConfig{
			Enable: true,
			Groups: map[string]string{
				"manager": "preview_rule_chain,save_rule_chain,list_rule_chains,get_rule_chain,delete_rule_chain,operate_rule_chain,execute_rule_chain,list_components,get_component_doc",
			},
		},
	}
	m.initGroups()

	done := make(chan struct{})
	go func() {
		defer close(done)
		state, err := m.getOrCreateGroupState("testuser", "manager")
		if err != nil {
			t.Errorf("getOrCreateGroupState error: %v", err)
			return
		}
		if state == nil || state.mcpServer == nil {
			t.Error("getOrCreateGroupState returned nil state")
		}
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("getOrCreateGroupState did not return within 5s: m.mu re-entrant deadlock")
	}

	m.mu.RLock()
	registered := len(m.userToolDefs["testuser"])
	m.mu.RUnlock()
	if registered != 9 {
		t.Errorf("registered %d tools, want 9", registered)
	}
}

// 并发首访同一分组：锁外构建允许重复劳动，但 map 中必须只留一个实例且全员拿到同一状态。
func TestGetOrCreateGroupStateConcurrent(t *testing.T) {
	m := New()
	m.cfg = &config.Config{
		MCP: config.MCPConfig{
			Enable: true,
			Groups: map[string]string{
				"manager": "list_rule_chains,get_rule_chain",
			},
		},
	}
	m.initGroups()

	const n = 8
	var wg sync.WaitGroup
	states := make([]*userMcpState, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			s, err := m.getOrCreateGroupState("testuser", "manager")
			if err != nil {
				t.Errorf("getOrCreateGroupState error: %v", err)
				return
			}
			states[i] = s
		}(i)
	}

	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("concurrent getOrCreateGroupState did not finish within 10s")
		return
	}

	for i, s := range states {
		if s != states[0] {
			t.Fatalf("goroutine %d got different state instance", i)
		}
	}
}

type poolUserEngine struct {
	stubUserEngine
	rg *rulego.RuleGo
}

func (s *poolUserEngine) Pool() *rulego.RuleGo { return s.rg }

func groupTestChainDSL(id string) []byte {
	dsl, _ := json.Marshal(map[string]interface{}{
		"ruleChain": map[string]interface{}{
			"id":   id,
			"name": id,
			"additionalInfo": map[string]interface{}{
				"description": "test chain " + id,
			},
		},
		"metadata": map[string]interface{}{
			"nodes": []map[string]interface{}{
				{"id": "n1", "type": "jsFilter", "configuration": map[string]interface{}{"jsScript": "return true;"}},
			},
			"connections": []interface{}{},
		},
	})
	return dsl
}

func newGroupToolsTestModule(t *testing.T, groups map[string]string, chainIDs ...string) *Module {
	t.Helper()
	ruleConfig := rulego.NewConfig()
	rg := rulego.NewRuleGo()
	for _, id := range chainIDs {
		if _, err := rg.New(id, groupTestChainDSL(id), rulego.WithConfig(ruleConfig)); err != nil {
			t.Fatalf("create chain %q: %v", id, err)
		}
	}
	m := New()
	m.cfg = &config.Config{MCP: config.MCPConfig{Enable: true, Groups: groups}}
	m.initGroups()
	m.engineMgr = &stubEngineManager{ue: &poolUserEngine{
		stubUserEngine: stubUserEngine{ruleConfig: ruleConfig},
		rg:             rg,
	}}
	return m
}

func groupToolNames(t *testing.T, m *Module, groupName string) map[string]bool {
	t.Helper()
	state, err := m.getOrCreateGroupState("testuser", groupName)
	if err != nil {
		t.Fatalf("getOrCreateGroupState(%q): %v", groupName, err)
	}
	names := make(map[string]bool)
	for name := range state.mcpServer.ListTools() {
		names[name] = true
	}
	return names
}

func TestLoadGroupToolsKeywords(t *testing.T) {
	m := newGroupToolsTestModule(t, map[string]string{
		"g_rules":           "rules",
		"g_rules_no_delete": "rules,-delete_rule_chain",
		"g_chains":          "chains",
		"g_components":      "components",
		"g_doc_example":     "components,chains,-_*Filter,-_assistant",
		"g_filter_exclude":  "components,-*Filter",
		"g_named":           "list_rule_chains,get_rule_chain,temperature_alert",
		"g_named_component": "exec",
		"g_star":            "*",
	}, "temperature_alert", "humidity_monitor", "_assistant")

	rules := groupToolNames(t, m, "g_rules")
	expectedRuleTools := []string{
		"list_rule_chains", "get_rule_chain", "preview_rule_chain", "save_rule_chain",
		"delete_rule_chain", "operate_rule_chain", "execute_rule_chain",
		"list_components", "get_component_doc",
	}
	for _, name := range expectedRuleTools {
		if !rules[name] {
			t.Errorf("g_rules missing %s", name)
		}
	}
	if len(rules) != len(expectedRuleTools) {
		t.Errorf("g_rules registered %d tools, want %d: %v", len(rules), len(expectedRuleTools), rules)
	}
	if rules["jsFilter"] || rules["temperature_alert"] {
		t.Errorf("g_rules should not expose component/chain tools: %v", rules)
	}

	rulesNoDelete := groupToolNames(t, m, "g_rules_no_delete")
	if rulesNoDelete["delete_rule_chain"] {
		t.Error("g_rules_no_delete should exclude delete_rule_chain")
	}
	if !rulesNoDelete["list_rule_chains"] {
		t.Error("g_rules_no_delete missing list_rule_chains")
	}

	chains := groupToolNames(t, m, "g_chains")
	for _, name := range []string{"temperature_alert", "humidity_monitor", "_assistant"} {
		if !chains[name] {
			t.Errorf("g_chains missing %s", name)
		}
	}
	if len(chains) != 3 {
		t.Errorf("g_chains registered %d tools, want 3: %v", len(chains), chains)
	}

	components := groupToolNames(t, m, "g_components")
	if !components["jsFilter"] || !components["exec"] {
		t.Errorf("g_components missing expected component tools: %v", components)
	}
	if components["list_rule_chains"] || components["temperature_alert"] {
		t.Errorf("g_components should not expose rule/chain tools: %v", components)
	}

	docExample := groupToolNames(t, m, "g_doc_example")
	if !docExample["exec"] || !docExample["temperature_alert"] || !docExample["humidity_monitor"] {
		t.Errorf("g_doc_example missing expected tools: %v", docExample)
	}
	if docExample["_assistant"] {
		t.Errorf("g_doc_example should exclude _assistant chain: %v", docExample)
	}
	if docExample["list_rule_chains"] {
		t.Errorf("g_doc_example should not expose rule tools: %v", docExample)
	}

	filterExclude := groupToolNames(t, m, "g_filter_exclude")
	if filterExclude["jsFilter"] || filterExclude["fieldFilter"] || filterExclude["groupFilter"] {
		t.Errorf("g_filter_exclude should exclude *Filter components: %v", filterExclude)
	}
	if !filterExclude["exec"] {
		t.Errorf("g_filter_exclude missing exec: %v", filterExclude)
	}

	named := groupToolNames(t, m, "g_named")
	for _, name := range []string{"list_rule_chains", "get_rule_chain", "temperature_alert"} {
		if !named[name] {
			t.Errorf("g_named missing %s", name)
		}
	}
	if len(named) != 3 {
		t.Errorf("g_named registered %d tools, want 3: %v", len(named), named)
	}

	namedComponent := groupToolNames(t, m, "g_named_component")
	if len(namedComponent) != 1 || !namedComponent["exec"] {
		t.Errorf("g_named_component = %v, want only exec", namedComponent)
	}

	star := groupToolNames(t, m, "g_star")
	for _, name := range []string{"list_rule_chains", "jsFilter", "temperature_alert", "_assistant"} {
		if !star[name] {
			t.Errorf("g_star missing %s", name)
		}
	}
}

func TestSyncChainToGroupsCategory(t *testing.T) {
	m := newGroupToolsTestModule(t, map[string]string{
		"g_chains":     "chains",
		"g_chains_wo":  "chains,-_assistant",
		"g_named":      "new_chain",
		"g_rules":      "rules",
		"g_components": "components",
	}, "temperature_alert")

	for _, group := range []string{"g_chains", "g_chains_wo", "g_named", "g_rules", "g_components"} {
		groupToolNames(t, m, group)
	}

	newChain := types.RuleChain{RuleChain: types.RuleChainBaseInfo{
		ID:             "new_chain",
		Name:           "new_chain",
		AdditionalInfo: map[string]interface{}{"description": "new chain"},
	}}
	m.syncChainToGroups("testuser", "new_chain", newChain)

	assistant := types.RuleChain{RuleChain: types.RuleChainBaseInfo{
		ID:             "_assistant",
		Name:           "_assistant",
		AdditionalInfo: map[string]interface{}{"description": "assistant"},
	}}
	m.syncChainToGroups("testuser", "_assistant", assistant)

	if !groupToolNames(t, m, "g_chains")["new_chain"] {
		t.Error("g_chains should receive synced chain new_chain")
	}
	if !groupToolNames(t, m, "g_chains")["_assistant"] {
		t.Error("g_chains should receive synced chain _assistant")
	}
	if groupToolNames(t, m, "g_chains_wo")["_assistant"] {
		t.Error("g_chains_wo should not receive excluded chain _assistant")
	}
	if !groupToolNames(t, m, "g_named")["new_chain"] {
		t.Error("g_named should receive explicitly named chain new_chain")
	}
	if groupToolNames(t, m, "g_named")["_assistant"] {
		t.Error("g_named should not receive unnamed chain _assistant")
	}
	if groupToolNames(t, m, "g_rules")["new_chain"] {
		t.Error("g_rules should not receive chain tools")
	}
	if groupToolNames(t, m, "g_components")["new_chain"] {
		t.Error("g_components should not receive chain tools")
	}
}
