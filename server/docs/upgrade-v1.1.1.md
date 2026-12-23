# rulego/server v1.1.1 升级注意事项

## 兼容性修复

- `POST /rules/:id?versionMark=1`：版本服务未启用或宿主未提供版本存储时退回普通保存，不再返回 500；版本路由在无版本服务时返回 404。
- `POST /rules/:id/base`：新建链按 `disabled` 决定是否上线——缺省/false 保持旧“建即部署”，true 只落库。自动部署同时校验 `rule:operate` 权限，无权限时仅落库。`rulego-server-ui` 新建表单/AI 新建已显式传 `disabled=true`。
- 授权资源：`services.Resource*` 为公开契约；未实现 `services.ResourceSupportAuthorizer` 的旧授权器对 `iot` 与 `/builtins` 的资源回退旧 `config` 鉴权。
- 草稿链保存仅校验结构与节点类型；部署/重载前执行完整构建校验。
- 新建链 id 禁止 `@`（实例运行 id 保留分隔符）；历史含 `@` 的链 id 在运行记录与调试来源中按普通链处理；`additionalInfo.instances` 仅在形如实例数组时作为预留键。
- `services.UserEngine`/`services.ConfigService` 保持 v1 接口；实例能力与配置覆盖能力改用可选接口 `InstanceUserEngine`/`ConfigOverridesService`。

## 安全与行为变化

- 管理 API、MCP 与调试 WS 默认仅允许同源；跨源前端或反代改写 `Host` 时需配置 `cors_origins` 白名单（同源单端口部署无需配置）。
- 未显式配置 JWT secret/API Key 时首次启动生成随机值并持久化到 `DataDir/secrets.json`；旧公开默认值会轮换，旧 JWT 失效需重新登录，使用旧默认 API Key 的调用方需重新配置。多副本需共享 `secrets.json` 或配置相同 `jwt_secret_key`。
- 宿主使用自定义认证器时可传 `app.WithoutAutoSecrets()` 跳过密钥生成与写盘；生效时会同时关闭本地登录/用户路由。
- 聊天直通接口按用户限流（默认 60 次/60 秒），可用 `chat_max_requests`/`chat_window_seconds` 调整；嵌入宿主可用 `app.WithChatLimiterKey` 按真实用户限流。
- 全局技能写仅管理员；MCP 工具调用强制鉴权并按租户隔离。

## 模块与数据

- `IoTPoint` 路由改由模块通过 `RouteContributor` 自注册；`bootstrap.DefaultModules()` 保持包含，新增 `bootstrap.CoreModules()` 供不含 IoT 组件的宿主使用。
- 点表模板按用户名目录存储（`workflows/<username>/iot/point-templates`）；启动时旧全局目录 `data/iot/point-templates` 的自定义模板会复制到所有现有用户空间，内置模板改为代码只读叠加。
