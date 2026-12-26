// Package setting 应用设置的 HTTP 处理器（页面可配置，DB 优先 / env 兜底）
package setting

import (
	"encoding/json"
	"net/http"

	instanceLogic "github.com/iflyelf/consul_mgr/internal/logic/instance"
	"github.com/iflyelf/consul_mgr/internal/pkg/response"
	"github.com/iflyelf/consul_mgr/internal/setting"
	"github.com/iflyelf/consul_mgr/internal/svc"
)

// ListSettingsHandler 返回全部可配置项
func ListSettingsHandler(ctx *svc.ServiceContext) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		response.Success(w, ctx.Settings.View())
	}
}

// UpdateSettingsHandler 更新设置（写 DB 并即时生效）
func UpdateSettingsHandler(ctx *svc.ServiceContext) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Settings map[string]string `json:"settings"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			response.BadRequest(w, "参数解析失败: "+err.Error())
			return
		}
		if len(req.Settings) == 0 {
			response.BadRequest(w, "没有需要更新的配置")
			return
		}
		toApply := make(map[string]string, len(req.Settings))
		for k, v := range req.Settings {
			if setting.IsMasked(v) {
				continue
			}
			toApply[k] = v
		}
		applied, err := ctx.Settings.Apply(r.Context(), toApply)
		if err != nil {
			response.Error(w, 500, err.Error())
			return
		}

		// 若刚配置了 FlyIAM 对接且尚未有 Casdoor 应用凭据，尝试自动获取
		// （免去手工填写 ClientID/Secret）。
		if needsAutoCreds(applied) {
			ctx.EnsureCasdoorCredentials()
		}

		// 若修改了 Casdoor 连接配置，热重载客户端（免重启）
		if setting.NeedsCasdoorReload(applied) || needsAutoCreds(applied) {
			if err := ctx.ReloadCasdoor(r.Context()); err != nil {
				// 保存已成功，但重建失败：提示用户（旧客户端仍可用）
				response.Error(w, 502, "配置已保存，但 Casdoor 客户端重建失败: "+err.Error())
				return
			}
		}
		response.Success(w, nil)
	}
}

// needsAutoCreds 判断本次变更是否涉及 FlyIAM 对接（可能触发自动获取 Casdoor 凭据）
func needsAutoCreds(applied []string) bool {
	for _, k := range applied {
		if k == "flyiam.api_endpoint" || k == "flyiam.service_token" {
			return true
		}
	}
	return false
}

// RunDedupHandler 立即执行一次全集群自动去重（页面按钮触发）
func RunDedupHandler(ctx *svc.ServiceContext) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		summary, err := instanceLogic.RunClusterDedupNow(r.Context(), ctx)
		if err != nil {
			response.Error(w, 500, err.Error())
			return
		}
		response.Success(w, summary)
	}
}
