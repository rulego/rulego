/*
 * Copyright 2025 The RuleGo Authors.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package dsl

import (
	"regexp"
	"sort"
	"strings"

	"github.com/rulego/rulego/api/types"
	"github.com/rulego/rulego/utils/el"
	"github.com/rulego/rulego/utils/str"
)

const FieldNameScript = "script"

// ParseCrossNodeDependencies 解析规则链中的跨节点依赖关系，返回每个节点依赖的节点ID列表（仅包含在规则链中定义的节点）
// ParseCrossNodeDependencies parses cross-node dependencies in the rule chain and returns dependent node IDs for each node (only includes nodes defined in the rule chain)
func ParseCrossNodeDependencies(def types.RuleChain) map[string][]string {
	dependencies := make(map[string][]string)

	for _, node := range def.Metadata.Nodes {
		referencedNodes := ExtractReferencedNodeIds(node.Configuration)
		if len(referencedNodes) > 0 {
			// Remove duplicates and filter only defined nodes
			uniqueNodes := make([]string, 0, len(referencedNodes))
			seen := make(map[string]bool)
			for _, nodeId := range referencedNodes {
				// 只添加在规则链中实际定义的节点ID
				// Only add node IDs that are actually defined in the rule chain
				if !seen[nodeId] && IsNodeIdDefined(def, nodeId) {
					seen[nodeId] = true
					uniqueNodes = append(uniqueNodes, nodeId)
				}
			}
			if len(uniqueNodes) > 0 {
				dependencies[node.Id] = uniqueNodes
			}
		}
	}

	return dependencies
}

// GetReferencedNodeIds 获取规则链中所有被引用且在规则链中定义的节点ID列表（去重）
// GetReferencedNodeIds gets all referenced node IDs that are defined in the rule chain (deduplicated)
func GetReferencedNodeIds(def types.RuleChain) []string {
	referencedNodeSet := make(map[string]bool)

	for _, node := range def.Metadata.Nodes {
		referencedNodes := ExtractReferencedNodeIds(node.Configuration)
		for _, nodeId := range referencedNodes {
			// 只添加在规则链中实际定义的节点ID
			// Only add node IDs that are actually defined in the rule chain
			if IsNodeIdDefined(def, nodeId) {
				referencedNodeSet[nodeId] = true
			}
		}
	}

	// Convert set to slice
	referencedNodeIds := make([]string, 0, len(referencedNodeSet))
	for nodeId := range referencedNodeSet {
		referencedNodeIds = append(referencedNodeIds, nodeId)
	}

	return referencedNodeIds
}

// IsNodeIdDefined 检查给定的nodeId是否在规则链的节点定义中
// IsNodeIdDefined checks if the given nodeId is defined in the rule chain nodes
func IsNodeIdDefined(def types.RuleChain, nodeId string) bool {
	for _, node := range def.Metadata.Nodes {
		if node.Id == nodeId {
			return true
		}
	}
	return false
}

// ExtractReferencedNodeIds 从节点配置中提取被引用的节点ID列表（支持嵌套字段）
// ExtractReferencedNodeIds extracts referenced node IDs from node configuration (supports nested fields)
func ExtractReferencedNodeIds(configuration types.Configuration) []string {
	var nodeIds []string
	uniqueNodeIds := make(map[string]bool)

	for _, value := range configuration {
		extractNodeIdsFromValue(value, uniqueNodeIds, &nodeIds)
	}

	return nodeIds
}

// extractNodeIdsFromValue 递归提取任意类型值中的节点引用
// extractNodeIdsFromValue recursively extracts node references from values of any type
func extractNodeIdsFromValue(value interface{}, uniqueNodeIds map[string]bool, nodeIds *[]string) {
	switch v := value.(type) {
	case string:
		// 提取字符串中的节点引用，支持 ${nodeId.msg.xx} 和 nodeId.msg.xx 格式
		// Extract node references from string, supports ${nodeId.msg.xx} and nodeId.msg.xx formats
		extractedNodes := ExtractNodeReferencesFromExpression(v)
		for _, nodeId := range extractedNodes {
			if !uniqueNodeIds[nodeId] {
				uniqueNodeIds[nodeId] = true
				*nodeIds = append(*nodeIds, nodeId)
			}
		}
	case map[string]interface{}:
		// 递归处理map类型
		// Recursively process map type
		for _, mapValue := range v {
			extractNodeIdsFromValue(mapValue, uniqueNodeIds, nodeIds)
		}
	case []interface{}:
		// 递归处理slice类型
		// Recursively process slice type
		for _, sliceValue := range v {
			extractNodeIdsFromValue(sliceValue, uniqueNodeIds, nodeIds)
		}
	case types.Configuration:
		// 递归处理Configuration类型
		// Recursively process Configuration type
		for _, configValue := range v {
			extractNodeIdsFromValue(configValue, uniqueNodeIds, nodeIds)
		}
	// 对于其他类型（int, bool, float等），不包含节点引用，直接忽略
	// For other types (int, bool, float, etc.), no node references, ignore
	default:
		// 不处理其他类型
		// Do not process other types
	}
}

// BuiltinVars 内置变量列表，这些不应该被识别为节点ID
// Built-in variables list, these should not be recognized as node IDs
var BuiltinVars = map[string]bool{
	"msg":      true,
	"metadata": true,
	"msgType":  true,
	"global":   true,
	"vars":     true,
	"len":      true,
	"string":   true,
	"int":      true,
	"float":    true,
	"bool":     true,
	"true":     true,
	"false":    true,
}

// ExtractNodeReferencesFromExpression 从表达式内容中提取节点引用
// ExtractNodeReferencesFromExpression extracts node references from expression content
// nodeRefRegex 匹配节点引用的正则，包级只编译一次
var nodeRefRegex = regexp.MustCompile(`(?:^|[^a-zA-Z0-9_./-])([a-zA-Z0-9_\-/]+)\.(data|msg|metadata|id|ts|dataType|global|vars)(?:[^a-zA-Z0-9_]|$)`)

func ExtractNodeReferencesFromExpression(expression string) []string {
	var nodeIds []string
	uniqueNodeIds := make(map[string]bool)

	matches := nodeRefRegex.FindAllStringSubmatch(expression, -1)

	for _, match := range matches {
		if len(match) > 1 {
			nodeId := match[1]
			// 排除内置变量，只处理真正的跨节点引用
			// Exclude built-in variables, only process real cross-node references
			if !BuiltinVars[nodeId] {
				if !uniqueNodeIds[nodeId] {
					uniqueNodeIds[nodeId] = true
					nodeIds = append(nodeIds, nodeId)
				}
			}
		}
	}

	return nodeIds
}

// ParseVars 解析规则链中的变量
func ParseVars(varPrefix string, def types.RuleChain, includeNodeId ...string) []string {
	var mergeVars = make(map[string]struct{})
	includeNodeIdLen := len(includeNodeId)
	for _, node := range def.Metadata.Nodes {
		if includeNodeIdLen > 0 && !str.Contains(includeNodeId, node.Id) {
			continue
		}
		for fieldName, fieldValue := range node.Configuration {
			if strV, ok := fieldValue.(string); ok {
				var vars []string
				if strings.Contains(strings.ToLower(fieldName), FieldNameScript) {
					//脚本通过 {varPrefix}.xx 方式解析
					vars = str.ParseVars(varPrefix, strV)
				} else {
					//通过 ${{varPrefix}.xx} 方式解析
					vars = str.ParseVarsWithBraces(varPrefix, strV)
				}
				for _, v := range vars {
					mergeVars[v] = struct{}{}
				}
			}
		}
	}
	var result []string
	for varName := range mergeVars {
		result = append(result, varName)
	}
	return result
}

// chainRoutePrefix 端点路由按链寻址的写法前缀：chain:<链id> 或 chain:<链id>:<节点id>
const chainRoutePrefix = "chain:"

// BindInstanceDef 把实例绑定改写进已解码的定义，返回合并后的变量表：
//   - ruleChain.id 换成实例 id。端点按链 id 经池路由、定时器去重键取定义 id，多个实例
//     共用定义 id 会互相串台；归一后定义 id 不再是查找键，实例只按实例 id 寻址。
//   - 端点路由里指向原链 id 的目标跟着改写，否则定时/订阅触发按字面 id 查池查不到，
//     消息被静默丢弃；指向其他链的路由不动。
//   - 实例参数合并进 configuration.vars（同名覆盖、缺省沿用），节点配置与端点在初始化期
//     直接取到实例值。
//
// 引擎绑定实例与外部展开实例 DSL 共用这一份，两边的产物才一致。
func BindInstanceDef(def *types.RuleChain, instanceId string, vars map[string]string) map[string]string {
	if instanceId != "" {
		oldId := def.RuleChain.ID
		def.RuleChain.ID = instanceId
		retargetRoutes(def, oldId, instanceId)
	}

	varsMap := str.ToStringMapString(def.RuleChain.Configuration[types.Vars])
	if varsMap == nil {
		varsMap = make(map[string]string, len(vars))
	}
	for k, v := range vars {
		varsMap[k] = v
	}
	if len(varsMap) > 0 {
		if def.RuleChain.Configuration == nil {
			def.RuleChain.Configuration = make(types.Configuration)
		}
		def.RuleChain.Configuration[types.Vars] = varsMap
	}
	return varsMap
}

// retargetRoutes 把端点路由目标里的 chain:<oldId> 改成 chain:<newId>。
// oldId 可能是另一个链 id 的前缀（tpl 与 tpl@k），所以只在整段相等或后随 ":" 时才认
func retargetRoutes(def *types.RuleChain, oldId, newId string) {
	if oldId == "" || oldId == newId {
		return
	}
	prefix := chainRoutePrefix + oldId
	for _, ep := range def.Metadata.Endpoints {
		if ep == nil {
			continue
		}
		for _, r := range ep.Routers {
			if r == nil || (r.To.Path != prefix && !strings.HasPrefix(r.To.Path, prefix+":")) {
				continue
			}
			r.To.Path = chainRoutePrefix + newId + r.To.Path[len(prefix):]
		}
	}
}

// varsRefRegex 匹配 `${...}` 占位符，键字符集与 el.ExecuteTemplate 的 tplVarRegex
// 相同（运行期能被替换的键这里才识别，否则带 - 等字符的变量名会漏检）；
// 缺值的占位符会被原样留在替换结果里。
var varsRefRegex = regexp.MustCompile(`\$\{ *([^}]+) *\}`)

// CheckMissingVars 返回定义里引用了、但 vars 里没有的变量名（去重、升序）。
// 只扫节点配置与端点：这两处的 `${vars.xxx}` 在初始化期替换，缺值会原样进入运行配置；
// 脚本里的 `vars.xxx` 是运行期取值，不做静态判定。
func CheckMissingVars(def types.RuleChain, vars map[string]string) []string {
	referenced := make(map[string]bool)
	collectVarRefs(def.RuleChain.Configuration, referenced)
	for _, node := range def.Metadata.Nodes {
		collectVarRefs(node.Configuration, referenced)
	}
	for _, ep := range def.Metadata.Endpoints {
		if ep == nil {
			continue
		}
		collectVarRefs(ep.Configuration, referenced)
		collectVarRefs(ep.Processors, referenced)
		for _, router := range ep.Routers {
			if router == nil {
				continue
			}
			collectVarRefs(router.Params, referenced)
			collectVarRefs(router.From.Path, referenced)
			collectVarRefs(router.From.Configuration, referenced)
			collectVarRefs(router.From.Processors, referenced)
			collectVarRefs(router.To.Path, referenced)
			collectVarRefs(router.To.Configuration, referenced)
			collectVarRefs(router.To.Processors, referenced)
		}
	}

	missing := make([]string, 0, len(referenced))
	for name := range referenced {
		if _, ok := vars[name]; !ok {
			missing = append(missing, name)
		}
	}
	// map 遍历顺序不定，排序让报错信息稳定
	sort.Strings(missing)
	return missing
}

// collectVarRefs 递归收集配置值里的 `${vars.xxx}` 引用
func collectVarRefs(value interface{}, referenced map[string]bool) {
	switch v := value.(type) {
	case string:
		for _, m := range varsRefRegex.FindAllStringSubmatch(v, -1) {
			// 只统计 vars. 前缀的键，msg./global. 等不是实例变量
			// strings.CutPrefix 是 go1.20 API，引擎保持 go1.18 可编译，手写前缀裁剪
			s := strings.TrimSpace(m[1])
			p := types.Vars + "."
			if strings.HasPrefix(s, p) && len(s) > len(p) {
				referenced[s[len(p):]] = true
			}
		}
	case map[string]interface{}:
		for _, sub := range v {
			collectVarRefs(sub, referenced)
		}
	case types.Configuration:
		for _, sub := range v {
			collectVarRefs(sub, referenced)
		}
	case []interface{}:
		for _, sub := range v {
			collectVarRefs(sub, referenced)
		}
	case []string:
		for _, sub := range v {
			collectVarRefs(sub, referenced)
		}
	}
}

// IsFlowNode 判断是否是子规则链
func IsFlowNode(def types.RuleChain, nodeId string) bool {
	for _, node := range def.Metadata.Nodes {
		if node.Id == nodeId && node.Type == "flow" {
			return true
		}
	}
	return false
}

// ProcessVariables replaces placeholders in the node configuration with global and chain-specific variables.
func ProcessVariables(config types.Config, ruleChainDef types.RuleChain, from types.Configuration) types.Configuration {
	to := make(types.Configuration)
	env := GetInitNodeEnv(config, ruleChainDef)
	for key, value := range from {
		if strV, ok := value.(string); ok {
			to[key] = el.ExecuteTemplate(strV, env)
		} else {
			to[key] = value
		}
	}

	return to
}

func GetInitNodeEnv(config types.Config, ruleChainDef types.RuleChain) map[string]interface{} {
	varsEnv := ruleChainDef.RuleChain.Configuration[types.Vars]
	globalEnv := make(map[string]string)

	if config.Properties != nil {
		globalEnv = config.Properties.Values()
	}
	env := map[string]interface{}{
		types.Global: globalEnv,
		types.Vars:   varsEnv,
	}
	return env
}
