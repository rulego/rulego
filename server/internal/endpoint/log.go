package endpoint

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	endpointApi "github.com/rulego/rulego/api/types/endpoint"
	"github.com/rulego/rulego/endpoint"
	"github.com/rulego/rulego/server/internal/constants"
	"github.com/rulego/rulego/server/internal/modules/runlog"
	"github.com/rulego/rulego/server/model"
	"github.com/rulego/rulego/server/services"
)

func (s *Server) registerLogRoutes(ep endpointApi.HttpEndpoint) {
	base := s.apiBasePath()

	// GET /logs/runs - 获取运行日志
	ep.GET(endpoint.NewRouter().From(base + "/logs/runs").Process(s.authWithPermission(constants.ResourceLog, "read")).Process(func(_ endpointApi.Router, exchange *endpointApi.Exchange) bool {
		runLogSvc, ok := getService[services.RunLogService](s, exchange, services.KeyRunLogService)
		if !ok {
			return false
		}
		username := metadataUsername(exchange)
		chainId := metadataValue(exchange, constants.KeyChainId)
		if chainId != "" && !validateId(chainId) {
			writeBadRequest(exchange, fmt.Errorf("invalid chain id"))
			return false
		}
		logId := strings.TrimSpace(exchange.In.GetParam("id"))

		if logId != "" {
			event, err := runLogSvc.Get(username, logId)
			if err != nil {
				exchange.Out.SetStatusCode(http.StatusNotFound)
				return false
			}
			writeJSON(exchange, event)
			return true
		}

		page := intParam(exchange.In.GetMsg(), constants.KeyPage, 1)
		size := intParam(exchange.In.GetMsg(), constants.KeySize, 20)

		var startTime, endTime time.Time
		if st := strings.TrimSpace(exchange.In.GetParam("startTime")); st != "" {
			if ms, err := strconv.ParseInt(st, 10, 64); err == nil && ms > 0 {
				startTime = time.UnixMilli(ms)
			}
		}
		if et := strings.TrimSpace(exchange.In.GetParam("endTime")); et != "" {
			if ms, err := strconv.ParseInt(et, 10, 64); err == nil && ms > 0 {
				endTime = time.UnixMilli(ms)
			}
		}

		events, total, err := runLogSvc.List(username, chainId, startTime, endTime, size, page)
		if err != nil {
			writeInternalError(exchange, err)
			return false
		}
		writeListResult(exchange, events, total, page, size)
		return true
	}).End())

	// DELETE /logs/runs - 删除运行日志
	ep.DELETE(endpoint.NewRouter().From(base + "/logs/runs").Process(s.authWithPermission(constants.ResourceLog, "delete")).Process(func(_ endpointApi.Router, exchange *endpointApi.Exchange) bool {
		runLogSvc, ok := getService[services.RunLogService](s, exchange, services.KeyRunLogService)
		if !ok {
			return false
		}
		username := metadataUsername(exchange)
		chainId := strings.TrimSpace(exchange.In.GetParam("chainId"))
		if chainId != "" && !validateId(chainId) {
			writeBadRequest(exchange, fmt.Errorf("invalid chain id"))
			return false
		}
		logId := strings.TrimSpace(exchange.In.GetParam("id"))

		var err error
		target := ""
		switch {
		case logId != "":
			err = runLogSvc.Delete(username, logId)
			target = "log:" + logId
		case chainId != "":
			err = runLogSvc.DeleteByChainId(username, chainId)
			target = "log:runs:" + chainId
		default:
			writeBadRequest(exchange, fmt.Errorf("chainId or id is required"))
			return false
		}
		if err != nil {
			s.auditWriteError(exchange, "log:delete", "", target, err)
			writeInternalError(exchange, err)
			return false
		}
		// 删除运行日志本身就是清痕动作，必须留审计
		s.auditRecord(exchange, model.AuditEvent{
			Actor:  username,
			Action: "log:delete",
			Target: target,
			Result: model.AuditResultOK,
		})
		writeNoContent(exchange)
		return true
	}).End())

	// GET /logs/debug - 获取节点调试日志（从内存存储读取）
	// scope=all：聚合基础链桶 + 全部实例桶（base@键），响应带 sources 来源清单；
	// 缺省只查指定链桶（旧行为）。source/instanceKey 可按来源过滤（配合 scope=all）
	ep.GET(endpoint.NewRouter().From(base + "/logs/debug").Process(s.authWithPermission(constants.ResourceLog, "read")).Process(func(_ endpointApi.Router, exchange *endpointApi.Exchange) bool {
		msg := exchange.In.GetMsg()
		chainId := msg.Metadata.GetValue(constants.KeyChainId)
		if chainId != "" && !validateId(chainId) {
			writeBadRequest(exchange, fmt.Errorf("invalid chain id"))
			return false
		}
		nodeId := msg.Metadata.GetValue(constants.KeyNodeId)
		page := intParam(msg, constants.KeyPage, 1)
		size := intParam(msg, constants.KeySize, 20)
		scope := msg.Metadata.GetValue("scope")
		source := msg.Metadata.GetValue("source")
		instanceKey := msg.Metadata.GetValue("instanceKey")

		if scope == "all" {
			names := s.instanceNames(metadataUsername(exchange), chainId, exchange)
			result := runlog.DefaultDebugDataStore.GetPageAggregated(metadataUsername(exchange), chainId, nodeId, page, size, source, instanceKey, names)
			writeJSON(exchange, result)
			return true
		}

		result := runlog.DefaultDebugDataStore.GetPage(metadataUsername(exchange), chainId, nodeId, page, size)
		writeJSON(exchange, result)
		return true
	}).End())
}

// instanceNames 实例键→名称映射（聚合查询的来源标签用）。查询失败静默降级为空，
// 前端回退显示键名
func (s *Server) instanceNames(username, chainId string, exchange *endpointApi.Exchange) map[string]string {
	names := make(map[string]string)
	instSvc, ok := getService[services.InstanceService](s, exchange, services.KeyRuleInstanceService)
	if !ok {
		return names
	}
	result, err := instSvc.ListInstancesPaged(username, chainId, 1, 0, "")
	if err != nil {
		return names
	}
	for _, st := range result.Items {
		if st.Name != "" {
			names[st.Key] = st.Name
		}
	}
	return names
}
