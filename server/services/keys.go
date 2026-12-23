// Package services 定义服务接口与容器键名常量。
package services

// 容器中的服务键名常量，用于 DI 查找。
const (
	KeyRuleCatalog         = "module.rule.catalog"
	KeyRuleExecutor        = "module.rule.executor"
	KeyRuleManager         = "module.rule.manager"
	KeyRuleVersionService  = "module.rule.versions"
	KeyRuleInstanceService = "module.rule.instances"
	KeyEngineManager       = "module.rule.engine_manager"
	KeyNodeService         = "module.node.service"
	KeyRunLogService       = "module.runlog.service"
	KeyAuditService        = "module.audit.service"
	KeyLocaleService       = "module.locale.service"
	KeyMarketplaceService  = "module.marketplace.service"
	KeyMcpService          = "module.mcp.service"
	KeyConfigService       = "module.system.settings"
	KeyAuthService         = "module.user.auth"
	KeyUserProfile         = "module.user.profile"
	KeyUserAdmin           = "module.user.admin"
	KeyAuthenticator       = "module.user.authenticator"
	KeyAuthorizer          = "module.user.authorizer"
	KeySkillService        = "module.skill.service"
	KeyIoTPointService     = "module.iotpoint.service"
	KeyChatLimiterKey      = "core.chat_limiter_key"
)
