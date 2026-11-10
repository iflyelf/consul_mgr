// Package token 服务间 API 令牌的 HTTP 处理器。
//
// 与 FlyIAM 对齐：页面生成/吊销/批量删除，明文只在生成时返回一次。
// 页面入口为「API 令牌」，仅管理员可见（RequireAdmin）。
package token

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"

	"github.com/zeromicro/go-zero/rest/pathvar"

	"github.com/iflyelf/consul_mgr/internal/logic/apitoken"
	"github.com/iflyelf/consul_mgr/internal/middleware"
	"github.com/iflyelf/consul_mgr/internal/pkg/response"
	"github.com/iflyelf/consul_mgr/internal/svc"
)

func tokenID(r *http.Request) (int64, error) {
	return strconv.ParseInt(pathvar.Vars(r)["id"], 10, 64)
}

// ListTokensHandler 列出全部 API 令牌（含创建人）
func ListTokensHandler(ctx *svc.ServiceContext) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		list, err := apitoken.NewLogic(ctx.DB).List(r.Context())
		if err != nil {
			response.Error(w, 500, err.Error())
			return
		}
		response.Success(w, list)
	}
}

// CreateTokenHandler 生成 API 令牌（返回明文，仅此一次）
//
// 入参：{ name: string, expiresInDays: int }（expiresInDays=0 表示永久）
func CreateTokenHandler(ctx *svc.ServiceContext) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Name          string `json:"name"`
			ExpiresInDays int    `json:"expiresInDays"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			response.BadRequest(w, "参数解析失败: "+err.Error())
			return
		}
		req.Name = strings.TrimSpace(req.Name)
		if req.Name == "" {
			response.BadRequest(w, "请填写令牌名称，便于后续辨认使用方")
			return
		}
		if len(req.Name) > 128 {
			response.BadRequest(w, "令牌名称过长（最多 128 字符）")
			return
		}
		if req.ExpiresInDays < 0 {
			req.ExpiresInDays = 0
		}
		if req.ExpiresInDays > 3650 {
			response.BadRequest(w, "有效期过长（最多 3650 天）")
			return
		}

		username, _ := middleware.GetUsernameFromContext(r.Context())
		token, info, err := apitoken.NewLogic(ctx.DB).Create(r.Context(), username, req.Name, req.ExpiresInDays)
		if err != nil {
			response.Error(w, 500, err.Error())
			return
		}
		response.Success(w, map[string]interface{}{
			"token": token, // 仅返回一次
			"info":  info,
		})
	}
}

// RevokeTokenHandler 吊销 API 令牌
func RevokeTokenHandler(ctx *svc.ServiceContext) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, err := tokenID(r)
		if err != nil {
			response.BadRequest(w, "无效的令牌 ID")
			return
		}
		if err := apitoken.NewLogic(ctx.DB).Revoke(r.Context(), id); err != nil {
			response.Error(w, 500, err.Error())
			return
		}
		response.Success(w, nil)
	}
}

// BatchDeleteTokensHandler 批量删除 API 令牌
//
// 入参：{ ids: [1,2,3] }；返回 { deleted: N }。
func BatchDeleteTokensHandler(ctx *svc.ServiceContext) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			IDs []int64 `json:"ids"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			response.BadRequest(w, "参数解析失败: "+err.Error())
			return
		}
		deleted, err := apitoken.NewLogic(ctx.DB).BatchDelete(r.Context(), req.IDs)
		if err != nil {
			response.BadRequest(w, err.Error())
			return
		}
		response.Success(w, map[string]interface{}{"deleted": deleted})
	}
}
