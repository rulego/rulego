// 实例管理：一条链定义按一组参数部署成独立运行的实例，运行 id 为 链id@key。
// 实例参数内嵌链 DSL 的 additionalInfo.instances。每次变更写回链文件后对齐运行态：
// 链未下线且 enabled 的实例运行，其余不运行；重启按同一规则恢复，运行集合与重启前一致。

package rule

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/rulego/rulego"
	"github.com/rulego/rulego/api/types"
	rulegoengine "github.com/rulego/rulego/engine"
	"github.com/rulego/rulego/server/internal/constants"
	"github.com/rulego/rulego/server/model"
	"github.com/rulego/rulego/server/services"
)

var _ services.InstanceService = (*Module)(nil)

// ListInstances 实例列表（含运行状态）
func (m *Module) ListInstances(username, chainId string) ([]model.ChainInstanceStatus, error) {
	ue, err := m.getUserEngine(username)
	if err != nil {
		return nil, err
	}
	def, err := ue.RuleStore().GetAsRuleChain(username, chainId)
	if err != nil {
		return nil, err
	}
	return m.instanceStatuses(ue, chainId, &def), nil
}

func (m *Module) instanceStatuses(ue services.UserEngine, chainId string, def *types.RuleChain) []model.ChainInstanceStatus {
	instances := model.ParseInstances(def)
	statuses := make([]model.ChainInstanceStatus, 0, len(instances))
	for _, inst := range instances {
		_, running := ue.GetEngine(model.InstanceId(chainId, inst.Key))
		statuses = append(statuses, model.ChainInstanceStatus{
			ChainInstance: inst,
			InstanceOf:    chainId,
			Running:       running,
		})
	}
	return statuses
}

// CreateInstance 新增实例。链正在单独运行时，链本身换成实例
func (m *Module) CreateInstance(username, chainId string, inst model.ChainInstance) error {
	return m.updateInstances(username, chainId, inst.Enabled, func(_ *types.RuleChain, instances []model.ChainInstance) ([]model.ChainInstance, error) {
		if _, ok := model.FindInstance(instances, inst.Key); ok {
			return nil, fmt.Errorf("instance key duplicated: %s", inst.Key)
		}
		if inst.Name == "" {
			inst.Name = inst.Key
		}
		return append(instances, inst), nil
	})
}

// UpdateInstance 更新实例（名称/参数/启停）。键不可改：改键等于删除后新建，运行 id 会变
func (m *Module) UpdateInstance(username, chainId, key string, inst model.ChainInstance) error {
	return m.updateInstances(username, chainId, inst.Enabled, func(_ *types.RuleChain, instances []model.ChainInstance) ([]model.ChainInstance, error) {
		idx := indexOfInstance(instances, key)
		if idx < 0 {
			return nil, fmt.Errorf("instance not found: %s", key)
		}
		inst.Key = key
		if inst.Name == "" {
			inst.Name = key
		}
		instances[idx] = inst
		return instances, nil
	})
}

// DeleteInstance 删除实例。删光后链回到没有实例的状态并保持下线，需要时按普通链部署
func (m *Module) DeleteInstance(username, chainId, key string) error {
	return m.updateInstances(username, chainId, false, func(def *types.RuleChain, instances []model.ChainInstance) ([]model.ChainInstance, error) {
		idx := indexOfInstance(instances, key)
		if idx < 0 {
			return nil, fmt.Errorf("instance not found: %s", key)
		}
		remaining := append(instances[:idx], instances[idx+1:]...)
		if len(remaining) == 0 {
			def.RuleChain.Disabled = true
		}
		return remaining, nil
	})
}

// OperateInstance 启停单个实例：start=部署，stop=下线。链整体下线时 start 会一并恢复上线
func (m *Module) OperateInstance(username, chainId, key, opType string) error {
	if opType != "start" && opType != "stop" {
		return fmt.Errorf("unknown operate type: %s", opType)
	}
	return m.updateInstances(username, chainId, opType == "start", func(_ *types.RuleChain, instances []model.ChainInstance) ([]model.ChainInstance, error) {
		idx := indexOfInstance(instances, key)
		if idx < 0 {
			return nil, fmt.Errorf("instance not found: %s", key)
		}
		instances[idx].Enabled = opType == "start"
		return instances, nil
	})
}

// resolveInstance id 是某个链的实例运行 id 时，返回所属链与实例键。
// id 本身是一条链（链 id 可含实例连接符）时不算实例。
func (m *Module) resolveInstance(username, id string) (chainId, key string, ok bool) {
	ue, err := m.getUserEngine(username)
	if err != nil {
		return "", "", false
	}
	if _, err := ue.RuleStore().Get(username, id); err == nil {
		return "", "", false
	}
	chainId, key, ok = model.SplitInstanceId(id)
	if !ok {
		return "", "", false
	}
	def, err := ue.RuleStore().GetAsRuleChain(username, chainId)
	if err != nil {
		return "", "", false
	}
	_, ok = model.FindInstance(model.ParseInstances(&def), key)
	return chainId, key, ok
}

// updateInstances 实例变更的通用流程：读链 → change 修改实例列表 → 校验 → 写回 → 对齐运行态。
// change 拿到链定义与实例列表的工作副本。online 为 true 时把链整体上线
// （链下线状态下启动实例要一并打开，重启后才能恢复）。
// 参数变过且正在运行的实例会重建。部署或重建失败的实例回退：变更前在运行的恢复原参数
// （旧引擎还在跑），其余保留新参数但置为停用；失败明细返回给调用方，其余实例不受影响。
func (m *Module) updateInstances(username, chainId string, online bool, change func(def *types.RuleChain, instances []model.ChainInstance) ([]model.ChainInstance, error)) error {
	unlock := m.lockChainOp(username, chainId)
	defer unlock()
	ue, err := m.getUserEngine(username)
	if err != nil {
		return err
	}
	def, err := ue.RuleStore().GetAsRuleChain(username, chainId)
	if err != nil {
		return err
	}
	before := model.ParseInstances(&def)
	instances, err := change(&def, append([]model.ChainInstance(nil), before...))
	if err != nil {
		return err
	}
	if err := model.ValidateInstances(&def, instances); err != nil {
		return fmt.Errorf("validate instances: %w", err)
	}
	if err := rejectChainConflicts(ue, username, chainId, instances, before); err != nil {
		return err
	}
	if online {
		def.RuleChain.Disabled = false
	}
	model.SetInstances(&def, instances)

	b, err := m.saveChainDef(ue, username, chainId, &def)
	if err != nil {
		return err
	}
	running := m.runningInstanceKeys(ue, chainId, instances)
	if failed := ue.ReconcileInstances(chainId, b, changedKeys(before, instances)); len(failed) > 0 {
		revertFailed(instances, before, running, failed)
		model.SetInstances(&def, instances)
		if _, err := m.saveChainDef(ue, username, chainId, &def); err != nil {
			m.logger.Errorf("revert instances of %s error: %s", chainId, err.Error())
		}
		return instanceError(failed)
	}
	return nil
}

// rejectChainConflicts 实例运行 id 与链 id 在引擎池里是同一个命名空间：新增实例不能
// 撞上已有的链。exclude 里的键是已存在的实例，不参与检查
func rejectChainConflicts(ue services.UserEngine, username, chainId string, instances, exclude []model.ChainInstance) error {
	for _, inst := range instances {
		if _, existed := model.FindInstance(exclude, inst.Key); existed {
			continue
		}
		instanceId := model.InstanceId(chainId, inst.Key)
		if _, err := ue.RuleStore().Get(username, instanceId); err == nil {
			return fmt.Errorf("instance %s conflicts with existing rule chain %s", inst.Key, instanceId)
		}
	}
	return nil
}

// saveChainDef 链定义落盘并派发 saved 事件；实例变更不记版本快照
func (m *Module) saveChainDef(ue services.UserEngine, username, chainId string, def *types.RuleChain) ([]byte, error) {
	m.fillAdditionalInfo(ue, def)
	b, err := json.Marshal(def)
	if err != nil {
		return nil, err
	}
	if err := ue.RuleStore().Save(username, chainId, b); err != nil {
		return nil, err
	}
	m.setPending(username, chainId, versionSourceInstances)
	m.fireSaved(username, chainId, b)
	return b, nil
}

// refreshInstances 链定义（模板）或配置变更后，全量重建正在运行的实例让新逻辑生效；未运行的不启动
func (m *Module) refreshInstances(ue services.UserEngine, chainId string, def []byte) error {
	var ruleChain types.RuleChain
	if err := json.Unmarshal(def, &ruleChain); err != nil {
		return err
	}
	instances := model.ParseInstances(&ruleChain)
	if len(instances) == 0 {
		return nil
	}
	reload := make(map[string]bool)
	for _, inst := range instances {
		reload[inst.Key] = true
	}
	return instanceError(ue.ReconcileInstances(chainId, def, reload))
}

// runningInstanceKeys 当前在引擎池里的实例键
func (m *Module) runningInstanceKeys(ue services.UserEngine, chainId string, instances []model.ChainInstance) map[string]bool {
	running := make(map[string]bool)
	for _, inst := range instances {
		if _, ok := ue.GetEngine(model.InstanceId(chainId, inst.Key)); ok {
			running[inst.Key] = true
		}
	}
	return running
}

// changedKeys 参数变了的实例键；名称、启停的变化不需要重建
func changedKeys(before, after []model.ChainInstance) map[string]bool {
	changed := make(map[string]bool)
	for _, inst := range after {
		if prev, ok := model.FindInstance(before, inst.Key); ok && !reflect.DeepEqual(prev.Vars, inst.Vars) {
			changed[inst.Key] = true
		}
	}
	return changed
}

// revertFailed 部署失败的实例回退：变更前在运行的恢复原参数（旧引擎还在跑），
// 其余保留新参数但置为停用
func revertFailed(instances, before []model.ChainInstance, running map[string]bool, failed map[string]error) {
	for i := range instances {
		key := instances[i].Key
		if _, ok := failed[key]; !ok {
			continue
		}
		if prev, ok := model.FindInstance(before, key); ok && running[key] {
			instances[i] = prev
			continue
		}
		instances[i].Enabled = false
	}
}

// instanceError 把实例部署失败明细拼成一条错误，键有序
func instanceError(failed map[string]error) error {
	if len(failed) == 0 {
		return nil
	}
	keys := make([]string, 0, len(failed))
	for key := range failed {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	msgs := make([]string, 0, len(keys))
	for _, key := range keys {
		msgs = append(msgs, fmt.Sprintf("instance %s: %v", key, failed[key]))
	}
	return errors.New(strings.Join(msgs, "; "))
}

// indexOfInstance 实例键在列表里的下标，找不到返回 -1
func indexOfInstance(instances []model.ChainInstance, key string) int {
	for i := range instances {
		if instances[i].Key == key {
			return i
		}
	}
	return -1
}

// TryRun 用一组临时变量试跑一次：编译一次性引擎、跑完即弃，不进引擎池、不落库、不影响任何实例。
// vars 同名键覆盖链默认值（引擎 WithVars 的合并语义）；msg 的 _targetNodePath/_skipTellNext
// 与 execute 同义（_onlyNodeId 仅执行此节点）。返回链路末端的消息
func (m *Module) TryRun(username, chainId string, vars map[string]string, msg types.RuleMsg) (types.RuleMsg, error) {
	// 实例运行 id 不给试跑：它的取值就是实例参数，直接对 链id@键 execute 即可
	if _, _, ok := m.resolveInstance(username, chainId); ok {
		return msg, fmt.Errorf("%s is an instance, execute it directly", chainId)
	}
	ue, err := m.getUserEngine(username)
	if err != nil {
		return msg, err
	}
	def, err := ue.RuleStore().Get(username, chainId)
	if err != nil {
		return msg, err
	}
	instanceDef, err := model.InstanceDefinition(def)
	if err != nil {
		return msg, err
	}
	cfg := ue.RuleConfig()
	cfg.EndpointEnabled = false
	eng, err := rulegoengine.NewRuleEngine("try-"+strconv.FormatInt(time.Now().UnixNano(), 10), instanceDef,
		rulego.WithConfig(cfg), rulego.WithVars(vars))
	if err != nil {
		return msg, err
	}
	defer eng.Stop(context.Background())

	var out types.RuleMsg
	var outErr error
	opts := []types.RuleContextOption{types.WithOnEnd(func(_ types.RuleContext, endMsg types.RuleMsg, endErr error, _ string) {
		out, outErr = endMsg, endErr
	})}
	if startNode := strings.TrimPrefix(msg.Metadata.GetValue(constants.ParamTargetNodePath), ":"); startNode != "" {
		opts = append(opts, types.WithStartNode(startNode))
	}
	if msg.Metadata.GetValue(types.KeySkipTellNext) == types.ValueTrue {
		opts = append(opts, types.WithSkipTellNext())
	}
	eng.OnMsgAndWait(msg, opts...)
	return out, outErr
}
