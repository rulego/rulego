# rulego-server 嵌入模式接入指南

rulego-server 可以作为库嵌入宿主应用（Gin/Echo/标准 net/http），与宿主共用一个 HTTP 端口，不监听任何独立端口。宿主通过官方选项注入存储、认证/授权和响应格式，无需在 Init 后偷改容器。

## 最小接入（Gin 宿主，约 10 行）

```go
package main

import (
	"github.com/gin-gonic/gin"
	"github.com/rulego/rulego/server/app"
	"github.com/rulego/rulego/server/bridge"
	"github.com/rulego/rulego/server/bootstrap"
	"github.com/rulego/rulego/server/config"
)

func main() {
	cfg := config.DefaultConfig()
	cfg.DataDir = "./data/rulego"
	cfg.BasePath = "/rulego" // 所有路由注册时带该前缀

	b, err := bridge.New(
		bridge.WithAppOptions(
			app.WithConfig(cfg),
			app.WithModules(bootstrap.DefaultModules()...),
		),
	)
	if err != nil {
		panic(err)
	}
	defer b.Stop()

	r := gin.Default()
	// 显式挂载：路由已含 BasePath 前缀，不要 StripPrefix
	r.Any("/rulego/*path", gin.WrapH(b.Handler()))
	r.Run(":8080")
}
```

嵌入模式三条原则：

1. **不监听端口**——`bridge.New` 只注册路由并提取 `http.Handler`，所有流量经宿主端口转发；
2. **认证可托管**——`app.WithAuthenticator/WithAuthorizer` 在模块 Init 前注入宿主身份体系；
3. **响应可包装**——`bridge.WithResponseWrapper` 把裸 JSON 重组为宿主信封，SSE/流式/二进制自动透传。

## 选项速查

### app 选项（构造 App）

| 选项 | 说明 |
|---|---|
| `app.WithConfig(cfg)` | 编程式配置（优先于 ConfigFile） |
| `app.WithConfigFile(path)` | 配置文件路径 |
| `app.WithModules(m...)` | 加载模块；`bootstrap.DefaultModules()` 为全量（含 `IoTPoint`），`bootstrap.CoreModules()` 不含该业务模块 |
| `app.WithStoreProvider(p)` | 自定义存储（如 gorm 数据库实现） |
| `app.WithAuthenticator(a)` | 宿主认证器：把宿主 JWT/会话翻译为 `*model.UserContext`。**UserContext.Username 是 store 层的数据分区键**（多租户场景映射为租户 ID），真实身份放 `Attrs` |
| `app.WithAuthorizer(a)` | 宿主授权器：把 `resource\|action` 映射为宿主权限点做 RBAC。资源名常量见 `services.Resource*`；资源名迁移过的端点可通过可选接口 `services.ResourceSupportAuthorizer` 声明支持，否则回退旧资源 |
| `app.WithTypesLogger(l)` | 注入宿主日志框架 |
| `app.WithoutAutoMkdir()` | 宿主自管目录时禁用自动建目录 |
| `app.WithoutAutoSecrets()` | 宿主自定义认证器时跳过 JWT secret/API Key 生成与 `secrets.json` 读写，并自动关闭本地登录/用户路由 |
| `app.WithChatLimiterKey(fn)` | 自定义聊天直通限流键（如用 `UserContext.Attrs` 的真实用户 ID）；不传按 `Username` 限流 |

认证器/授权器经选项注入后，`user` 模块检测到容器已有实现会跳过自己的默认值（`RegisterIfAbsent` 语义）——不需要 `WithModuleOverride` 替换整个模块。

`services.UserEngine`/`services.ConfigService` 保持 v1 冻结；实例能力与配置覆盖能力分别通过可选接口 `services.InstanceUserEngine`、`services.ConfigOverridesService` 提供，宿主自定义实现或 mock 不受新增方法影响。`IoTPoint` 路由由模块自身通过 `services.RouteContributor` 注册，未装配该模块时不存在点表模板路由。不含 IoT 组件的宿主可用 `bootstrap.CoreModules()` + 自选业务模块。

自定义 `RuleStore` 表示「链不存在」时返回 `os.ErrNotExist` 或 `store.ErrRuleChainNotFound`，统一用 `store.IsRuleChainNotFound` 判断。`/rules/:id/base` 的新建分支与 404 映射据此区分「不存在」和「读库失败」：其他错误按失败处理，不会落一条空链覆盖已有数据。

### bridge 选项（一站式构造）

| 选项 | 说明 |
|---|---|
| `bridge.WithApp(a)` | 使用已构造（未 Init）的 `*app.App` |
| `bridge.WithAppOptions(opts...)` | 未提供 App 时，内部按这些选项构造 |
| `bridge.WithoutLocalAuth()` | 关闭 rulego 自带 `/api/v1/login`、`/users*` 路由。认证完全由宿主 SPI 承担时使用，避免本地账号体系（含默认口令）暴露 |
| `bridge.WithResponseWrapper(w)` | 响应包装器 `func(status int, body []byte) ([]byte, int)`，见下文 |

## 响应包装（统一信封）

rulego-server 默认返回裸 JSON。宿主前端若有统一 `{code, message, data}` 信封约定，用 `WithResponseWrapper` 在服务端完成重组，前端无需适配层：

```go
func envelope(status int, body []byte) ([]byte, int) {
	var payload any
	if json.Unmarshal(bytes.TrimSpace(body), &payload) != nil {
		return body, status // 非 JSON（如 /health 的 "OK"）原样透传
	}
	if status >= 400 {
		var e struct{ Error string `json:"error"` }
		_ = json.Unmarshal(body, &e)
		out, _ := json.Marshal(map[string]any{"code": status, "message": e.Error})
		return out, status
	}
	out, _ := json.Marshal(map[string]any{"code": 200, "message": "success", "data": payload})
	return out, status
}
```

包装层对以下响应**自动跳过**（不缓冲、不改动）：

- SSE / 流式响应（`text/event-stream`，或上游调用 Flush）
- 非 JSON Content-Type（二进制下载等）
- 204/304 状态码、HEAD/OPTIONS 请求

## 多租户

store 层所有接口按第一参数 `username` 分区。嵌入模式的惯用法：

- `Authenticator` 把宿主 JWT 中的租户 ID 映射为 `UserContext.Username`（数据分区键），同租户用户共享链/日志/设置；
- 真实用户 ID 放 `UserContext.Attrs`，供 `Authorizer` 做按用户 的 RBAC；
- `username` 会被拼进文件存储路径，务必校验字符集（如 `^[a-zA-Z0-9_-]+$`）防路径穿越。

参考实现：gflow 的 `internal/bridge/auth.go`（GflowAuthenticator / GflowAuthorizer）。

## 多副本：调试数据与实时推送

调试数据（双击节点看的最近 N 条、`/logs/ws` 实时推送）默认在进程内存，副本间互不可见：轮询 LB 下页面每次查到的是不同副本的数据，WS 也只收得到所连副本执行的事件。多副本部署由宿主 StoreProvider 实现可选扩展 `store.DebugDataStoreProvider` 接管：

- `store.DebugDataStore`：桶式存储原语，只负责“每个 (username, chainId, nodeId) 保留最近 `MaxNodeLogSize` 条”，排序、分页、聚合由 server 做；
- `store.DebugDataBus`：同一个实现再带上 `Publish/Subscribe`，即可接管 WS 实时推送（如 Redis pub/sub 跨副本扇出）；不实现则实时推送仍只在进程内。

```go
type debugProvider struct {
	store.StoreProvider       // 原有 Provider
	debug store.DebugDataStore // 同时实现 store.DebugDataBus 的共享实现（如 Redis）
}

func (p *debugProvider) GetDebugDataStore() (store.DebugDataStore, error) {
	return p.debug, nil
}
```

`Subscribe` 返回的 `stop` 必须幂等，且返回后不再调用回调：server 在 `stop` 之后才关闭连接通道。回调在分发方 goroutine 内执行，不得阻塞，也不得调用 `stop`。

## 跨源策略

管理 API、MCP 与调试 WS 默认只放行同源（`Origin` host 与请求 `Host` 一致或 `Origin` 为空）。同源单端口部署无需配置；跨源前端或反代改写 `Host` 时需在配置中显式列出 `cors_origins`（`*` 为全放行逃生开关，不推荐）。本地 dev 代理（如 Vite `changeOrigin`）应改写请求 `Origin` 为代理目标或配置对应来源。

## 嵌入 vs 独立部署

| 维度 | 嵌入（bridge.New） | 独立（app.Run / cmd/server） |
|---|---|---|
| 端口 | 与宿主共用 | 独立监听 |
| 认证 | 宿主 SPI 注入 | 自管账号（config Users / UserStore）+ 自签 JWT |
| 存储 | 通常注入宿主数据库（WithStoreProvider） | 默认文件存储，可配数据库 |
| 进程内调用 | 宿主可直接从 App 容器取 `ChainExecutor` 等 | 需走 HTTP（`/rules/:id/execute`、`/notify`） |
| 适用 | 单二进制交付、深度集成 | 多宿主共享、独立扩缩容 |

独立部署时若前端仍想挂子路径，设 `BasePath` 后用任意反向代理（nginx `location /rulego/`）转发即可，路由前缀语义与嵌入模式一致。
