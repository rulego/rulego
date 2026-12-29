// Package mcp MCP 端点分组逻辑
package mcp

import (
	"context"
	"net/http"
	"strings"

	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/rulego/rulego/engine"
	"github.com/rulego/rulego/utils/str"
)

// MCPGroup MCP 工具分组
type MCPGroup struct {
	Name        string
	Description string
	Tools       []string // 包含的工具列表，支持 *、类别关键字和 -排除模式
}

// userMcpState 在 module.go 中定义，group 复用同一类型

// initGroups 初始化分组配置
func (m *Module) initGroups() {
	if m.cfg.MCP.Groups == nil {
		return
	}
	for name, toolsStr := range m.cfg.MCP.Groups {
		tools := strings.Split(toolsStr, ",")
		m.groups[name] = &MCPGroup{
			Name:  name,
			Tools: tools,
		}
	}
}

// getOrCreateGroupState 获取或创建用户的分组 MCP 状态
func (m *Module) getOrCreateGroupState(username, groupName string) (*userMcpState, error) {
	key := username + ":" + groupName

	m.mu.RLock()
	if state, ok := m.groupUsers[key]; ok {
		m.mu.RUnlock()
		return state, nil
	}
	m.mu.RUnlock()

	// 锁外构建并装载工具：loadGroupTools→registerMCPTool 内部要拿 m.mu，
	// 持写锁调用会自死锁（sync.RWMutex 不可重入）。
	// 并发首访可能重复构建，输的一方整体丢弃，map 里只会留下构建完整的状态。
	state := m.buildGroupState(username, groupName)

	m.mu.Lock()
	if existing, ok := m.groupUsers[key]; ok {
		m.mu.Unlock()
		return existing, nil
	}
	m.groupUsers[key] = state
	m.mu.Unlock()

	return state, nil
}

// buildGroupState 构建分组 MCP 状态并装载该组的全部工具
func (m *Module) buildGroupState(username, groupName string) *userMcpState {
	apiKey := m.cfg.GetApiKeyByUsername(username)
	mcpServer := mcpserver.NewMCPServer("RuleGo MCP Server - "+groupName, "1.0.0")
	httpServer := mcpserver.NewStreamableHTTPServer(mcpServer,
		mcpserver.WithEndpointPath("/api/v1/mcp/"+apiKey+"/group/"+groupName),
	)

	state := &userMcpState{
		mcpServer:  mcpServer,
		httpServer: httpServer,
	}

	m.loadGroupTools(state, username, groupName)

	return state
}

// HandleGroupMCP 处理分组 MCP StreamableHTTP 请求（GET/POST/DELETE）
func (m *Module) HandleGroupMCP(username, groupName string, w http.ResponseWriter, r *http.Request) error {
	if !m.cfg.MCP.Enable {
		w.WriteHeader(http.StatusNotImplemented)
		w.Write([]byte("MCP is disabled"))
		return nil
	}

	if !m.isGroupExists(groupName) {
		w.WriteHeader(http.StatusNotFound)
		w.Write([]byte("Group not found: " + groupName))
		return nil
	}

	state, err := m.getOrCreateGroupState(username, groupName)
	if err != nil {
		return err
	}

	ctx := mcpContextWithValues(r.Context(), username, groupName)
	state.httpServer.ServeHTTP(w, r.WithContext(ctx))
	return nil
}

// isGroupExists 检查分组是否存在
func (m *Module) isGroupExists(groupName string) bool {
	if groupName == "default" {
		return true
	}
	_, ok := m.groups[groupName]
	return ok
}

// loadGroupTools 加载分组工具
func (m *Module) loadGroupTools(state *userMcpState, username, groupName string) {
	group, ok := m.groups[groupName]
	if !ok {
		return
	}

	// 解析工具过滤规则
	allowedTools, excludedPatterns := parseToolFilter(group.Tools)

	// 加载规则链管理 API 工具
	if containsToolType(allowedTools, toolCategoryRules) || hasRuleApiTools(allowedTools) {
		m.addGroupRuleApiTools(state.mcpServer, username, allowedTools, excludedPatterns)
	}

	// 加载组件工具：显式工具名可能是组件名也可能是规则链 ID，两类都要尝试
	if containsToolType(allowedTools, toolCategoryComponents) || hasNamedTool(allowedTools) {
		m.addGroupComponentTools(state.mcpServer, username, allowedTools, excludedPatterns)
	}

	// 加载规则链工具
	if containsToolType(allowedTools, toolCategoryChains) || hasNamedTool(allowedTools) {
		m.addGroupChainTools(state.mcpServer, username, allowedTools, excludedPatterns)
	}
}

// addGroupRuleApiTools 添加分组的规则链管理 API 工具
func (m *Module) addGroupRuleApiTools(mcpServer *mcpserver.MCPServer, username string, allowedTools map[string]bool, excludedPatterns []string) {
	for _, tool := range ruleApiTools {
		if isToolAllowedFor(toolCategoryRules, tool.name, allowedTools, excludedPatterns) {
			tool.addFunc(m, mcpServer, username)
		}
	}
}

var ruleApiTools = []struct {
	name    string
	addFunc func(*Module, *mcpserver.MCPServer, string)
}{
	{"list_rule_chains", (*Module).addListRuleChainsTool},
	{"get_rule_chain", (*Module).addGetRuleChainTool},
	{"preview_rule_chain", (*Module).addPreviewRuleChainTool},
	{"save_rule_chain", (*Module).addSaveRuleChainTool},
	{"delete_rule_chain", (*Module).addDeleteRuleChainTool},
	{"operate_rule_chain", (*Module).addOperateRuleChainTool},
	{"execute_rule_chain", (*Module).addExecuteRuleChainTool},
	{"list_components", (*Module).addListComponentsTool},
	{"get_component_doc", (*Module).addGetComponentDocTool},
}

// addGroupComponentTools 添加分组的组件工具
func (m *Module) addGroupComponentTools(mcpServer *mcpserver.MCPServer, username string, allowedTools map[string]bool, excludedPatterns []string) {
	if m.engineMgr == nil {
		return
	}
	ue, err := m.engineMgr.GetOrCreate(username)
	if err != nil || ue == nil {
		return
	}
	components := ue.RuleConfig().ComponentsRegistry.GetComponentForms()
	for name, component := range components {
		if isToolAllowedFor(toolCategoryComponents, name, allowedTools, excludedPatterns) {
			m.addToolsFromComponent(mcpServer, name, component)
		}
	}
}

// addGroupChainTools 添加分组的规则链工具
func (m *Module) addGroupChainTools(mcpServer *mcpserver.MCPServer, username string, allowedTools map[string]bool, excludedPatterns []string) {
	if m.engineMgr == nil {
		return
	}
	ue, err := m.engineMgr.GetOrCreate(username)
	if err != nil || ue == nil {
		return
	}
	ruleGo := ue.Pool()
	if ruleGo == nil {
		return
	}
	pool := ruleGo.Pool()
	if pool == nil {
		return
	}
	pool.Range(func(key, value any) bool {
		if item, ok := value.(*engine.RuleEngine); ok {
			id := str.ToString(key)
			if isToolAllowedFor(toolCategoryChains, id, allowedTools, excludedPatterns) {
				def := item.Definition()
				m.addToolsFromChain(mcpServer, id, def)
			}
		}
		return true
	})
}

// parseToolFilter 解析工具过滤规则。
// allowedTools 为 nil 表示未限定允许名单（空配置、仅排除或包含 "*"），excludedPatterns 始终生效。
func parseToolFilter(tools []string) (map[string]bool, []string) {
	if len(tools) == 0 {
		return nil, nil
	}

	allowedTools := make(map[string]bool)
	var excludedPatterns []string
	hasWildcard := false

	for _, tool := range tools {
		tool = strings.TrimSpace(tool)
		if tool == "" {
			continue
		}

		if tool == "*" {
			hasWildcard = true
			continue
		}

		if strings.HasPrefix(tool, "-") {
			if pattern := strings.TrimSpace(tool[1:]); pattern != "" {
				excludedPatterns = append(excludedPatterns, pattern)
			}
		} else {
			allowedTools[tool] = true
		}
	}

	if hasWildcard || len(allowedTools) == 0 {
		return nil, excludedPatterns
	}

	return allowedTools, excludedPatterns
}

// isToolAllowed 仅按精确工具名判断是否允许。
func isToolAllowed(toolName string, allowedTools map[string]bool, excludedPrefixes []string) bool {
	// 检查是否被排除
	for _, pattern := range excludedPrefixes {
		if strings.Contains(pattern, "*") {
			if matchToolPattern(pattern, toolName) {
				return false
			}
		} else if strings.HasPrefix(toolName, pattern) {
			return false
		}
	}

	// 如果没有指定允许的工具，则全部允许
	if len(allowedTools) == 0 {
		return true
	}

	// 检查是否在允许列表中
	return allowedTools[toolName]
}

// isToolAllowedFor 判断指定类别下的工具是否允许：类别关键字授予该类别全部工具，显式名字只匹配自身。
func isToolAllowedFor(category, toolName string, allowedTools map[string]bool, excludedPatterns []string) bool {
	for _, pattern := range excludedPatterns {
		if matchToolPattern(pattern, toolName) {
			return false
		}
	}

	if len(allowedTools) == 0 {
		return true
	}
	if allowedTools["*"] {
		return true
	}
	if category != "" && allowedTools[category] {
		return true
	}
	return allowedTools[toolName]
}

// matchToolPattern 判断工具名是否匹配模式，* 匹配任意字符序列，不含 * 时精确匹配。
func matchToolPattern(pattern, name string) bool {
	if !strings.Contains(pattern, "*") {
		return pattern == name
	}
	parts := strings.Split(pattern, "*")
	if !strings.HasPrefix(name, parts[0]) {
		return false
	}
	name = name[len(parts[0]):]
	last := parts[len(parts)-1]
	for _, part := range parts[1 : len(parts)-1] {
		idx := strings.Index(name, part)
		if idx < 0 {
			return false
		}
		name = name[idx+len(part):]
	}
	if last == "" {
		return true
	}
	return strings.HasSuffix(name, last)
}

const (
	toolCategoryRules      = "rules"
	toolCategoryComponents = "components"
	toolCategoryChains     = "chains"
)

// containsToolType 检查工具类型是否在允许列表中
func containsToolType(allowedTools map[string]bool, toolType string) bool {
	if len(allowedTools) == 0 {
		return true
	}
	return allowedTools[toolType]
}

func isRuleApiToolName(name string) bool {
	for _, tool := range ruleApiTools {
		if tool.name == name {
			return true
		}
	}
	return false
}

// hasRuleApiTools 检查是否有任何规则链管理 API 工具在允许列表中
func hasRuleApiTools(allowedTools map[string]bool) bool {
	for _, tool := range ruleApiTools {
		if allowedTools[tool.name] {
			return true
		}
	}
	return false
}

// hasNamedTool 报告分组是否显式列出了组件名或规则链 ID（管理 API 工具名不算）。
func hasNamedTool(allowedTools map[string]bool) bool {
	for name := range allowedTools {
		switch name {
		case toolCategoryRules, toolCategoryComponents, toolCategoryChains, "*":
			continue
		}
		if !isRuleApiToolName(name) {
			return true
		}
	}
	return false
}

// mcpContextWithValues 创建包含 MCP 相关值的 context
func mcpContextWithValues(ctx context.Context, username, groupName string) context.Context {
	ctx = context.WithValue(ctx, usernameKey, username)
	ctx = context.WithValue(ctx, groupKey, groupName)
	return ctx
}
