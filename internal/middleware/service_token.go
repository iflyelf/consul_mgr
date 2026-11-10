package middleware

import (
	"context"
	"crypto/subtle"
	"errors"
	"net/http"
	"strings"

	"github.com/iflyelf/consul_mgr/internal/logic/apitoken"
	"github.com/iflyelf/consul_mgr/internal/pkg/response"
)

// ServiceTokenHeader 服务间调用的令牌请求头（与 FlyIAM 协议一致）。
const ServiceTokenHeader = "X-Service-Token"

// ServiceTokenValidator 校验「API 令牌」页面生成的令牌，成功返回归属用户名。
//
// 使用函数注入而不是直接依赖逻辑层，便于单测与后续替换存储实现。
type ServiceTokenValidator func(ctx context.Context, token string) (string, error)

// ServiceTokenMiddleware 校验服务间调用令牌。
//
// 用途：upgrade_mgr 等平台以「服务身份」只读拉取主机清单，没有浏览器会话，
// 无法走 Casdoor 认证。这里用独立的共享令牌，与用户会话完全隔离：
//   - 只保护显式挂载的只读路由，不影响任何用户态 API；
//   - 支持两种来源：页面「API 令牌」生成的令牌（数据库校验）与
//     配置文件/环境变量里的静态令牌（兼容旧部署）；
//   - 使用常量时间比较静态令牌，避免按字节比较带来的时序侧信道。
//
// tokenFn 每次请求求值，配置文件/设置改完即时生效；
// validate 为 nil 时退回只校验静态令牌。
type ServiceTokenMiddleware struct {
	tokenFn  func() string
	validate ServiceTokenValidator
}

// NewServiceTokenMiddleware 创建中间件。
//
// tokenFn 返回当前配置的静态令牌（可为空）；validate 校验页面生成的令牌（可为 nil）。
func NewServiceTokenMiddleware(tokenFn func() string, validate ServiceTokenValidator) *ServiceTokenMiddleware {
	return &ServiceTokenMiddleware{tokenFn: tokenFn, validate: validate}
}

// Handle 包装处理器，校验 X-Service-Token。
func (m *ServiceTokenMiddleware) Handle(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		got := strings.TrimSpace(r.Header.Get(ServiceTokenHeader))
		if got == "" {
			response.Unauthorized(w, "缺少 X-Service-Token 请求头")
			return
		}

		want := ""
		if m.tokenFn != nil {
			want = strings.TrimSpace(m.tokenFn())
		}
		// 1) 静态令牌优先（配置文件/环境变量部署，零数据库开销）。
		// 先比长度再比内容：ConstantTimeCompare 要求等长切片。
		if want != "" && len(got) == len(want) &&
			subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1 {
			next(w, r)
			return
		}

		// 2) 页面生成的令牌（数据库校验，命中时异步刷新 last_used_at）。
		if m.validate != nil {
			if _, err := m.validate(r.Context(), got); err == nil {
				next(w, r)
				return
			} else if errors.Is(err, apitoken.ErrNotConfigured) && want == "" {
				response.ErrorWithHttpStatus(w, http.StatusServiceUnavailable, 503,
					"没有可用的服务间令牌（未配置或已全部过期），请在「API 令牌」页面生成后重试")
				return
			}
		}

		// 3) 没有静态令牌且没有校验器：视为未开放服务间 API。
		if want == "" && m.validate == nil {
			response.ErrorWithHttpStatus(w, http.StatusServiceUnavailable, 503,
				"没有可用的服务间令牌（未配置或已全部过期），请在「API 令牌」页面生成后重试")
			return
		}
		response.Unauthorized(w, "服务令牌无效")
	}
}
