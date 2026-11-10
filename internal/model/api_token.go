package model

import "time"

// ApiToken 服务间 API 令牌（页面生成，供其它系统以 X-Service-Token 调用只读接口）。
//
// 安全设计：
//   - 仅存储令牌的 SHA256 哈希（明文只在创建时返回一次，不落库）；
//   - ExpiresAt 无效（Valid=false）表示永久有效；
//   - 可随时吊销，支持批量删除；
//   - 与「设置 → 服务间 API」的历史静态令牌并存，静态令牌仍可通过配置文件/环境变量提供。
type ApiToken struct {
	ID       int64  `db:"id" json:"id"`
	Username string `db:"username" json:"username"`
	Name     string `db:"name" json:"name"`
	// TokenHash 令牌哈希（不返回给前端）
	TokenHash string `db:"token_hash" json:"-"`
	// TokenPrefix 令牌前缀（便于辨认，非敏感）
	TokenPrefix string    `db:"token_prefix" json:"tokenPrefix"`
	ExpiresAt   NullTime  `db:"expires_at" json:"expiresAt"`
	Enabled     bool      `db:"enabled" json:"enabled"`
	LastUsedAt  NullTime  `db:"last_used_at" json:"lastUsedAt"`
	CreatedAt   time.Time `db:"created_at" json:"createdAt"`
}

// Expired 判断令牌是否已过期（永久有效返回 false）
func (t *ApiToken) Expired() bool {
	if !t.ExpiresAt.Valid {
		return false
	}
	return time.Now().After(t.ExpiresAt.Time)
}
