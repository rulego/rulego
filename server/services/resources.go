package services

import "github.com/rulego/rulego/server/internal/constants"

// 授权资源名。端点通过 Authorizer SPI 传递这些字符串，修改或新增需考虑嵌入方兼容。
const (
	ResourceRule        = constants.ResourceRule
	ResourceLog         = constants.ResourceLog
	ResourceUser        = constants.ResourceUser
	ResourceAudit       = constants.ResourceAudit
	ResourceConfig      = constants.ResourceConfig
	ResourceComponent   = constants.ResourceComponent
	ResourceIot         = constants.ResourceIot
	ResourceSkill       = constants.ResourceSkill
	ResourceLocale      = constants.ResourceLocale
	ResourceMarketplace = constants.ResourceMarketplace
)

// ResourceSupportAuthorizer 是 Authorizer 的可选扩展：声明授权器认识的资源名。
// 未实现或返回 false 时，迁移过资源名的端点回退到旧资源鉴权，兼容存量嵌入方。
type ResourceSupportAuthorizer interface {
	SupportsResource(resource string) bool
}
