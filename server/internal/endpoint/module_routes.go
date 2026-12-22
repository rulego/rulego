package endpoint

import (
	"fmt"
	"reflect"
	"sort"

	"github.com/rulego/rulego/api/types/endpoint"
	"github.com/rulego/rulego/server/model"
	"github.com/rulego/rulego/server/services"
)

// registerModuleRoutes 收集容器里实现 services.RouteContributor 的服务并下发注册上下文。
// 键名排序保证注册顺序稳定；同一实例多键注册只发一次（按指针身份识别，值类型按键名各发一次）。
// 与内置路由同一条生命周期：端点创建时注册一次，之后随端点存活
func (s *Server) registerModuleRoutes(ep endpoint.HttpEndpoint) {
	names := s.container.Names()
	sort.Strings(names)
	seen := make(map[string]bool, len(names))
	for _, name := range names {
		svc, ok := s.container.Get(name)
		if !ok {
			continue
		}
		rc, ok := svc.(services.RouteContributor)
		if !ok {
			continue
		}
		key := name
		if v := reflect.ValueOf(svc); v.Kind() == reflect.Pointer {
			key = fmt.Sprintf("%p", svc)
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		rc.RegisterRoutes(moduleRouteContext{s: s, ep: ep})
	}
}

// moduleRouteContext services.RouteContext 的内置实现，把认证与审计交给模块路由
type moduleRouteContext struct {
	s  *Server
	ep endpoint.HttpEndpoint
}

func (c moduleRouteContext) Endpoint() endpoint.HttpEndpoint { return c.ep }

func (c moduleRouteContext) ApiBasePath() string { return c.s.apiBasePath() }

func (c moduleRouteContext) AuthWithPermission(resource, action string) func(endpoint.Router, *endpoint.Exchange) bool {
	return c.s.authWithPermission(resource, action)
}

func (c moduleRouteContext) AuthWithPermissionCompat(resource, action, legacyResource, legacyAction string) func(endpoint.Router, *endpoint.Exchange) bool {
	return c.s.authWithPermissionCompat(resource, action, legacyResource, legacyAction)
}

func (c moduleRouteContext) AuditRecord(exchange *endpoint.Exchange, event model.AuditEvent) {
	c.s.auditRecord(exchange, event)
}

func (c moduleRouteContext) AuditDenied(exchange *endpoint.Exchange, event model.AuditEvent, sampleKey string) {
	c.s.auditDenied(exchange, event, sampleKey)
}
