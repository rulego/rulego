package services

import (
	"github.com/rulego/rulego/api/types/endpoint"
	"github.com/rulego/rulego/server/model"
)

// RouteContributor 模块自带 HTTP 路由的扩展点。REST 端点注册完内置路由后，
// 收集容器里实现本接口的服务，逐个下发 RouteContext；模块据此把自家路由
// 注册进同一个端点，拿到与内置路由同一套认证与审计。
// 模块 Init 先于端点创建（bridge 与 bootstrap 都是），注册时机有保证
type RouteContributor interface {
	RegisterRoutes(ctx RouteContext)
}

// RouteContext 路由注册上下文。路由构造类型在 core 公共包（endpoint.NewRouter），
// 模块注册路由的写法与内置代码完全一致
type RouteContext interface {
	// Endpoint REST 端点，模块路由注册到这里
	Endpoint() endpoint.HttpEndpoint
	// ApiBasePath API 基础路径（含全局 BasePath 与 /api/v1 前缀）
	ApiBasePath() string
	// AuthWithPermission 认证+授权中间件，走内置的 Authenticator/Authorizer SPI；
	// resource/action 为空时仅认证。登录态写入消息 metadata 的 username 键
	AuthWithPermission(resource, action string) func(endpoint.Router, *endpoint.Exchange) bool
	// AuditRecord 记管理面操作审计（IP/UA 在此统一补全；未装 audit 模块时静默跳过）
	AuditRecord(exchange *endpoint.Exchange, event model.AuditEvent)
	// AuditDenied 记拒绝事件（同键限采样，防越权探测灌爆审计保留窗口）
	AuditDenied(exchange *endpoint.Exchange, event model.AuditEvent, sampleKey string)
}

// LegacyResourceRouteContext 是 RouteContext 的可选扩展：资源名迁移过的模块路由
// 需要旧资源回退时使用；实现方与内置服务器一致。
type LegacyResourceRouteContext interface {
	AuthWithPermissionCompat(resource, action, legacyResource, legacyAction string) func(endpoint.Router, *endpoint.Exchange) bool
}
