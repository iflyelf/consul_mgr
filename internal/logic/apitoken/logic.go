// Package apitoken 服务间 API 令牌业务逻辑。
//
// 设计对齐 FlyIAM：页面生成/吊销/批量删除，仅存储 SHA256 哈希，明文只在创建时
// 返回一次；令牌通过 X-Service-Token 请求头供其它系统（如 upgrade_mgr）调用
// 只读服务间接口。与「设置 → 服务间 API」的静态令牌并存，静态令牌用于兼容
// 配置文件/环境变量部署。
package apitoken

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/lib/pq"
	"github.com/zeromicro/go-zero/core/stores/sqlx"

	"github.com/iflyelf/consul_mgr/internal/model"
)

// TokenPrefix 令牌前缀（便于在日志/页面识别来源）
const TokenPrefix = "consul_mgr_"

// ErrNotConfigured 表示系统尚未配置任何可用令牌（静态令牌和页面令牌都为空）。
//
// 中间件据此把 401 升级为 503 并提示管理员先创建令牌，避免调用方误以为
// 自己拿到的令牌写错了。
var ErrNotConfigured = errors.New("未配置任何服务间令牌")

// Logic API 令牌业务逻辑
type Logic struct {
	db sqlx.SqlConn
}

// NewLogic 创建 API 令牌业务逻辑
func NewLogic(db sqlx.SqlConn) *Logic {
	return &Logic{db: db}
}

// hashToken 计算令牌哈希（仅存哈希，不存明文）
func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// genToken 生成随机令牌
func genToken() (string, error) {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return TokenPrefix + hex.EncodeToString(b), nil
}

// tokenPrefixOf 生成展示用前缀（截断，避免泄露完整令牌）
func tokenPrefixOf(token string) string {
	prefix := token
	if len(prefix) > len(TokenPrefix)+8 {
		prefix = prefix[:len(TokenPrefix)+8] + "..."
	}
	return prefix
}

const tokenColumns = `id, username, name, token_hash, token_prefix,
	expires_at, enabled, last_used_at, created_at`

// List 列出全部令牌（管理页可见创建人；不含哈希）
func (l *Logic) List(ctx context.Context) ([]*model.ApiToken, error) {
	var list []*model.ApiToken
	query := `SELECT ` + tokenColumns + ` FROM api_tokens ORDER BY id DESC`
	if err := l.db.QueryRowsCtx(ctx, &list, query); err != nil {
		return nil, fmt.Errorf("查询令牌失败: %w", err)
	}
	return list, nil
}

// Create 生成新令牌，返回明文（仅此一次）
func (l *Logic) Create(ctx context.Context, username, name string, expiresInDays int) (string, *model.ApiToken, error) {
	token, err := genToken()
	if err != nil {
		return "", nil, fmt.Errorf("生成令牌失败: %w", err)
	}
	if name == "" {
		name = "API 令牌"
	}

	expiresAt := model.NullTime{}
	if expiresInDays > 0 {
		expiresAt = model.NullTime{Time: time.Now().AddDate(0, 0, expiresInDays), Valid: true}
	}
	expiresVal, _ := expiresAt.Value()

	var id int64
	query := `INSERT INTO api_tokens (username, name, token_hash, token_prefix, expires_at, enabled, created_at)
		VALUES ($1,$2,$3,$4,$5,TRUE,NOW()) RETURNING id`
	if err := l.db.QueryRowCtx(ctx, &id, query,
		username, name, hashToken(token), tokenPrefixOf(token), expiresVal); err != nil {
		return "", nil, fmt.Errorf("保存令牌失败: %w", err)
	}

	return token, &model.ApiToken{
		ID: id, Username: username, Name: name, TokenPrefix: tokenPrefixOf(token),
		ExpiresAt: expiresAt, Enabled: true, CreatedAt: time.Now(),
	}, nil
}

// Revoke 吊销单个令牌
func (l *Logic) Revoke(ctx context.Context, id int64) error {
	if _, err := l.db.ExecCtx(ctx, `DELETE FROM api_tokens WHERE id = $1`, id); err != nil {
		return fmt.Errorf("吊销令牌失败: %w", err)
	}
	return nil
}

// BatchDelete 批量删除令牌，返回实际删除数量。
func (l *Logic) BatchDelete(ctx context.Context, ids []int64) (int64, error) {
	if len(ids) == 0 {
		return 0, fmt.Errorf("未选择要删除的令牌")
	}
	if len(ids) > 200 {
		return 0, fmt.Errorf("一次最多删除 200 个令牌")
	}
	res, err := l.db.ExecCtx(ctx, `DELETE FROM api_tokens WHERE id = ANY($1)`, pq.Array(ids))
	if err != nil {
		return 0, fmt.Errorf("批量删除令牌失败: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, nil
	}
	return n, nil
}

// ImportLegacyToken 把历史静态服务令牌写入 api_tokens（幂等），使其继续可用。
//
// 背景：令牌管理从「设置 → 服务间 API」迁移到独立页面。为了避免升级后
// 已有 upgrade_mgr 集成突然失效，启动时把旧设置里的令牌导入为一条页面令牌，
// 令牌明文不变，调用方无需修改。
func (l *Logic) ImportLegacyToken(ctx context.Context, token string) error {
	if token == "" {
		return nil
	}
	query := `INSERT INTO api_tokens (username, name, token_hash, token_prefix, expires_at, enabled, created_at)
		VALUES ($1,$2,$3,$4,NULL,TRUE,NOW())
		ON CONFLICT (token_hash) DO NOTHING`
	if _, err := l.db.ExecCtx(ctx, query,
		"system", "历史静态令牌（自动迁移）", hashToken(token), tokenPrefixOf(token)); err != nil {
		return fmt.Errorf("迁移历史服务令牌失败: %w", err)
	}
	return nil
}

// lastUsedSem 限制「异步更新最后使用时间」的并发 goroutine 数。
var lastUsedSem = make(chan struct{}, 64)

// touchLastUsed 异步更新令牌最后使用时间（有界并发，失败不影响校验）。
func (l *Logic) touchLastUsed(id int64) {
	select {
	case lastUsedSem <- struct{}{}:
		go func() {
			defer func() { <-lastUsedSem }()
			defer func() { _ = recover() }()
			_, _ = l.db.ExecCtx(context.Background(),
				`UPDATE api_tokens SET last_used_at = NOW() WHERE id = $1`, id)
		}()
	default:
		// 并发已满，跳过本次更新（非关键路径）
	}
}

// Validate 校验令牌，返回归属用户名（有效则同时更新最后使用时间）。
func (l *Logic) Validate(ctx context.Context, token string) (string, error) {
	if token == "" {
		return "", fmt.Errorf("令牌为空")
	}
	var t model.ApiToken
	query := `SELECT ` + tokenColumns + ` FROM api_tokens WHERE token_hash = $1 LIMIT 1`
	if err := l.db.QueryRowCtx(ctx, &t, query, hashToken(token)); err != nil {
		if errors.Is(err, sqlx.ErrNotFound) {
			// 区分「没有配置令牌」与「令牌不对」：前者返回 ErrNotConfigured，
			// 由中间件给出 503 + 配置指引。
			var exists bool
			if e := l.db.QueryRowCtx(ctx, &exists,
				`SELECT EXISTS(SELECT 1 FROM api_tokens WHERE enabled AND (expires_at IS NULL OR expires_at > NOW()))`); e == nil && !exists {
				return "", ErrNotConfigured
			}
			return "", fmt.Errorf("令牌无效")
		}
		return "", fmt.Errorf("校验令牌失败: %w", err)
	}
	if !t.Enabled {
		return "", fmt.Errorf("令牌已禁用")
	}
	if t.Expired() {
		return "", fmt.Errorf("令牌已过期")
	}
	l.touchLastUsed(t.ID)
	return t.Username, nil
}
