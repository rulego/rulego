package model

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/rulego/rulego/api/types"
	"github.com/rulego/rulego/server/internal/constants"
	"github.com/rulego/rulego/utils/dsl"
)

// 规则链多实例：一条链（定义）按不同参数部署成多份独立运行的实例。
// 实例参数内嵌在链 DSL 的 additionalInfo.instances，实例没有独立的链文件。

// ChainInstance 规则链实例的参数，运行身份是引擎池里的 链id@key
type ChainInstance struct {
	// Key 实例键，链内唯一
	Key string `json:"key"`
	// Name 展示名，缺省用 Key
	Name string `json:"name,omitempty"`
	// Enabled 启停开关；false 只是不部署，参数仍保留
	Enabled bool `json:"enabled"`
	// Vars 这一份实例的变量值（键与链 configuration.vars 相同，没给的沿用链默认值）
	Vars map[string]string `json:"vars,omitempty"`
}

// ChainInstanceStatus 实例参数 + 运行状态
type ChainInstanceStatus struct {
	ChainInstance
	// InstanceOf 所属链 id
	InstanceOf string `json:"instanceOf"`
	// Running 是否在引擎池里运行。链整体下线或部署失败时，Enabled 为 true 而 Running 为 false
	Running bool `json:"running"`
}

// InstanceMeta 实例摘要（链列表用）
type InstanceMeta struct {
	Key     string            `json:"key"`
	Name    string            `json:"name,omitempty"`
	Enabled bool              `json:"enabled"`
	Vars    map[string]string `json:"vars,omitempty"`
	Running bool              `json:"running"`
}

// InstanceIdSeparator 实例运行 id 的连接符。实例键不能含它，链 id 可以含，
// 所以拆解时取最后一个连接符。
const InstanceIdSeparator = "@"

// InstanceId 链 id + 实例键 → 实例运行 id
func InstanceId(chainId, key string) string {
	return chainId + InstanceIdSeparator + key
}

// SplitInstanceId 把 链id@实例键 拆回所属链与实例键，不是这个形态返回 false
func SplitInstanceId(id string) (chainId, key string, ok bool) {
	idx := strings.LastIndex(id, InstanceIdSeparator)
	if idx <= 0 || idx == len(id)-1 {
		return "", "", false
	}
	return id[:idx], id[idx+1:], true
}

// IsValidInstanceKey 实例键沿用链 id 的字符约束，另加不能含实例连接符
func IsValidInstanceKey(key string) bool {
	return constants.IsValidId(key) && !strings.Contains(key, InstanceIdSeparator)
}

// ParseInstances 读链定义里的实例列表，没有返回 nil
func ParseInstances(def *types.RuleChain) []ChainInstance {
	if def == nil || def.RuleChain.AdditionalInfo == nil {
		return nil
	}
	switch raw := def.RuleChain.AdditionalInfo[constants.KeyInstances].(type) {
	case []ChainInstance:
		return raw
	case nil:
		return nil
	default:
		// 从 JSON 解出来的定义里是 []interface{}，走一次序列化转换
		b, err := json.Marshal(raw)
		if err != nil {
			return nil
		}
		var instances []ChainInstance
		if json.Unmarshal(b, &instances) != nil {
			return nil
		}
		return instances
	}
}

// HasInstances 链是否带实例。带实例时链本身不运行，只有实例运行
func HasInstances(def *types.RuleChain) bool {
	return len(ParseInstances(def)) > 0
}

// SetInstances 把实例列表写回链定义，空列表移除该键
func SetInstances(def *types.RuleChain, instances []ChainInstance) {
	if len(instances) == 0 {
		if def.RuleChain.AdditionalInfo != nil {
			delete(def.RuleChain.AdditionalInfo, constants.KeyInstances)
		}
		return
	}
	if def.RuleChain.AdditionalInfo == nil {
		def.RuleChain.AdditionalInfo = make(map[string]interface{})
	}
	def.RuleChain.AdditionalInfo[constants.KeyInstances] = instances
}

// FindInstance 按键取实例
func FindInstance(instances []ChainInstance, key string) (ChainInstance, bool) {
	for _, inst := range instances {
		if inst.Key == key {
			return inst, true
		}
	}
	return ChainInstance{}, false
}

// InstanceDefinition 链定义去掉实例数组并强制启用，作为交给引擎的定义。
// 实例 id 与参数由引擎的 WithVars 选项绑定。
func InstanceDefinition(chainDef []byte) ([]byte, error) {
	var def types.RuleChain
	if err := json.Unmarshal(chainDef, &def); err != nil {
		return nil, err
	}
	def.RuleChain.Disabled = false
	if def.RuleChain.AdditionalInfo != nil {
		delete(def.RuleChain.AdditionalInfo, constants.KeyInstances)
	}
	return json.Marshal(def)
}

// ExpandInstanceDSL 链定义合并实例参数得到实例的完整 DSL，绑定规则与引擎初始化相同
// （dsl.BindInstanceDef）。供查看实例用，不带副作用；运行期部署走引擎的 WithVars。
// 产物不带实例数组：被导出或复制成新链时，不会带着原链的实例组。
func ExpandInstanceDSL(chainDef []byte, inst ChainInstance, instanceId string) ([]byte, error) {
	var def types.RuleChain
	if err := json.Unmarshal(chainDef, &def); err != nil {
		return nil, err
	}
	dsl.BindInstanceDef(&def, instanceId, inst.Vars)
	def.RuleChain.Disabled = false
	if def.RuleChain.AdditionalInfo != nil {
		delete(def.RuleChain.AdditionalInfo, constants.KeyInstances)
	}
	return json.Marshal(def)
}

// ValidateInstances 校验实例列表：键合法且唯一、声明为必填的变量非空。
// 必填声明在 additionalInfo.params.required。
func ValidateInstances(def *types.RuleChain, instances []ChainInstance) error {
	seen := make(map[string]bool, len(instances))
	required := requiredParamNames(def)
	for _, inst := range instances {
		if !IsValidInstanceKey(inst.Key) {
			return fmt.Errorf("instance key invalid: %q", inst.Key)
		}
		if seen[inst.Key] {
			return fmt.Errorf("instance key duplicated: %s", inst.Key)
		}
		seen[inst.Key] = true
		for _, name := range required {
			if strings.TrimSpace(inst.Vars[name]) == "" {
				return fmt.Errorf("instance %s missing required var: %s", inst.Key, name)
			}
		}
	}
	return nil
}

// requiredParamNames 读 additionalInfo.params.required
func requiredParamNames(def *types.RuleChain) []string {
	if def == nil || def.RuleChain.AdditionalInfo == nil {
		return nil
	}
	b, err := json.Marshal(def.RuleChain.AdditionalInfo[constants.KeyParams])
	if err != nil {
		return nil
	}
	var params struct {
		Required []string `json:"required"`
	}
	if json.Unmarshal(b, &params) != nil {
		return nil
	}
	return params.Required
}

// InstanceMetas 实例列表转链列表用的摘要
func InstanceMetas(instances []ChainInstance) []InstanceMeta {
	if len(instances) == 0 {
		return nil
	}
	metas := make([]InstanceMeta, 0, len(instances))
	for _, inst := range instances {
		metas = append(metas, InstanceMeta{Key: inst.Key, Name: inst.Name, Enabled: inst.Enabled, Vars: inst.Vars})
	}
	return metas
}
