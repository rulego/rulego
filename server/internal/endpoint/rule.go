package endpoint

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/rulego/rulego/api/types"
	endpointApi "github.com/rulego/rulego/api/types/endpoint"
	"github.com/rulego/rulego/builtin/processor"
	"github.com/rulego/rulego/endpoint"
	"github.com/rulego/rulego/server/app"
	"github.com/rulego/rulego/server/internal/constants"
	"github.com/rulego/rulego/server/model"
	"github.com/rulego/rulego/server/services"
	"github.com/rulego/rulego/server/store"
)

// getRuleGoFunc 动态获取指定用户的规则引擎池
func (s *Server) getRuleGoFunc(exchange *endpointApi.Exchange) types.RuleEnginePool {
	username := metadataUsername(exchange)
	if username == "" {
		username = s.config.DefaultUsername
	}
	mgr, err := app.GetAs[services.EngineManager](s.container, services.KeyEngineManager)
	if err != nil {
		return nil
	}
	ue, err := mgr.GetOrCreate(username)
	if err != nil {
		exchange.In.SetError(fmt.Errorf("not found username=%s", username))
		return nil
	}
	return ue.Pool()
}

func (s *Server) registerRuleRoutes(ep endpointApi.HttpEndpoint) {
	base := s.apiBasePath()

	// GET /category/rule - 规则链分类枚举（供前端表单下拉 / 导航树分组）。
	// 走 /category 前缀：与 /rules/:id 不同层，天然不撞 httprouter 的静态段+通配冲突，
	// 无需像 /rule-categories 那样避让命名；未来可扩展 /category/component 等。
	// 优先走 ChainStatsProvider（存储索引统计）；未实现时回退到列表扫描。
	ep.GET(endpoint.NewRouter().From(base + "/category/rule").Process(s.authWithPermission(constants.ResourceRule, "read")).Process(func(_ endpointApi.Router, exchange *endpointApi.Exchange) bool {
		username := metadataUsername(exchange)
		catalog, ok := getService[services.ChainCatalog](s, exchange, services.KeyRuleCatalog)
		if !ok {
			return false
		}
		var counts map[string]int
		if provider, ok := catalog.(services.ChainStatsProvider); ok {
			stats, err := provider.ChainStats(username)
			if err != nil {
				writeInternalError(exchange, err)
				return false
			}
			counts = stats.Categories
			if counts == nil {
				counts = make(map[string]int)
			}
		} else {
			list, _, err := catalog.List(username, "", nil, nil, "", categoriesPageSize, 1)
			if err != nil {
				writeInternalError(exchange, err)
				return false
			}
			counts = make(map[string]int)
			for _, c := range list {
				if cat := chainCategory(c); cat != "" {
					counts[cat]++
				}
			}
		}
		items := sortedCountKeys(counts)
		writeJSON(exchange, map[string]interface{}{"items": items, "total": len(items), "counts": counts})
		return true
	}).End())

	// GET /rules - 获取规则链列表
	ep.GET(endpoint.NewRouter().From(base + "/rules").Process(s.authWithPermission(constants.ResourceRule, "read")).Process(func(_ endpointApi.Router, exchange *endpointApi.Exchange) bool {
		msg := exchange.In.GetMsg()
		username := metadataUsername(exchange)
		keywords := strings.TrimSpace(msg.Metadata.GetValue(constants.KeyKeywords))
		rootStr := strings.TrimSpace(msg.Metadata.GetValue(constants.KeyRoot))
		disabledStr := strings.TrimSpace(msg.Metadata.GetValue(constants.KeyDisabled))
		category := strings.TrimSpace(msg.Metadata.GetValue(constants.KeyCategory))
		page := intParam(msg, constants.KeyPage, 1)
		size := intParam(msg, constants.KeySize, 20)

		var root, disabled *bool
		if b, err := strconv.ParseBool(rootStr); err == nil {
			root = &b
		}
		if b, err := strconv.ParseBool(disabledStr); err == nil {
			disabled = &b
		}

		catalog, ok := getService[services.ChainCatalog](s, exchange, services.KeyRuleCatalog)
		if !ok {
			return false
		}
		list, total, err := catalog.List(username, keywords, root, disabled, category, size, page)
		if err != nil {
			writeInternalError(exchange, err)
			return false
		}
		writeListResult(exchange, list, total, page, size)
		return true
	}).End())

	// GET /rules/:id - 获取规则链 DSL
	ep.GET(endpoint.NewRouter().From(base + "/rules/:id").Process(s.authWithPermission(constants.ResourceRule, "read")).Process(func(_ endpointApi.Router, exchange *endpointApi.Exchange) bool {
		id := metadataValue(exchange, constants.KeyId)
		if !validateId(id) {
			writeBadRequest(exchange, fmt.Errorf("invalid rule chain id"))
			return false
		}
		catalog, ok := getService[services.ChainCatalog](s, exchange, services.KeyRuleCatalog)
		if !ok {
			return false
		}
		def, err := catalog.Get(metadataUsername(exchange), id)
		if err != nil {
			exchange.Out.SetStatusCode(http.StatusNotFound)
			return false
		}
		exchange.Out.SetBody(maybeGzipJSON(exchange, def))
		return true
	}).End())

	// POST /rules/:id - 保存规则链
	// 缺省为保存草稿（仅滚动留草稿自动快照）；?versionMark=1 记为手动版本
	ep.POST(endpoint.NewRouter().From(base + "/rules/:id").Process(s.authWithPermission(constants.ResourceRule, "write")).Process(func(_ endpointApi.Router, exchange *endpointApi.Exchange) bool {
		id := metadataValue(exchange, constants.KeyId)
		if !validateId(id) {
			writeBadRequest(exchange, fmt.Errorf("invalid rule chain id"))
			return false
		}
		admin, ok := getService[services.RuleAdminService](s, exchange, services.KeyRuleManager)
		if !ok {
			return false
		}
		username := metadataUsername(exchange)
		body := exchange.In.Body()
		// 保存前取旧 DSL 生成变更摘要；取不到按新建处理，不影响保存
		var detail string
		if catalog, ok := getService[services.ChainCatalog](s, exchange, services.KeyRuleCatalog); ok {
			oldDef, err := catalog.Get(username, id)
			if err == nil {
				detail = ruleChangeSummary(oldDef, body)
			} else {
				detail = ruleChangeSummary(nil, body)
			}
		}
		var op string
		var saveErr error
		if metadataValue(exchange, "versionMark") == "1" {
			op = "save-version"
			// 版本功能关闭或宿主未提供版本存储时退回普通保存；直接查容器，避免探测失败写 500
			if verSvc, err := app.GetAs[services.RuleVersionService](s.container, services.KeyRuleVersionService); err == nil {
				saveErr = verSvc.SaveVersion(username, id, body)
			} else {
				saveErr = admin.SaveAndLoad(username, id, body)
			}
		} else {
			op = "save-draft"
			saveErr = admin.SaveAndLoad(username, id, body)
		}
		if saveErr != nil {
			s.auditWriteError(exchange, "rule:write", op, "rule:"+id, saveErr)
			writeBadRequest(exchange, saveErr)
			return true
		}
		s.auditRecord(exchange, model.AuditEvent{
			Actor:  username,
			Action: "rule:write",
			Op:     op,
			Target: "rule:" + id,
			Result: model.AuditResultOK,
			Detail: detail,
		})
		return true
	}).End())

	// DELETE /rules/:id - 删除规则链
	ep.DELETE(endpoint.NewRouter().From(base + "/rules/:id").Process(s.authWithPermission(constants.ResourceRule, "delete")).Process(func(_ endpointApi.Router, exchange *endpointApi.Exchange) bool {
		id := metadataValue(exchange, constants.KeyId)
		if !validateId(id) {
			writeBadRequest(exchange, fmt.Errorf("invalid rule chain id"))
			return false
		}
		admin, ok := getService[services.RuleAdminService](s, exchange, services.KeyRuleManager)
		if !ok {
			return false
		}
		if err := admin.Delete(metadataUsername(exchange), id); err != nil {
			s.auditWriteError(exchange, "rule:delete", "", "rule:"+id, err)
			writeBadRequest(exchange, err)
			return false
		}
		s.auditRecord(exchange, model.AuditEvent{
			Actor:  metadataUsername(exchange),
			Action: "rule:delete",
			Target: "rule:" + id,
			Result: model.AuditResultOK,
		})
		writeNoContent(exchange)
		return true
	}).End())

	// POST /rules/:id/operate/:type - 部署/下线规则链
	ep.POST(endpoint.NewRouter().From(base + "/rules/:id/operate/:type").Process(s.authWithPermission(constants.ResourceRule, "operate")).Process(func(_ endpointApi.Router, exchange *endpointApi.Exchange) bool {
		chainId := metadataValue(exchange, constants.KeyId)
		if !validateId(chainId) {
			writeBadRequest(exchange, fmt.Errorf("invalid rule chain id"))
			return false
		}
		admin, ok := getService[services.RuleAdminService](s, exchange, services.KeyRuleManager)
		if !ok {
			return false
		}
		username := metadataUsername(exchange)
		opType := metadataValue(exchange, constants.KeyType)

		var opErr error
		switch opType {
		case "start":
			opErr = admin.Deploy(username, chainId)
		case "stop":
			opErr = admin.Undeploy(username, chainId)
		case "set-to-main":
			opErr = admin.SetMainChainId(username, chainId)
		default:
			exchange.Out.SetStatusCode(http.StatusBadRequest)
			exchange.Out.SetBody([]byte("unknown operate type: " + opType))
			return false
		}
		if opErr != nil {
			s.auditWriteError(exchange, "rule:operate", opType, "rule:"+chainId, opErr)
			writeBadRequest(exchange, opErr)
			return true
		}
		s.auditRecord(exchange, model.AuditEvent{
			Actor:  username,
			Action: "rule:operate",
			Op:     opType,
			Target: "rule:" + chainId,
			Result: model.AuditResultOK,
		})
		return true
	}).End())

	// 历史版本三端点：版本功能关闭或未注册版本服务时不注册（404）
	if _, err := app.GetAs[services.RuleVersionService](s.container, services.KeyRuleVersionService); err == nil {
		// GET /rules/:id/versions - 版本列表（元数据，不含 DSL）
		ep.GET(endpoint.NewRouter().From(base + "/rules/:id/versions").Process(s.authWithPermission(constants.ResourceRule, "read")).Process(func(_ endpointApi.Router, exchange *endpointApi.Exchange) bool {
			chainId := metadataValue(exchange, constants.KeyId)
			if !validateId(chainId) {
				writeBadRequest(exchange, fmt.Errorf("invalid rule chain id"))
				return false
			}
			verSvc, ok := getService[services.RuleVersionService](s, exchange, services.KeyRuleVersionService)
			if !ok {
				return false
			}
			msg := exchange.In.GetMsg()
			size := intParam(msg, constants.KeySize, 20)
			page := intParam(msg, constants.KeyPage, 1)
			items, total, err := verSvc.ListVersions(metadataUsername(exchange), chainId, size, page)
			if err != nil {
				writeInternalError(exchange, err)
				return false
			}
			writeListResult(exchange, items, total, page, size)
			return true
		}).End())

		// GET /rules/:id/versions/:versionId - 单个版本详情（含 DSL）
		ep.GET(endpoint.NewRouter().From(base + "/rules/:id/versions/:versionId").Process(s.authWithPermission(constants.ResourceRule, "read")).Process(func(_ endpointApi.Router, exchange *endpointApi.Exchange) bool {
			chainId := metadataValue(exchange, constants.KeyId)
			if !validateId(chainId) {
				writeBadRequest(exchange, fmt.Errorf("invalid rule chain id"))
				return false
			}
			verSvc, ok := getService[services.RuleVersionService](s, exchange, services.KeyRuleVersionService)
			if !ok {
				return false
			}
			ver, err := verSvc.GetVersion(metadataUsername(exchange), chainId, metadataValue(exchange, "versionId"))
			if err != nil {
				exchange.Out.SetStatusCode(http.StatusNotFound)
				return false
			}
			writeJSON(exchange, ver)
			return true
		}).End())

		// POST /rules/:id/versions/:versionId/rollback - 回滚到指定版本
		// 以该版 DSL 重新走保存（保存即部署），并产生一个 source=rollback 的新快照
		ep.POST(endpoint.NewRouter().From(base + "/rules/:id/versions/:versionId/rollback").Process(s.authWithPermission(constants.ResourceRule, "write")).Process(func(_ endpointApi.Router, exchange *endpointApi.Exchange) bool {
			chainId := metadataValue(exchange, constants.KeyId)
			if !validateId(chainId) {
				writeBadRequest(exchange, fmt.Errorf("invalid rule chain id"))
				return false
			}
			verSvc, ok := getService[services.RuleVersionService](s, exchange, services.KeyRuleVersionService)
			if !ok {
				return false
			}
			versionId := metadataValue(exchange, "versionId")
			username := metadataUsername(exchange)
			if err := verSvc.RollbackVersion(username, chainId, versionId); err != nil {
				s.auditWriteError(exchange, "rule:rollback", "", "rule:"+chainId, err)
				writeBadRequest(exchange, err)
				return true
			}
			s.auditRecord(exchange, model.AuditEvent{
				Actor:  username,
				Action: "rule:rollback",
				Target: "rule:" + chainId,
				Result: model.AuditResultOK,
				Detail: "回滚到版本 " + versionId,
			})
			writeNoContent(exchange)
			return true
		}).End())
	}

	// POST /rules/:id/notify/:msgType - 执行规则链（异步，不等待结果）
	// 运行日志由引擎层全局 OnRuleChainCompleted 回调统一记录（见 engine/manager.go），此处无需 per-call 选项。
	ep.POST(endpoint.NewRouter(endpointApi.RouterOptions.WithRuleGoFunc(s.getRuleGoFunc)).
		From(base + "/rules/:id/notify/:msgType").
		Process(s.authWithPermission(constants.ResourceRule, "execute")).
		Transform(s.transformRuleMsg).Process(s.resolveStartNode).
		To("chain:${id}${_targetNodePath}").
		End())

	// GET /rules/:id/latest - 获取最近修改的规则链
	ep.GET(endpoint.NewRouter().From(base + "/rules/:id/latest").Process(s.authWithPermission(constants.ResourceRule, "read")).Process(func(_ endpointApi.Router, exchange *endpointApi.Exchange) bool {
		catalog, ok := getService[services.ChainCatalog](s, exchange, services.KeyRuleCatalog)
		if !ok {
			return false
		}
		username := metadataUsername(exchange)
		if admin, _ := app.GetAs[services.RuleAdminService](s.container, services.KeyRuleManager); admin != nil {
			if latestId := admin.GetSetting(username, constants.SettingKeyLatestChainId); latestId != "" {
				if def, err := catalog.Get(username, latestId); err == nil {
					exchange.Out.SetBody(def)
					return true
				}
			}
		}
		exchange.Out.SetStatusCode(http.StatusNotFound)
		return false
	}).End())

	// GET /rules/:id/status - aggregate rule-chain connection status (nodes + endpoint)
	ep.GET(endpoint.NewRouter().From(base + "/rules/:id/status").Process(s.authWithPermission(constants.ResourceRule, "read")).Process(func(_ endpointApi.Router, exchange *endpointApi.Exchange) bool {
		chainId := metadataValue(exchange, constants.KeyId)
		if !validateId(chainId) {
			writeBadRequest(exchange, fmt.Errorf("invalid rule chain id"))
			return false
		}
		pool := s.getRuleGoFunc(exchange)
		if pool == nil {
			return false
		}
		eng, ok := pool.Get(chainId)
		if !ok {
			// 规则链未加载（未保存或未部署），返回空状态而非 404
			// 这样前端可以正常处理新创建的规则链（如 __scratch__）
			exchange.Out.Headers().Set("Content-Type", "application/json")
			exchange.Out.SetBody([]byte("{}"))
			return true
		}
		// ChainStatusesGetter is an optional ChainCtx capability; assert at the call site.
		var statuses map[string]types.StatusInfo
		if g, ok := eng.RootRuleChainCtx().(types.ChainStatusesGetter); ok {
			statuses = g.Statuses()
		} else {
			statuses = map[string]types.StatusInfo{}
		}
		body, err := json.Marshal(statuses)
		if err != nil {
			writeInternalError(exchange, err)
			return false
		}
		exchange.Out.Headers().Set("Content-Type", "application/json")
		exchange.Out.SetBody(body)
		return true
	}).End())

	// POST /rules/:id/base - 保存规则链基础信息
	ep.POST(endpoint.NewRouter().From(base + "/rules/:id/base").Process(s.authWithRuleWrite()).Process(func(_ endpointApi.Router, exchange *endpointApi.Exchange) bool {
		id := metadataValue(exchange, constants.KeyId)
		if !validateId(id) {
			writeBadRequest(exchange, fmt.Errorf("invalid rule chain id"))
			return false
		}
		admin, ok := getService[services.RuleAdminService](s, exchange, services.KeyRuleManager)
		if !ok {
			return false
		}
		var baseInfo types.RuleChainBaseInfo
		if err := json.Unmarshal(exchange.In.Body(), &baseInfo); err != nil {
			writeBadRequest(exchange, err)
			return false
		}
		// 新建链缺省 disabled=false 时按旧语义建即部署；无 rule:operate 权限时只落库不上线
		if metadataValue(exchange, ruleOperateMetaKey) != "1" {
			baseInfo.Disabled = true
		}
		if err := admin.SaveBaseInfo(metadataUsername(exchange), metadataValue(exchange, constants.KeyId), baseInfo); err != nil {
			s.auditWriteError(exchange, "rule:write", "base", "rule:"+metadataValue(exchange, constants.KeyId), err)
			writeBadRequest(exchange, err)
			return true
		}
		s.auditRecord(exchange, model.AuditEvent{
			Actor:  metadataUsername(exchange),
			Action: "rule:write",
			Op:     "base",
			Target: "rule:" + metadataValue(exchange, constants.KeyId),
			Result: model.AuditResultOK,
		})
		return true
	}).End())

	// POST /rules/:id/config/:varType - 保存规则链配置
	ep.POST(endpoint.NewRouter().From(base + "/rules/:id/config/:varType").Process(s.authWithPermission(constants.ResourceRule, "write")).Process(func(_ endpointApi.Router, exchange *endpointApi.Exchange) bool {
		id := metadataValue(exchange, constants.KeyId)
		if !validateId(id) {
			writeBadRequest(exchange, fmt.Errorf("invalid rule chain id"))
			return false
		}
		admin, ok := getService[services.RuleAdminService](s, exchange, services.KeyRuleManager)
		if !ok {
			return false
		}
		var configData interface{}
		if err := json.Unmarshal(exchange.In.Body(), &configData); err != nil {
			writeBadRequest(exchange, err)
			return false
		}
		if err := admin.SaveConfiguration(metadataUsername(exchange), metadataValue(exchange, constants.KeyId), metadataValue(exchange, "varType"), configData); err != nil {
			s.auditWriteError(exchange, "rule:write", "config", "rule:"+metadataValue(exchange, constants.KeyId), err)
			writeBadRequest(exchange, err)
			return true
		}
		s.auditRecord(exchange, model.AuditEvent{
			Actor:  metadataUsername(exchange),
			Action: "rule:write",
			Op:     "config",
			Target: "rule:" + metadataValue(exchange, constants.KeyId),
			Result: model.AuditResultOK,
		})
		return true
	}).End())

	// POST /rules/:id/execute/:msgType - 同步执行规则链，等待结果返回
	ep.POST(endpoint.NewRouter(endpointApi.RouterOptions.WithRuleGoFunc(s.getRuleGoFunc)).
		From(base + "/rules/:id/execute/:msgType").
		Process(s.authWithPermission(constants.ResourceRule, "execute")).
		Transform(s.transformRuleMsg).Process(s.resolveStartNode).
		Process(func(_ endpointApi.Router, exchange *endpointApi.Exchange) bool {
			exchange.Out.Headers().Set("Content-Type", "application/json")
			return true
		}).To("chain:${id}${_targetNodePath}").Process(func(_ endpointApi.Router, exchange *endpointApi.Exchange) bool {
		if err := exchange.Out.GetError(); err != nil {
			exchange.Out.SetStatusCode(http.StatusBadRequest)
			exchange.Out.SetBody([]byte(err.Error()))
		} else {
			outMsg := exchange.Out.GetMsg()
			exchange.Out.SetBody([]byte(outMsg.GetData()))
		}
		return true
	}).Wait().End())

	// 实例管理。实例运行 id 为 链id@键，参数内嵌链 DSL 的 additionalInfo.instances，
	// 增删改启停都写回链文件；带实例的链端点只在实例上运行，链本身以关闭端点的默认
	// 执行器常驻引擎池，承接按链 id 的执行（execute/notify/子链调用）。
	// GET /rules/:id/instances - 实例列表（含运行状态）。支持 page/size/keywords：
	// page≥1；size>0 分页（上限 model.MaxInstancePageSize），缺省或非法不分页返回全部；
	// keywords 对键/名不区分大小写包含匹配。响应附 total（过滤后）与全量口径的
	// runningTotal/stoppedTotal
	ep.GET(endpoint.NewRouter().From(base + "/rules/:id/instances").Process(s.authWithPermission(constants.ResourceRule, "read")).Process(func(_ endpointApi.Router, exchange *endpointApi.Exchange) bool {
		chainId := metadataValue(exchange, constants.KeyId)
		if !validateId(chainId) {
			writeBadRequest(exchange, fmt.Errorf("invalid rule chain id"))
			return false
		}
		instSvc, ok := getService[services.InstanceService](s, exchange, services.KeyRuleInstanceService)
		if !ok {
			return false
		}
		msg := exchange.In.GetMsg()
		page := 1
		if n, err := strconv.Atoi(msg.Metadata.GetValue(constants.KeyPage)); err == nil && n >= 1 {
			page = n
		}
		size := 0
		if n, err := strconv.Atoi(msg.Metadata.GetValue(constants.KeySize)); err == nil && n >= 1 {
			size = n
			if size > model.MaxInstancePageSize {
				size = model.MaxInstancePageSize
			}
		}
		result, err := instSvc.ListInstancesPaged(metadataUsername(exchange), chainId, page, size, msg.Metadata.GetValue(constants.KeyKeywords))
		if err != nil {
			if store.IsRuleChainNotFound(err) {
				exchange.Out.SetStatusCode(http.StatusNotFound)
			} else {
				writeInternalError(exchange, err)
			}
			return false
		}
		writeJSON(exchange, result)
		return true
	}).End())

	// POST /rules/:id/instances - 新增实例
	ep.POST(endpoint.NewRouter().From(base + "/rules/:id/instances").Process(s.authWithPermission(constants.ResourceRule, "write")).Process(func(_ endpointApi.Router, exchange *endpointApi.Exchange) bool {
		chainId := metadataValue(exchange, constants.KeyId)
		if !validateId(chainId) {
			writeBadRequest(exchange, fmt.Errorf("invalid rule chain id"))
			return false
		}
		instSvc, ok := getService[services.InstanceService](s, exchange, services.KeyRuleInstanceService)
		if !ok {
			return false
		}
		var inst model.ChainInstance
		if err := json.Unmarshal(exchange.In.Body(), &inst); err != nil {
			writeBadRequest(exchange, err)
			return false
		}
		if err := instSvc.CreateInstance(metadataUsername(exchange), chainId, inst); err != nil {
			s.auditWriteError(exchange, "rule:instance", "create", "rule:"+chainId+"@"+inst.Key, err)
			writeBadRequest(exchange, err)
			return false
		}
		s.auditRecord(exchange, model.AuditEvent{
			Actor:  metadataUsername(exchange),
			Action: "rule:instance",
			Op:     "create",
			Target: "rule:" + chainId + "@" + inst.Key,
			Result: model.AuditResultOK,
		})
		return true
	}).End())

	// PUT /rules/:id/instances/:key - 更新实例（名称/参数/启停）
	ep.PUT(endpoint.NewRouter().From(base + "/rules/:id/instances/:key").Process(s.authWithPermission(constants.ResourceRule, "write")).Process(func(_ endpointApi.Router, exchange *endpointApi.Exchange) bool {
		chainId, key := metadataValue(exchange, constants.KeyId), metadataValue(exchange, "key")
		if !validateId(chainId) || !model.IsValidInstanceKey(key) {
			writeBadRequest(exchange, fmt.Errorf("invalid rule chain id or instance key"))
			return false
		}
		instSvc, ok := getService[services.InstanceService](s, exchange, services.KeyRuleInstanceService)
		if !ok {
			return false
		}
		var inst model.ChainInstance
		if err := json.Unmarshal(exchange.In.Body(), &inst); err != nil {
			writeBadRequest(exchange, err)
			return false
		}
		if err := instSvc.UpdateInstance(metadataUsername(exchange), chainId, key, inst); err != nil {
			s.auditWriteError(exchange, "rule:instance", "update", "rule:"+chainId+"@"+key, err)
			writeBadRequest(exchange, err)
			return false
		}
		s.auditRecord(exchange, model.AuditEvent{
			Actor:  metadataUsername(exchange),
			Action: "rule:instance",
			Op:     "update",
			Target: "rule:" + chainId + "@" + key,
			Result: model.AuditResultOK,
		})
		return true
	}).End())

	// DELETE /rules/:id/instances/:key - 删除实例
	ep.DELETE(endpoint.NewRouter().From(base + "/rules/:id/instances/:key").Process(s.authWithPermission(constants.ResourceRule, "delete")).Process(func(_ endpointApi.Router, exchange *endpointApi.Exchange) bool {
		chainId, key := metadataValue(exchange, constants.KeyId), metadataValue(exchange, "key")
		if !validateId(chainId) || !model.IsValidInstanceKey(key) {
			writeBadRequest(exchange, fmt.Errorf("invalid rule chain id or instance key"))
			return false
		}
		instSvc, ok := getService[services.InstanceService](s, exchange, services.KeyRuleInstanceService)
		if !ok {
			return false
		}
		if err := instSvc.DeleteInstance(metadataUsername(exchange), chainId, key); err != nil {
			s.auditWriteError(exchange, "rule:instance", "delete", "rule:"+chainId+"@"+key, err)
			writeBadRequest(exchange, err)
			return false
		}
		s.auditRecord(exchange, model.AuditEvent{
			Actor:  metadataUsername(exchange),
			Action: "rule:instance",
			Op:     "delete",
			Target: "rule:" + chainId + "@" + key,
			Result: model.AuditResultOK,
		})
		writeNoContent(exchange)
		return true
	}).End())

	// POST /rules/:id/instances/:key/operate/:type - 启停单个实例（start/stop）。
	// 拿实例运行 id 调 /rules/:id/operate/:type 效果相同
	ep.POST(endpoint.NewRouter().From(base + "/rules/:id/instances/:key/operate/:type").Process(s.authWithPermission(constants.ResourceRule, "operate")).Process(func(_ endpointApi.Router, exchange *endpointApi.Exchange) bool {
		chainId, key := metadataValue(exchange, constants.KeyId), metadataValue(exchange, "key")
		opType := metadataValue(exchange, constants.KeyType)
		if !validateId(chainId) || !model.IsValidInstanceKey(key) {
			writeBadRequest(exchange, fmt.Errorf("invalid rule chain id or instance key"))
			return false
		}
		instSvc, ok := getService[services.InstanceService](s, exchange, services.KeyRuleInstanceService)
		if !ok {
			return false
		}
		if err := instSvc.OperateInstance(metadataUsername(exchange), chainId, key, opType); err != nil {
			s.auditWriteError(exchange, "rule:instance", opType, "rule:"+chainId+"@"+key, err)
			writeBadRequest(exchange, err)
			return false
		}
		s.auditRecord(exchange, model.AuditEvent{
			Actor:  metadataUsername(exchange),
			Action: "rule:instance",
			Op:     opType,
			Target: "rule:" + chainId + "@" + key,
			Result: model.AuditResultOK,
		})
		return true
	}).End())

	// POST /rules/:id/try/:msgType - 用一组临时变量试跑一次：编译一次性引擎、跑完即弃，
	// 不进引擎池不落库。body=消息体（同 execute）；变量放查询参数 vars（JSON 对象，
	// 同名键覆盖链默认值）；_fromNodeId/_onlyNodeId 与 execute 同义
	ep.POST(endpoint.NewRouter().From(base + "/rules/:id/try/:msgType").
		Process(s.authWithPermission(constants.ResourceRule, "execute")).
		Process(s.transformRuleMsg).Process(s.resolveStartNode).
		Process(func(_ endpointApi.Router, exchange *endpointApi.Exchange) bool {
			chainId := metadataValue(exchange, constants.KeyId)
			if !validateId(chainId) {
				writeBadRequest(exchange, fmt.Errorf("invalid rule chain id"))
				return false
			}
			instSvc, ok := getService[services.InstanceService](s, exchange, services.KeyRuleInstanceService)
			if !ok {
				return false
			}
			msg := exchange.In.GetMsg()
			vars := map[string]string{}
			if raw := msg.Metadata.GetValue("vars"); raw != "" {
				if err := json.Unmarshal([]byte(raw), &vars); err != nil {
					writeBadRequest(exchange, fmt.Errorf("invalid vars: %v", err))
					return false
				}
				// vars 是试跑接口的保留参数，不是消息元数据
				msg.Metadata.Delete("vars")
			}
			out, err := instSvc.TryRun(metadataUsername(exchange), chainId, vars, *msg)
			if err != nil {
				exchange.Out.SetStatusCode(http.StatusBadRequest)
				exchange.Out.SetBody([]byte(err.Error()))
				return false
			}
			exchange.Out.Headers().Set("Content-Type", "application/json")
			exchange.Out.SetBody([]byte(out.GetData()))
			return true
		}).End())

	// POST /rules/:id/instances-batch - 批量新增实例，body={"items":[实例...]}，
	// 整批生效或整批拒绝。路径不放在 /instances/ 下：那一层已有 :key 参数路由
	ep.POST(endpoint.NewRouter().From(base + "/rules/:id/instances-batch").Process(s.authWithPermission(constants.ResourceRule, "write")).Process(func(_ endpointApi.Router, exchange *endpointApi.Exchange) bool {
		chainId := metadataValue(exchange, constants.KeyId)
		if !validateId(chainId) {
			writeBadRequest(exchange, fmt.Errorf("invalid rule chain id"))
			return false
		}
		instSvc, ok := getService[services.InstanceService](s, exchange, services.KeyRuleInstanceService)
		if !ok {
			return false
		}
		var req struct {
			Items []model.ChainInstance `json:"items"`
		}
		if err := json.Unmarshal(exchange.In.Body(), &req); err != nil {
			writeBadRequest(exchange, err)
			return false
		}
		if err := instSvc.CreateInstances(metadataUsername(exchange), chainId, req.Items); err != nil {
			s.auditWriteError(exchange, "rule:instance", "batchCreate", "rule:"+chainId, err)
			writeBadRequest(exchange, err)
			return false
		}
		s.auditRecord(exchange, model.AuditEvent{
			Actor:  metadataUsername(exchange),
			Action: "rule:instance",
			Op:     "batchCreate",
			Target: "rule:" + chainId,
			Result: model.AuditResultOK,
		})
		writeNoContent(exchange)
		return true
	}).End())

	// POST /rules/:id/v1/chat/completions - OpenAI 兼容路由
	// from 配置标记 streaming=true：fasthttp endpoint 据此走流式执行路径
	// （handler 提前返回 + bodyStreamWriter 增量推送），保证 SSE 实时送达；
	// rest endpoint 忽略该标记（net/http 原生支持 handler 内 Flush）。
	ep.POST(endpoint.NewRouter().From(base+"/rules/:id/v1/chat/completions", types.Configuration{
		endpointApi.ConfigKeyStreaming: true,
	}).Process(s.authWithPermission(constants.ResourceRule, "execute")).Process(func(_ endpointApi.Router, exchange *endpointApi.Exchange) bool {
		// 直通端点逐次消耗上游 LLM 配额，按用户限流兜底（阈值见 config 的 chat_max_requests）
		if !chatLimiter.check(chatLimiterKeyOf(exchange)) {
			exchange.Out.SetStatusCode(http.StatusTooManyRequests)
			exchange.Out.SetBody([]byte(`{"error":"too many chat requests, please try again later"}`))
			return false
		}
		executor, ok := getService[services.ChainExecutor](s, exchange, services.KeyRuleExecutor)
		if !ok {
			return false
		}
		var body map[string]interface{}
		if err := json.Unmarshal(exchange.In.Body(), &body); err != nil {
			writeBadRequest(exchange, err)
			return false
		}
		stream, _ := body[constants.MetaStream].(bool)

		msg := exchange.In.GetMsg()
		msg.DataType = types.JSON
		msg.SetData(string(exchange.In.Body()))
		if stream {
			msg.Metadata.PutValue(constants.MetaStream, types.ValueTrue)
		}

		chainId := metadataValue(exchange, constants.KeyId)
		ruleMsg := types.NewMsg(0, constants.MsgTypeChatCompletions, types.JSON, msg.Metadata, string(exchange.In.Body()))
		ruleMsg.Metadata.PutValue(constants.ParamTriggerSource, "chat")

		// Use WithOnEnd to capture the rule chain output and format as OpenAI response
		// 注入请求用户身份到执行上下文，确保系统智能体的 MCP 工具操作正确的用户空间
		execCtx := services.ContextWithMCPRequestingUser(context.Background(), metadataUsername(exchange))
		if err := executor.ExecuteAndWait(metadataUsername(exchange), chainId, ruleMsg,
			types.WithContext(execCtx),
			types.WithOnEnd(func(ctx types.RuleContext, endMsg types.RuleMsg, err error, relationType string) {
				if err != nil {
					exchange.Out.SetError(err)
				}
				// Set the output message on exchange.Out so the processor can read it
				exchange.Out.SetMsg(&endMsg)
				// Use openaiStreamingResponse processor to format the response
				if p, ok := processor.OutBuiltins.Get("openaiStreamingResponse"); ok {
					p(nil, exchange)
				}
			}),
		); err != nil {
			writeBadRequest(exchange, err)
		}
		return true
	}).End())
}

// transformRuleMsg 预处理消息：设置 ID、类型、headers 到 metadata
func (s *Server) transformRuleMsg(_ endpointApi.Router, exchange *endpointApi.Exchange) bool {
	msg := exchange.In.GetMsg()
	if msgId := exchange.In.GetParam(constants.KeyMsgId); msgId != "" {
		msg.Id = msgId
	}
	msg.Type = exchange.In.GetMsg().Metadata.GetValue(constants.KeyMsgType)
	if exchange.In.GetMsg().Metadata.GetValue(constants.ParamHeadersToMetadata) == types.ValueTrue {
		headers := exchange.In.Headers()
		for k := range headers {
			msg.Metadata.PutValue(k, headers.Get(k))
		}
	}
	// editor 手动运行(_debugMode)标记为 manual，其余 http
	if msg.Metadata.GetValue(types.KeyDebugMode) == types.ValueTrue {
		msg.Metadata.PutValue(constants.ParamTriggerSource, "manual")
	} else {
		msg.Metadata.PutValue(constants.ParamTriggerSource, "http")
	}
	return true
}

// resolveStartNode 从查询参数中读取 _fromNodeId 和 _onlyNodeId，设置 _targetNodePath 元数据
func (s *Server) resolveStartNode(_ endpointApi.Router, exchange *endpointApi.Exchange) bool {
	msg := exchange.In.GetMsg()
	onlyNodeId := msg.Metadata.GetValue(constants.ParamOnlyNodeId)
	fromNodeId := msg.Metadata.GetValue(constants.ParamFromNodeId)
	if onlyNodeId != "" {
		msg.Metadata.PutValue(constants.ParamTargetNodePath, ":"+onlyNodeId)
		msg.Metadata.PutValue(types.KeySkipTellNext, types.ValueTrue)
	} else if fromNodeId != "" {
		msg.Metadata.PutValue(constants.ParamTargetNodePath, ":"+fromNodeId)
	} else {
		msg.Metadata.PutValue(constants.ParamTargetNodePath, "")
	}
	return true
}
