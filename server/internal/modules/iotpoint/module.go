// Package iotpoint 提供 IoT 采集点位模板的管理（CRUD + 内置模板）。
// 模板按用户名命名空间存储；内置模板内嵌在代码中默认只读，修改后写入用户覆盖文件。
// 本模块不 import rulego-components-iot，未开启 with_iot build tag 也能编译。
package iotpoint

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	endpointApi "github.com/rulego/rulego/api/types/endpoint"
	"github.com/rulego/rulego/endpoint"
	"github.com/rulego/rulego/server/app"
	"github.com/rulego/rulego/server/config"
	"github.com/rulego/rulego/server/internal/constants"
	"github.com/rulego/rulego/server/model"
	"github.com/rulego/rulego/server/services"
	"github.com/rulego/rulego/server/store"
)

const (
	ModuleName = "iotpoint"
	Priority   = 75
)

// PointTemplate 点位模板（协议无关）。
// Points 为统一 iot_points.Point 列表（以 map 存储，避免引入 iot 依赖）：
// 每个点位含 name/addr/type/scale/offset/endian 等，addr 按各协议格式（Modicon/NodeID/OID/DI）。
type PointTemplate struct {
	Id          string                   `json:"id"`
	Name        string                   `json:"name"`
	Protocol    string                   `json:"protocol"`           // modbus/opcua/s7/eip/snmp/dlt645/...
	Category    string                   `json:"category,omitempty"` // 分类（电力仪表/温湿度/...）
	Vendor      string                   `json:"vendor,omitempty"`   // 设备厂商
	Description string                   `json:"description,omitempty"`
	BuiltIn     bool                     `json:"builtIn,omitempty"` // 内置模板不可删
	Points      []map[string]interface{} `json:"points"`
}

// Module iotpoint 点位模板管理模块
type Module struct {
	cfg *config.Config
	mu  sync.RWMutex
}

// New 创建 iotpoint 模块
func New() *Module { return &Module{} }

func (m *Module) Name() string  { return ModuleName }
func (m *Module) Priority() int { return Priority }

func (m *Module) Init(ctx *app.ModuleContext) error {
	m.cfg = ctx.Config
	m.migrateLegacyTemplates(ctx)
	return ctx.Container.Register(services.KeyIoTPointService, m)
}

func (m *Module) Start(_ context.Context) error { return nil }
func (m *Module) Stop(_ context.Context) error  { return nil }

// migrateLegacyTemplates 把旧版全局目录中的自定义模板复制到所有现有用户空间
func (m *Module) migrateLegacyTemplates(ctx *app.ModuleContext) {
	if m.cfg == nil {
		return
	}
	legacyDir := filepath.Join(m.cfg.DataDir, "iot", "point-templates")
	entries, err := os.ReadDir(legacyDir)
	if err != nil {
		return
	}
	builtins := builtinTemplatesMap()
	var templates []PointTemplate
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".json" {
			continue
		}
		b, err := os.ReadFile(filepath.Join(legacyDir, e.Name()))
		if err != nil {
			continue
		}
		var tpl PointTemplate
		if json.Unmarshal(b, &tpl) != nil || !validId(tpl.Id) || tpl.BuiltIn {
			continue
		}
		if _, ok := builtins[tpl.Id]; ok {
			continue
		}
		templates = append(templates, tpl)
	}
	if len(templates) == 0 {
		return
	}
	users := m.existingUsers(ctx)
	migrated := 0
	for _, username := range users {
		for _, tpl := range templates {
			if _, err := os.Stat(m.filePath(username, tpl.Id)); err == nil {
				continue
			}
			if err := m.write(username, tpl); err != nil {
				continue
			}
			migrated++
		}
	}
	if migrated > 0 && ctx.Logger != nil {
		ctx.Logger.Infof("migrated %d legacy point templates to %d users", migrated, len(users))
	}
}

func (m *Module) existingUsers(ctx *app.ModuleContext) []string {
	seen := make(map[string]bool)
	add := func(username string) {
		if validUsername(username) {
			seen[username] = true
		}
	}
	if ctx.Container != nil {
		if provider, err := app.GetAs[store.StoreProvider](ctx.Container, "store.provider"); err == nil {
			if userStore, err := provider.GetUserStore(); err == nil && userStore != nil {
				for _, user := range userStore.List() {
					add(user.Username)
				}
			}
			if lister, ok := provider.(interface{ ListUsernames() ([]string, error) }); ok {
				if names, err := lister.ListUsernames(); err == nil {
					for _, name := range names {
						add(name)
					}
				}
			}
		}
	}
	if entries, err := os.ReadDir(filepath.Join(m.cfg.DataDir, constants.DirWorkflows)); err == nil {
		for _, e := range entries {
			if e.IsDir() {
				add(e.Name())
			}
		}
	}
	add(m.cfg.DefaultUsername)
	users := make([]string, 0, len(seen))
	for username := range seen {
		users = append(users, username)
	}
	sort.Strings(users)
	return users
}

// List 列出模板，可按协议/分类筛选。
func (m *Module) List(username, protocol, category string) ([]PointTemplate, error) {
	if !validUsername(username) {
		return nil, errors.New("invalid username")
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := builtinTemplatesMap()
	dir := m.userDir(username)
	entries, err := os.ReadDir(dir)
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".json" {
			continue
		}
		tpl, err := readTemplateFile(filepath.Join(dir, e.Name()))
		if err != nil {
			continue
		}
		if tpl.Id == "" {
			tpl.Id = strings.TrimSuffix(e.Name(), ".json")
		}
		if _, ok := out[tpl.Id]; ok {
			tpl.BuiltIn = true
		}
		out[tpl.Id] = tpl
	}
	list := make([]PointTemplate, 0, len(out))
	for _, tpl := range out {
		if protocol != "" && tpl.Protocol != protocol {
			continue
		}
		if category != "" && tpl.Category != category {
			continue
		}
		list = append(list, tpl)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Id < list[j].Id })
	return list, nil
}

// Get 获取单个模板。
func (m *Module) Get(username, id string) (PointTemplate, error) {
	if !validUsername(username) {
		return PointTemplate{}, errors.New("invalid username")
	}
	if !validId(id) {
		return PointTemplate{}, errors.New("invalid template id")
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.getLocked(username, id)
}

// Create 创建模板（id/name 必填，已存在则报错）。
func (m *Module) Create(username string, tpl PointTemplate) error {
	if !validUsername(username) {
		return errors.New("invalid username")
	}
	if !validId(tpl.Id) {
		return errors.New("invalid template id")
	}
	if tpl.Name == "" {
		return errors.New("template name is required")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, err := m.getLocked(username, tpl.Id); err == nil {
		return errors.New("template already exists: " + tpl.Id)
	} else if !os.IsNotExist(err) {
		return err
	}
	tpl.BuiltIn = false
	return m.write(username, tpl)
}

// Update 更新模板（保持原有 builtIn 标记）。
func (m *Module) Update(username, id string, tpl PointTemplate) error {
	if !validUsername(username) {
		return errors.New("invalid username")
	}
	if !validId(id) {
		return errors.New("invalid template id")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	old, err := m.getLocked(username, id)
	if err != nil {
		return err
	}
	tpl.Id = id
	tpl.BuiltIn = old.BuiltIn
	return m.write(username, tpl)
}

// Delete 删除模板（内置模板不可删）。
func (m *Module) Delete(username, id string) error {
	if !validUsername(username) {
		return errors.New("invalid username")
	}
	if !validId(id) {
		return errors.New("invalid template id")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	tpl, err := m.getLocked(username, id)
	if err != nil {
		return err
	}
	if tpl.BuiltIn {
		return errors.New("builtin template cannot be deleted")
	}
	if err := os.Remove(m.filePath(username, id)); err != nil {
		if os.IsNotExist(err) {
			return os.ErrNotExist
		}
		return err
	}
	return nil
}

func (m *Module) getLocked(username, id string) (PointTemplate, error) {
	tpl, err := readTemplateFile(m.filePath(username, id))
	if err == nil {
		if _, ok := builtinTemplatesMap()[id]; ok {
			tpl.BuiltIn = true
		}
		return tpl, nil
	}
	if !os.IsNotExist(err) {
		return PointTemplate{}, err
	}
	if tpl, ok := builtinTemplatesMap()[id]; ok {
		return tpl, nil
	}
	return PointTemplate{}, os.ErrNotExist
}

func readTemplateFile(path string) (PointTemplate, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return PointTemplate{}, err
	}
	var tpl PointTemplate
	if err := json.Unmarshal(b, &tpl); err != nil {
		return PointTemplate{}, err
	}
	return tpl, nil
}

func (m *Module) write(username string, tpl PointTemplate) error {
	if err := os.MkdirAll(m.userDir(username), 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(tpl, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(m.filePath(username, tpl.Id), b, 0o644)
}

func (m *Module) userDir(username string) string {
	return filepath.Join(m.cfg.DataDir, constants.DirWorkflows, username, "iot", "point-templates")
}

func (m *Module) filePath(username, id string) string {
	return filepath.Join(m.userDir(username), id+".json")
}

func builtinTemplatesMap() map[string]PointTemplate {
	templates := builtinTemplates()
	out := make(map[string]PointTemplate, len(templates))
	for _, tpl := range templates {
		out[tpl.Id] = tpl
	}
	return out
}

func validUsername(username string) bool {
	return username != "." && constants.IsSafeId(username)
}

// validId 校验模板 id（防路径遍历），仅允许字母数字 - _ .
func validId(id string) bool {
	if id == "" || len(id) > 128 {
		return false
	}
	for _, c := range id {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '-', c == '_', c == '.':
		default:
			return false
		}
	}
	return true
}

// RegisterRoutes 注册点位模板路由，实现 services.RouteContributor
func (m *Module) RegisterRoutes(ctx services.RouteContext) {
	base := ctx.ApiBasePath()
	ep := ctx.Endpoint()
	auth := func(action, legacyAction string) func(endpointApi.Router, *endpointApi.Exchange) bool {
		if c, ok := ctx.(services.LegacyResourceRouteContext); ok {
			return c.AuthWithPermissionCompat(services.ResourceIot, action, services.ResourceConfig, legacyAction)
		}
		return ctx.AuthWithPermission(services.ResourceIot, action)
	}
	auditError := func(exchange *endpointApi.Exchange, action, target string, err error) {
		ctx.AuditRecord(exchange, model.AuditEvent{
			Actor:  msgValue(exchange, constants.KeyUsername),
			Action: action,
			Target: target,
			Result: model.AuditResultError,
			Detail: err.Error(),
		})
	}

	ep.GET(endpoint.NewRouter().From(base + "/iot/point-templates").Process(auth("read", "read")).Process(func(_ endpointApi.Router, exchange *endpointApi.Exchange) bool {
		list, err := m.List(msgValue(exchange, constants.KeyUsername),
			strings.TrimSpace(msgValue(exchange, "protocol")),
			strings.TrimSpace(msgValue(exchange, "category")))
		if err != nil {
			writeInternalError(exchange)
			return false
		}
		writeJSON(exchange, list)
		return true
	}).End())

	ep.GET(endpoint.NewRouter().From(base + "/iot/point-templates/:id").Process(auth("read", "read")).Process(func(_ endpointApi.Router, exchange *endpointApi.Exchange) bool {
		id := strings.TrimSpace(msgValue(exchange, constants.KeyId))
		tpl, err := m.Get(msgValue(exchange, constants.KeyUsername), id)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				writeNotFound(exchange)
				return false
			}
			writeBadRequest(exchange, err)
			return false
		}
		writeJSON(exchange, tpl)
		return true
	}).End())

	ep.POST(endpoint.NewRouter().From(base + "/iot/point-templates").Process(auth("write", "write")).Process(func(_ endpointApi.Router, exchange *endpointApi.Exchange) bool {
		var tpl PointTemplate
		if err := json.Unmarshal(exchange.In.Body(), &tpl); err != nil {
			writeBadRequest(exchange, err)
			return false
		}
		username := msgValue(exchange, constants.KeyUsername)
		if err := m.Create(username, tpl); err != nil {
			auditError(exchange, "iot:write", "iot:"+tpl.Id, err)
			writeBadRequest(exchange, err)
			return false
		}
		ctx.AuditRecord(exchange, model.AuditEvent{
			Actor:  username,
			Action: "iot:write",
			Target: "iot:" + tpl.Id,
			Result: model.AuditResultOK,
		})
		writeJSON(exchange, tpl)
		return true
	}).End())

	ep.PUT(endpoint.NewRouter().From(base + "/iot/point-templates/:id").Process(auth("write", "write")).Process(func(_ endpointApi.Router, exchange *endpointApi.Exchange) bool {
		id := strings.TrimSpace(msgValue(exchange, constants.KeyId))
		var tpl PointTemplate
		if err := json.Unmarshal(exchange.In.Body(), &tpl); err != nil {
			writeBadRequest(exchange, err)
			return false
		}
		username := msgValue(exchange, constants.KeyUsername)
		if err := m.Update(username, id, tpl); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				writeNotFound(exchange)
				return false
			}
			auditError(exchange, "iot:write", "iot:"+id, err)
			writeBadRequest(exchange, err)
			return false
		}
		tpl.Id = id
		ctx.AuditRecord(exchange, model.AuditEvent{
			Actor:  username,
			Action: "iot:write",
			Target: "iot:" + id,
			Result: model.AuditResultOK,
		})
		writeJSON(exchange, tpl)
		return true
	}).End())

	ep.DELETE(endpoint.NewRouter().From(base + "/iot/point-templates/:id").Process(auth("delete", "write")).Process(func(_ endpointApi.Router, exchange *endpointApi.Exchange) bool {
		id := strings.TrimSpace(msgValue(exchange, constants.KeyId))
		username := msgValue(exchange, constants.KeyUsername)
		if err := m.Delete(username, id); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				writeNotFound(exchange)
				return false
			}
			auditError(exchange, "iot:delete", "iot:"+id, err)
			writeBadRequest(exchange, err)
			return false
		}
		ctx.AuditRecord(exchange, model.AuditEvent{
			Actor:  username,
			Action: "iot:delete",
			Target: "iot:" + id,
			Result: model.AuditResultOK,
		})
		writeNoContent(exchange)
		return true
	}).End())
}

func msgValue(exchange *endpointApi.Exchange, key string) string {
	return exchange.In.GetMsg().Metadata.GetValue(key)
}

func writeJSON(exchange *endpointApi.Exchange, v interface{}) {
	b, err := json.Marshal(v)
	if err != nil {
		writeInternalError(exchange)
		return
	}
	exchange.Out.SetBody(b)
}

func writeBadRequest(exchange *endpointApi.Exchange, err error) {
	exchange.Out.SetStatusCode(http.StatusBadRequest)
	body, _ := json.Marshal(map[string]string{"error": err.Error()})
	exchange.Out.SetBody(body)
}

func writeNotFound(exchange *endpointApi.Exchange) {
	exchange.Out.SetStatusCode(http.StatusNotFound)
	exchange.Out.SetBody([]byte(`{"error":"template not found"}`))
}

func writeInternalError(exchange *endpointApi.Exchange) {
	exchange.Out.SetStatusCode(http.StatusInternalServerError)
	exchange.Out.SetBody([]byte(`{"error":"internal server error"}`))
}

func writeNoContent(exchange *endpointApi.Exchange) {
	exchange.Out.SetStatusCode(http.StatusNoContent)
}

// builtinTemplates 内置点位模板（常见设备，不可删除，可被用户复制后修改）。
func builtinTemplates() []PointTemplate {
	return []PointTemplate{
		{
			Id:          "builtin-modbus-3phase-meter",
			Name:        "三相智能电表",
			Protocol:    "modbus",
			Category:    "电力仪表",
			Description: "三相电表常用点位（Modicon 保持寄存器地址，按实际设备调整）",
			BuiltIn:     true,
			Points: []map[string]interface{}{
				{"name": "A相电压", "addr": "40001", "type": "FLOAT32", "scale": 0.1},
				{"name": "B相电压", "addr": "40003", "type": "FLOAT32", "scale": 0.1},
				{"name": "C相电压", "addr": "40005", "type": "FLOAT32", "scale": 0.1},
				{"name": "A相电流", "addr": "40007", "type": "FLOAT32", "scale": 0.001},
				{"name": "B相电流", "addr": "40009", "type": "FLOAT32", "scale": 0.001},
				{"name": "C相电流", "addr": "40011", "type": "FLOAT32", "scale": 0.001},
				{"name": "总有功功率", "addr": "40013", "type": "FLOAT32", "scale": 0.1},
				{"name": "正向有功总电能", "addr": "40100", "type": "FLOAT64", "scale": 0.01},
			},
		},
		{
			Id:          "builtin-modbus-th02",
			Name:        "温湿度传感器",
			Protocol:    "modbus",
			Category:    "环境",
			Description: "温湿度变送器（Modicon 保持寄存器，scale 按实际量程调整）",
			BuiltIn:     true,
			Points: []map[string]interface{}{
				{"name": "温度", "addr": "40001", "type": "INT16", "scale": 0.1},
				{"name": "湿度", "addr": "40002", "type": "INT16", "scale": 0.1},
			},
		},
		{
			Id:          "builtin-opcua-simulation",
			Name:        "OPC UA 仿真服务器",
			Protocol:    "opcua",
			Category:    "仿真",
			Description: "OPC UA Simulation Server 示例点位（NodeID 地址）",
			BuiltIn:     true,
			Points: []map[string]interface{}{
				{"name": "counter", "addr": "ns=3;i=1001", "type": "UINT32"},
				{"name": "sinusoid", "addr": "ns=3;i=1002", "type": "FLOAT64"},
			},
		},
		{
			Id:          "builtin-s7-1200-demo",
			Name:        "西门子 S7-1200 示例",
			Protocol:    "s7",
			Category:    "PLC",
			Description: "S7-1200 常用 DB/M 区点位（TIA Portal 绝对地址语法）",
			BuiltIn:     true,
			Points: []map[string]interface{}{
				{"name": "温度REAL", "addr": "DB1.DBD0", "type": "FLOAT32"},
				{"name": "计数DINT", "addr": "DB1.DBD4", "type": "INT32"},
				{"name": "运行标志", "addr": "DB1.DBX8.0", "type": "BOOL"},
				{"name": "MW0字", "addr": "MW0", "type": "INT16"},
				{"name": "M0.1位", "addr": "M0.1", "type": "BOOL"},
			},
		},
		{
			Id:          "builtin-iec104-typical",
			Name:        "IEC 104 典型遥信遥测遥脉",
			Protocol:    "iec104",
			Category:    "电力远动",
			Description: "子站典型点位：遥信(IOA 1-4) + 短浮点遥测(IOA 16385-16388) + 累计量遥脉(IOA 16401)，IOA 按实际子站调整",
			BuiltIn:     true,
			Points: []map[string]interface{}{
				{"name": "断路器1", "addr": "1", "type": "M_SP_NA_1"},
				{"name": "断路器2", "addr": "2", "type": "M_SP_NA_1"},
				{"name": "隔离开关", "addr": "3", "type": "M_DP_NA_1"},
				{"name": "告警信号", "addr": "4", "type": "M_SP_NA_1"},
				{"name": "A相电压", "addr": "16385", "type": "M_ME_NC_1"},
				{"name": "A相电流", "addr": "16386", "type": "M_ME_NC_1"},
				{"name": "有功功率", "addr": "16387", "type": "M_ME_NC_1"},
				{"name": "频率", "addr": "16388", "type": "M_ME_NC_1"},
				{"name": "正向有功总电能", "addr": "16401", "type": "M_IT_NA_1"},
			},
		},
		{
			Id:          "builtin-snmp-network",
			Name:        "网络设备 SNMP",
			Protocol:    "snmp",
			Category:    "IT基础设施",
			Description: "RFC 1213 标准 MIB-II 点位（OID 地址，适用于交换机/路由器）",
			BuiltIn:     true,
			Points: []map[string]interface{}{
				{"name": "系统运行时间", "addr": "1.3.6.1.2.1.1.3.0", "type": "UINT32"},
				{"name": "接口数量", "addr": "1.3.6.1.2.1.2.1.0", "type": "INT32"},
				{"name": "接口1入字节", "addr": "1.3.6.1.2.1.2.2.1.10.1", "type": "UINT32"},
				{"name": "接口1出字节", "addr": "1.3.6.1.2.1.2.2.1.16.1", "type": "UINT32"},
				{"name": "接口1状态", "addr": "1.3.6.1.2.2.1.8.1", "type": "INT32"},
			},
		},
		{
			Id:          "builtin-eip-logix",
			Name:        "EtherNet/IP Logix 示例",
			Protocol:    "eip",
			Category:    "PLC",
			Description: "罗克韦尔 Logix（CompactLogix/ControlLogix）示例点位（Tag 寻址，tag 由实际工程定义，按实际调整）",
			BuiltIn:     true,
			Points: []map[string]interface{}{
				{"name": "温度", "addr": "Temperature", "type": "FLOAT32"},
				{"name": "电机转速", "addr": "MotorSpeed", "type": "FLOAT32"},
				{"name": "产品计数", "addr": "ProductCount", "type": "INT32"},
				{"name": "运行标志", "addr": "Running", "type": "BOOL"},
			},
		},
		{
			Id:          "builtin-fins-csj",
			Name:        "欧姆龙 FINS 示例",
			Protocol:    "fins",
			Category:    "PLC",
			Description: "欧姆龙 CS/CJ 系列示例点位（DM/CIO/W/H 内存区，.位 读位，按实际配置调整）",
			BuiltIn:     true,
			Points: []map[string]interface{}{
				{"name": "温度REAL", "addr": "D100", "type": "FLOAT32"},
				{"name": "计数INT", "addr": "D102", "type": "INT16"},
				{"name": "输入位", "addr": "CIO0.0", "type": "BOOL"},
				{"name": "工作区字", "addr": "W10", "type": "INT16"},
				{"name": "保持区字", "addr": "H100", "type": "INT16"},
			},
		},
		{
			Id:          "builtin-mc-melsec",
			Name:        "三菱 MC 示例",
			Protocol:    "mc",
			Category:    "PLC",
			Description: "三菱 MELSEC MC 3E 示例点位（D/M/X/Y/TN/CN 软元件，X/Y 十六进制编号，按实际配置调整）",
			BuiltIn:     true,
			Points: []map[string]interface{}{
				{"name": "温度REAL", "addr": "D100", "type": "FLOAT32"},
				{"name": "计数DINT", "addr": "D200", "type": "INT32"},
				{"name": "内部继电器", "addr": "M0", "type": "BOOL"},
				{"name": "输入位", "addr": "X0", "type": "BOOL"},
				{"name": "输出位", "addr": "Y0", "type": "BOOL"},
				{"name": "定时器当前值", "addr": "TN5", "type": "INT16"},
				{"name": "计数器当前值", "addr": "CN10", "type": "INT16"},
			},
		},
		{
			Id:          "builtin-dlt645-meter",
			Name:        "DL/T 645 国标电表",
			Protocol:    "dlt645",
			Category:    "电力仪表",
			Description: "DL/T 645-2007 标准数据项（addr=数据标识 DI，小数位/符号由驱动按国标自动处理；12 位 BCD 表地址在节点 addr 配置）",
			BuiltIn:     true,
			Points: []map[string]interface{}{
				{"name": "正向有功总电能", "addr": "00-01-00-00"},
				{"name": "A相电压", "addr": "02-01-01-00"},
				{"name": "A相电流", "addr": "02-02-01-00"},
				{"name": "瞬时总有功功率", "addr": "02-03-00-00"},
			},
		},
	}
}
