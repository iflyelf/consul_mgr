package middleware

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/iflyelf/consul_mgr/internal/logic/apitoken"
)

func TestServiceTokenMiddleware(t *testing.T) {
	next := func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}

	const staticToken = "static-token"
	validator := func(_ context.Context, token string) (string, error) {
		switch token {
		case "db-token":
			return "alice", nil
		case "db-expired":
			return "", errors.New("令牌已过期")
		default:
			return "", apitoken.ErrNotConfigured
		}
	}

	cases := []struct {
		name   string
		static string
		header string
		want   int
	}{
		{name: "缺少请求头", static: staticToken, header: "", want: http.StatusUnauthorized},
		{name: "静态令牌错误", static: staticToken, header: "wrong", want: http.StatusUnauthorized},
		{name: "静态令牌通过", static: staticToken, header: staticToken, want: http.StatusOK},
		{name: "页面令牌通过", static: staticToken, header: "db-token", want: http.StatusOK},
		{name: "页面令牌过期", static: staticToken, header: "db-expired", want: http.StatusUnauthorized},
		{name: "未配置任何令牌", static: "", header: "anything", want: http.StatusServiceUnavailable},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mw := NewServiceTokenMiddleware(func() string { return tc.static }, validator)
			req := httptest.NewRequest(http.MethodGet, "/api/service/hosts", nil)
			if tc.header != "" {
				req.Header.Set(ServiceTokenHeader, tc.header)
			}
			rec := httptest.NewRecorder()
			mw.Handle(next)(rec, req)
			if rec.Code != tc.want {
				t.Fatalf("HTTP 状态码 = %d，期望 %d（body=%s）", rec.Code, tc.want, rec.Body.String())
			}
		})
	}
}
