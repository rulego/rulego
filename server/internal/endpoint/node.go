package endpoint

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/rulego/rulego/api/types"
	endpointApi "github.com/rulego/rulego/api/types/endpoint"
	"github.com/rulego/rulego/endpoint"
	"github.com/rulego/rulego/node_pool"
	"github.com/rulego/rulego/server/app"
	"github.com/rulego/rulego/server/internal/constants"
	"github.com/rulego/rulego/server/model"
	"github.com/rulego/rulego/server/services"
)

func (s *Server) registerNodeRoutes(ep endpointApi.HttpEndpoint) {
	base := s.apiBasePath()

	// GET /shared-nodes - 获取共享节点列表
	ep.GET(endpoint.NewRouter().From(base + "/shared-nodes").Process(s.authWithPermission(constants.ResourceComponent, "read")).Process(func(_ endpointApi.Router, exchange *endpointApi.Exchange) bool {
		nodeSvc, ok := getService[services.NodeService](s, exchange, services.KeyNodeService)
		if !ok {
			return false
		}
		msg := exchange.In.GetMsg()
		list, total, err := nodeSvc.ListNodePool(
			metadataUsername(exchange),
			intParam(msg, constants.KeyPage, 1),
			intParam(msg, constants.KeySize, 20),
			strings.TrimSpace(msg.Metadata.GetValue(constants.KeyKeywords)),
			strings.TrimSpace(msg.Metadata.GetValue(constants.KeyType)),
		)
		if err != nil {
			writeInternalError(exchange, err)
			return false
		}
		writeListResult(exchange, list, total, intParam(msg, constants.KeyPage, 1), intParam(msg, constants.KeySize, 20))
		return true
	}).End())

	// GET /shared-node-statuses - 共享节点连接状态
	// 不能挂在 /shared-nodes/ 下：httprouter 同一方法树内静态段与 :id 通配符不能共存
	ep.GET(endpoint.NewRouter().From(base + "/shared-node-statuses").Process(s.authWithPermission(constants.ResourceComponent, "read")).Process(func(_ endpointApi.Router, exchange *endpointApi.Exchange) bool {
		username := metadataUsername(exchange)
		if username == "" {
			username = s.config.DefaultUsername
		}
		mgr, err := app.GetAs[services.EngineManager](s.container, services.KeyEngineManager)
		if err != nil {
			writeInternalError(exchange, err)
			return false
		}
		ue, err := mgr.GetOrCreate(username)
		if err != nil {
			writeInternalError(exchange, err)
			return false
		}
		pool, ok := ue.RuleConfig().NodePool.(*node_pool.NodePool)
		exchange.Out.Headers().Set("Content-Type", "application/json")
		if !ok {
			exchange.Out.SetBody([]byte("{}"))
			return true
		}
		body, err := json.Marshal(pool.Statuses())
		if err != nil {
			writeInternalError(exchange, err)
			return false
		}
		exchange.Out.SetBody(body)
		return true
	}).End())

	// POST /shared-nodes/:id/:type - 添加/更新共享节点
	ep.POST(endpoint.NewRouter().From(base + "/shared-nodes/:id/:type").Process(s.authWithPermission(constants.ResourceComponent, "write")).Process(func(_ endpointApi.Router, exchange *endpointApi.Exchange) bool {
		nodeSvc, ok := getService[services.NodeService](s, exchange, services.KeyNodeService)
		if !ok {
			return false
		}
		username := metadataUsername(exchange)
		var saveErr error
		if metadataValue(exchange, constants.KeyType) == "endpoint" {
			var endpointDef types.EndpointDsl
			if err := json.Unmarshal(exchange.In.Body(), &endpointDef); err != nil {
				writeBadRequest(exchange, err)
				return false
			}
			saveErr = nodeSvc.SaveNodePoolEndpoint(username, endpointDef)
		} else {
			var node types.RuleNode
			if err := json.Unmarshal(exchange.In.Body(), &node); err != nil {
				writeBadRequest(exchange, err)
				return false
			}
			saveErr = nodeSvc.SaveNodePoolNode(username, node)
		}
		if saveErr != nil {
			s.auditWriteError(exchange, "component:write", "shared-node", "shared-node:"+metadataValue(exchange, constants.KeyId), saveErr)
			writeBadRequest(exchange, saveErr)
			return false
		}
		s.auditRecord(exchange, model.AuditEvent{
			Actor:  username,
			Action: "component:write",
			Op:     "shared-node",
			Target: "shared-node:" + metadataValue(exchange, constants.KeyId),
			Result: model.AuditResultOK,
		})
		return true
	}).End())

	// GET /shared-nodes/:id/:type - 获取共享节点
	ep.GET(endpoint.NewRouter().From(base + "/shared-nodes/:id/:type").Process(s.authWithPermission(constants.ResourceComponent, "read")).Process(func(_ endpointApi.Router, exchange *endpointApi.Exchange) bool {
		nodeSvc, ok := getService[services.NodeService](s, exchange, services.KeyNodeService)
		if !ok {
			return false
		}
		node, err := nodeSvc.GetNodePool(metadataUsername(exchange), metadataValue(exchange, constants.KeyId), metadataValue(exchange, constants.KeyType))
		if err != nil {
			writeInternalError(exchange, err)
			return false
		}
		if node == nil {
			exchange.Out.SetStatusCode(http.StatusNotFound)
			return false
		}
		writeJSON(exchange, node)
		return true
	}).End())

	// DELETE /shared-nodes/:id/:type - 删除共享节点
	ep.DELETE(endpoint.NewRouter().From(base + "/shared-nodes/:id/:type").Process(s.authWithPermission(constants.ResourceComponent, "delete")).Process(func(_ endpointApi.Router, exchange *endpointApi.Exchange) bool {
		nodeSvc, ok := getService[services.NodeService](s, exchange, services.KeyNodeService)
		if !ok {
			return false
		}
		if err := nodeSvc.DeleteNodePool(metadataUsername(exchange), metadataValue(exchange, constants.KeyId), metadataValue(exchange, constants.KeyType)); err != nil {
			s.auditWriteError(exchange, "component:delete", "shared-node", "shared-node:"+metadataValue(exchange, constants.KeyId), err)
			writeBadRequest(exchange, err)
			return false
		}
		s.auditRecord(exchange, model.AuditEvent{
			Actor:  metadataUsername(exchange),
			Action: "component:delete",
			Op:     "shared-node",
			Target: "shared-node:" + metadataValue(exchange, constants.KeyId),
			Result: model.AuditResultOK,
		})
		writeNoContent(exchange)
		return true
	}).End())

	// GET /dynamic-components - 获取动态组件列表
	ep.GET(endpoint.NewRouter().From(base + "/dynamic-components").Process(s.authWithPermission(constants.ResourceComponent, "read")).Process(func(_ endpointApi.Router, exchange *endpointApi.Exchange) bool {
		nodeSvc, ok := getService[services.NodeService](s, exchange, services.KeyNodeService)
		if !ok {
			return false
		}
		msg := exchange.In.GetMsg()
		list, total, err := nodeSvc.ListComponents(
			metadataUsername(exchange),
			strings.TrimSpace(msg.Metadata.GetValue(constants.KeyKeywords)),
			intParam(msg, constants.KeySize, 20),
			intParam(msg, constants.KeyPage, 1),
		)
		if err != nil {
			writeInternalError(exchange, err)
			return false
		}
		writeListResult(exchange, list, total, intParam(msg, constants.KeyPage, 1), intParam(msg, constants.KeySize, 20))
		return true
	}).End())

	// GET /dynamic-components/:id - 获取动态组件 DSL
	ep.GET(endpoint.NewRouter().From(base + "/dynamic-components/:id").Process(s.authWithPermission(constants.ResourceComponent, "read")).Process(func(_ endpointApi.Router, exchange *endpointApi.Exchange) bool {
		if !validateId(metadataValue(exchange, constants.KeyId)) {
			writeBadRequest(exchange, fmt.Errorf("invalid component id"))
			return false
		}
		nodeSvc, ok := getService[services.NodeService](s, exchange, services.KeyNodeService)
		if !ok {
			return false
		}
		def, err := nodeSvc.GetComponent(metadataUsername(exchange), metadataValue(exchange, constants.KeyId))
		if err != nil {
			exchange.Out.SetStatusCode(404)
			return false
		}
		exchange.Out.SetBody(def)
		return true
	}).End())

	// POST /dynamic-components/:id - 安装/升级动态组件
	ep.POST(endpoint.NewRouter().From(base + "/dynamic-components/:id").Process(s.authWithPermission(constants.ResourceComponent, "write")).Process(func(_ endpointApi.Router, exchange *endpointApi.Exchange) bool {
		if !validateId(metadataValue(exchange, constants.KeyId)) {
			writeBadRequest(exchange, fmt.Errorf("invalid component id"))
			return false
		}
		nodeSvc, ok := getService[services.NodeService](s, exchange, services.KeyNodeService)
		if !ok {
			return false
		}
		if err := nodeSvc.UpgradeComponent(metadataUsername(exchange), metadataValue(exchange, constants.KeyId), exchange.In.Body()); err != nil {
			s.auditWriteError(exchange, "component:write", "component", "component:"+metadataValue(exchange, constants.KeyId), err)
			writeBadRequest(exchange, err)
			return false
		}
		s.auditRecord(exchange, model.AuditEvent{
			Actor:  metadataUsername(exchange),
			Action: "component:write",
			Op:     "component",
			Target: "component:" + metadataValue(exchange, constants.KeyId),
			Result: model.AuditResultOK,
		})
		return true
	}).End())

	// DELETE /dynamic-components/:id - 卸载动态组件
	ep.DELETE(endpoint.NewRouter().From(base + "/dynamic-components/:id").Process(s.authWithPermission(constants.ResourceComponent, "delete")).Process(func(_ endpointApi.Router, exchange *endpointApi.Exchange) bool {
		if !validateId(metadataValue(exchange, constants.KeyId)) {
			writeBadRequest(exchange, fmt.Errorf("invalid component id"))
			return false
		}
		nodeSvc, ok := getService[services.NodeService](s, exchange, services.KeyNodeService)
		if !ok {
			return false
		}
		if err := nodeSvc.UninstallComponent(metadataUsername(exchange), metadataValue(exchange, constants.KeyId)); err != nil {
			s.auditWriteError(exchange, "component:delete", "component", "component:"+metadataValue(exchange, constants.KeyId), err)
			writeBadRequest(exchange, err)
			return false
		}
		s.auditRecord(exchange, model.AuditEvent{
			Actor:  metadataUsername(exchange),
			Action: "component:delete",
			Op:     "component",
			Target: "component:" + metadataValue(exchange, constants.KeyId),
			Result: model.AuditResultOK,
		})
		writeNoContent(exchange)
		return true
	}).End())
}
