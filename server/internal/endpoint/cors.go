package endpoint

import (
	"net/http"
	"net/url"
	"strings"

	endpointApi "github.com/rulego/rulego/api/types/endpoint"
	"github.com/rulego/rulego/endpoint/rest"
)

// 管理面（/api/v1/*，含 MCP）跨源只放同源与 cors_origins 白名单，其余 403 并清除 CORS 头。
// 引擎默认对所有响应打 ACAO:*，而管理面凭证在 URL path，任意网页可跨源读取，故须收紧。
// 业务链路由不在管理面前缀内，维持引擎通配行为。
// 拦截器注册在引擎 corsInterceptor 之后（AddInterceptors 按序执行），才能覆盖其通配头。

// isManagementPath 判断请求路径是否属于管理面（管理 API + MCP）。
func isManagementPath(path, apiBase string) bool {
	return path == apiBase || strings.HasPrefix(path, apiBase+"/")
}

// originAllowed 同源（Origin host 与请求 Host 一致，大小写不敏感）恒放行；
// cors_origins 配 `*` 放行全部，否则精确匹配白名单；解析失败/Origin=null 拒绝。
// 局限：同源判定基于 Host 头，DNS rebinding 把域名指向本机且端口对齐时会被误判同源；
// 非默认端口（如 :9090）因端口不一致天然免疫，跑 :80/:443 建议配 cors_origins 收敛。
func (s *Server) originAllowed(origin, host string) bool {
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" || origin == "null" {
		return false
	}
	// 同源：浏览器对同源 POST 也带 Origin，host 一致即放行，内嵌 UI/editor 零影响
	// （大小写不敏感，对齐引擎 WS 的判定）
	if strings.EqualFold(u.Host, host) {
		return true
	}
	if s.config == nil {
		return false
	}
	for _, allowed := range s.config.CorsOriginList() {
		if allowed == "*" || allowed == origin {
			return true
		}
	}
	return false
}

// corsOriginInterceptor 管理面实际请求的跨源校验：放行用具体 Origin 覆盖引擎通配 ACAO，
// 拒绝则清除 CORS 头并 403，浏览器读不到响应。
func (s *Server) corsOriginInterceptor() func(endpointApi.Router, *endpointApi.Exchange) bool {
	return func(_ endpointApi.Router, exchange *endpointApi.Exchange) bool {
		req, ok := exchange.In.(*rest.RequestMessage)
		if !ok || req.Request() == nil {
			return true
		}
		r := req.Request()
		if !isManagementPath(r.URL.Path, s.apiBasePath()) {
			return true
		}
		origin := r.Header.Get("Origin")
		if origin == "" {
			return true
		}
		if !s.originAllowed(origin, r.Host) {
			if out, ok := exchange.Out.(endpointApi.HeaderModifier); ok {
				out.DelHeader("Access-Control-Allow-Origin")
				out.DelHeader("Access-Control-Allow-Headers")
				out.DelHeader("Access-Control-Allow-Methods")
			}
			exchange.Out.SetStatusCode(http.StatusForbidden)
			exchange.Out.SetBody([]byte(`{"error":"origin not allowed"}`))
			return false
		}
		if out, ok := exchange.Out.(endpointApi.HeaderModifier); ok {
			out.SetHeader("Access-Control-Allow-Origin", origin)
			out.AddHeader("Vary", "Origin")
		}
		return true
	}
}

// corsOptionsHandler 管理面预检响应，替换引擎全放行的 corsGlobalOptions：
// 白名单外 403 且不带 CORS 头（预检失败）；白名单内反射 Origin 与请求 method/headers。
// 非管理面路径保持引擎通配行为。
func (s *Server) corsOptionsHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Access-Control-Request-Method") == "" {
			// 非预检的裸 OPTIONS 探测，无 CORS 语义
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if !isManagementPath(r.URL.Path, s.apiBasePath()) {
			// 对齐引擎行为：allow_cors=false 时引擎不装通配预检，业务面不回任何 CORS 头
			if s.config == nil || !s.config.AllowCors {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			header := w.Header()
			header.Set("Access-Control-Allow-Methods", "*")
			header.Set("Access-Control-Allow-Headers", "*")
			header.Set("Access-Control-Allow-Origin", "*")
			w.WriteHeader(http.StatusNoContent)
			return
		}
		origin := r.Header.Get("Origin")
		if !s.originAllowed(origin, r.Host) {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		header := w.Header()
		header.Set("Access-Control-Allow-Origin", origin)
		header.Add("Vary", "Origin")
		header.Set("Access-Control-Allow-Methods", r.Header.Get("Access-Control-Request-Method"))
		if h := r.Header.Get("Access-Control-Request-Headers"); h != "" {
			header.Set("Access-Control-Allow-Headers", h)
		}
		w.WriteHeader(http.StatusNoContent)
	})
}
