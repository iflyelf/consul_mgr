package svc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync/atomic"
	"time"

	_ "github.com/lib/pq"
	"github.com/zeromicro/go-zero/core/stores/sqlx"

	"github.com/iflyelf/consul_mgr/internal/config"
	"github.com/iflyelf/consul_mgr/internal/logic/apitoken"
	"github.com/iflyelf/consul_mgr/internal/logic/userfield"
	"github.com/iflyelf/consul_mgr/internal/pkg/cache"
	"github.com/iflyelf/consul_mgr/internal/pkg/casdoor"
	"github.com/iflyelf/consul_mgr/internal/pkg/consul"
	"github.com/iflyelf/consul_mgr/internal/pkg/flyiam"
	"github.com/iflyelf/consul_mgr/internal/pkg/perm"
	"github.com/iflyelf/consul_mgr/internal/setting"
)

// ServiceContext 服务上下文
type ServiceContext struct {
	// cfgStore 原子配置快照：页面修改设置后写时复制并整体替换，
	// 读者经 Config() 获取不可变快照，避免共享 *Config 的读写数据竞争。
	cfgStore      *config.Store
	Settings      *setting.Service
	DB            sqlx.SqlConn
	RawDB         *sql.DB // 原生连接：PostgreSQL 数组(TEXT[])需 pq.Array 扫描
	ConsulManager *consul.Manager
	// casdoorRef 原子指针：页面修改 Casdoor 连接配置后可热重载（免重启）
	casdoorRef atomic.Pointer[casdoor.Client]
	// casdoorBuild 重建 Casdoor 客户端；默认 initCasdoorClient，测试可注入替身。
	casdoorBuild func(config.Config) (*casdoor.Client, error)
	Cache        *cache.Cache
	Perm         *perm.Checker
}

// Config 返回当前配置快照（只读，调用方不得修改）。
func (s *ServiceContext) Config() *config.Config {
	return s.cfgStore.Get()
}

// Casdoor 返回当前 Casdoor 客户端（可能已被热重载替换）。
func (s *ServiceContext) Casdoor() *casdoor.Client {
	return s.casdoorRef.Load()
}

// ReloadCasdoor 按当前配置重建 Casdoor 客户端并原子替换（免重启）。
//
// 触发时机：页面修改 casdoor.* 设置后。重建失败时保留旧客户端，
// 返回错误供调用方提示用户。
func (s *ServiceContext) ReloadCasdoor(ctx context.Context) error {
	build := s.casdoorBuild
	if build == nil {
		build = initCasdoorClient
	}
	client, err := build(*s.Config())
	if err != nil {
		return err
	}
	s.casdoorRef.Store(client)
	log.Printf("🔄 Casdoor 客户端已热重载（endpoint=%s，organization=%s）",
		s.Config().Casdoor.Endpoint, s.Config().Casdoor.OrganizationName)
	return nil
}

// CacheKeyInstances 实例列表缓存键
//
// 说明：service/status 作为维度区分不同查询条件
func (s *ServiceContext) CacheKeyInstances(groupID int64, serviceName, status string) string {
	return fmt.Sprintf("consul_mgr:instances:%d:%s:%s", groupID, serviceName, status)
}

// CacheKeyInstancesByService 单个服务的实例缓存键
//
// 说明：按服务维度缓存原始实例（不含状态过滤），
// 全量列表由各服务缓存合并而来，避免切换筛选条件时全量重拉 Consul。
func (s *ServiceContext) CacheKeyInstancesByService(groupID int64, serviceName string) string {
	return fmt.Sprintf("consul_mgr:instances:%d:svc:%s", groupID, serviceName)
}

// ConsulConcurrency 返回 Consul 批量操作并发度
func (s *ServiceContext) ConsulConcurrency() int {
	if mc := s.Config().Consul.MaxConcurrency; mc > 0 {
		return mc
	}
	return 16
}

// CacheKeyServices 服务列表缓存键
func (s *ServiceContext) CacheKeyServices(groupID int64) string {
	return fmt.Sprintf("consul_mgr:services:%d", groupID)
}

// CacheKeyServiceDetail 服务详情缓存键
func (s *ServiceContext) CacheKeyServiceDetail(groupID int64, serviceName string) string {
	return fmt.Sprintf("consul_mgr:service_detail:%d:%s", groupID, serviceName)
}

// InvalidateInstances 失效指定服务组的实例缓存
func (s *ServiceContext) InvalidateInstances(ctx context.Context, groupID int64) {
	s.Cache.DelPrefix(ctx, fmt.Sprintf("consul_mgr:instances:%d:", groupID))
}

// InvalidateServices 失效指定服务组的服务列表缓存
func (s *ServiceContext) InvalidateServices(ctx context.Context, groupID int64) {
	s.Cache.DelPrefix(ctx, fmt.Sprintf("consul_mgr:services:%d", groupID))
}

// InvalidateServiceDetails 失效指定服务组的服务详情缓存
func (s *ServiceContext) InvalidateServiceDetails(ctx context.Context, groupID int64) {
	s.Cache.DelPrefix(ctx, fmt.Sprintf("consul_mgr:service_detail:%d:", groupID))
}

// InvalidateGroupCaches 失效指定服务组的全部缓存
func (s *ServiceContext) InvalidateGroupCaches(ctx context.Context, groupID int64) {
	s.InvalidateInstances(ctx, groupID)
	s.InvalidateServices(ctx, groupID)
	s.InvalidateServiceDetails(ctx, groupID)
}

// GetConsulClient 获取指定服务组的 Consul 客户端
//
// 功能:
//  1. 从数据库读取服务组配置
//  2. 自动检测数据中心，若与配置不符则自动更新数据库并重建客户端
//
// 参数:
//
//	ctx     - 上下文
//	groupID - 服务组 ID
//
// 返回:
//
//	*consul.Client - Consul 客户端
//	error - 错误信息
func (s *ServiceContext) GetConsulClient(ctx context.Context, groupID int64) (*consul.Client, error) {
	query := `SELECT consul_address, consul_token, consul_datacenter FROM service_groups WHERE id = $1`

	var group struct {
		ConsulAddress    string `db:"consul_address"`
		ConsulToken      string `db:"consul_token"`
		ConsulDatacenter string `db:"consul_datacenter"`
	}

	if err := s.DB.QueryRowCtx(ctx, &group, query, groupID); err != nil {
		return nil, fmt.Errorf("查询服务组失败: %w", err)
	}

	cfg := &consul.Config{
		Address:    group.ConsulAddress,
		Token:      group.ConsulToken,
		Datacenter: group.ConsulDatacenter,
	}

	// 直接使用数据库中已保存的数据中心。
	//
	// 说明:
	//   数据中心在「创建/更新服务组」时由 GroupLogic.DetectDatacenter 探测并落库，
	//   也可通过 POST /api/groups/detect-datacenter 手动触发。
	//   此处绝不能再探测：Agent().Self() 属于 Agent API，在只读网关/负载均衡后
	//   可能不可达并卡满超时，且每次列表请求都多一次 Consul 往返，
	//   会导致查询极慢（实测单请求被拖到 10s）。
	client, err := s.ConsulManager.GetClient(groupID, cfg)
	if err != nil {
		return nil, fmt.Errorf("创建 Consul 客户端失败: %w", err)
	}

	return client, nil
}

// NewServiceContext 创建服务上下文
func NewServiceContext(c *config.Config) *ServiceContext {
	// 初始化数据库连接
	db := initDB(*c)

	// 初始化数据库表（不创建用户表，认证由 Casdoor 负责）
	if err := initSchema(db, *c); err != nil {
		log.Fatalf("初始化数据库失败: %v", err)
	}
	// 令牌管理迁移：旧版「设置 → 服务间 API」的静态令牌转为「API 令牌」页面令牌，
	// 保证升级后已接入的 upgrade_mgr 等调用方无需改动。
	migrateLegacyServiceToken(db)

	// 加载页面设置（DB 优先 / env 兜底），在初始化 Casdoor 客户端前应用
	cfgStore := config.NewStore(c)
	settings := setting.NewService(sqlx.NewSqlConnFromDB(db), cfgStore)
	if err := settings.Load(context.Background()); err != nil {
		log.Printf("⚠️ 加载应用设置失败（将使用环境变量默认值）: %v", err)
	}
	// 若未手工配置 Casdoor 应用凭据，尝试通过 FlyIAM 服务间接口自动获取。
	// 本系统与 FlyIAM 复用同一 Casdoor，配置了 FlyIAM 地址 + 服务令牌即可
	// 免去手工填写 ClientID/Secret。
	ensureCasdoorCredentials(cfgStore, settings)

	svcCfg := cfgStore.Get()

	// Casdoor 连接配置校验须在 settings.Load 之后：
	// 这些字段可由「系统设置」页面（数据库）提供，此时已合并 DB 值。
	if err := svcCfg.ValidateCasdoor(); err != nil {
		log.Fatalf("❌ Casdoor 配置校验失败: %v", err)
	}

	// 初始化 Consul 管理器
	consulManager := consul.NewManager()

	// 初始化 Casdoor 客户端
	casdoorClient, err := initCasdoorClient(*svcCfg)
	if err != nil {
		log.Fatalf("初始化 Casdoor 客户端失败: %v", err)
	}

	// 初始化 Redis 缓存（连接失败自动降级，不影响启动）
	cacheClient := cache.New(cache.Config{
		Enabled:  svcCfg.Redis.Enabled,
		Host:     svcCfg.Redis.Host,
		Port:     svcCfg.Redis.Port,
		Password: svcCfg.Redis.Password,
		DB:       svcCfg.Redis.DB,
		TTL:      svcCfg.Redis.TTL,
	})

	svcCtx := &ServiceContext{
		cfgStore:      cfgStore,
		Settings:      settings,
		DB:            sqlx.NewSqlConnFromDB(db),
		RawDB:         db,
		ConsulManager: consulManager,
		casdoorBuild:  initCasdoorClient,
		Cache:         cacheClient,
		Perm:          perm.New(db),
	}
	svcCtx.casdoorRef.Store(casdoorClient)
	return svcCtx
}

// ensureCasdoorCredentials 在未配置 Casdoor 应用凭据时，尝试从 FlyIAM 自动获取。
//
// 触发条件：Casdoor ClientId/Secret 任一为空，且已配置 FlyIAM 地址与服务令牌。
// 获取成功后写回配置（页面持久化，DB 优先）并即时应用到内存快照；失败仅告警，
// 交由后续 ValidateCasdoor 给出明确提示。
func ensureCasdoorCredentials(store *config.Store, settings *setting.Service) {
	cur := store.Get()
	if cur.Casdoor.ClientId != "" && cur.Casdoor.ClientSecret != "" {
		return
	}
	if cur.FlyIAM.Endpoint == "" || cur.FlyIAM.ServiceToken == "" {
		// 未配置 FlyIAM 对接：保持原状，由页面或环境变量提供凭据
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	creds, err := flyiam.FetchAppCredentials(ctx, cur.FlyIAM.Endpoint, cur.FlyIAM.ServiceToken)
	if err != nil {
		log.Printf("⚠️ 从 FlyIAM 自动获取 Casdoor 凭据失败（可稍后在「系统设置」页面配置）: %v", err)
		return
	}

	// 只自动补全「凭据」：endpoint 由本系统自行配置（FlyIAM 的 endpoint 可能是
	// 其命名空间内的短名，跨命名空间不可达，不能直接沿用）。
	kv := map[string]string{
		"casdoor.client_id":     creds.ClientId,
		"casdoor.client_secret": creds.ClientSecret,
	}
	if cur.Casdoor.OrganizationName == "" && creds.Organization != "" {
		kv["casdoor.organization"] = creds.Organization
	}
	if cur.Casdoor.ApplicationName == "" && creds.Application != "" {
		kv["casdoor.application"] = creds.Application
	}
	if _, err := settings.Apply(ctx, kv); err != nil {
		log.Printf("⚠️ 自动获取的 Casdoor 凭据保存失败: %v", err)
		return
	}
	log.Printf("✅ 已从 FlyIAM 自动获取 Casdoor 应用凭据（application=%s，clientId=%s）",
		creds.Application, creds.ClientId)
}

// EnsureCasdoorCredentials 供运行期（页面保存设置后）尝试自动获取 Casdoor 凭据。
//
// 典型场景：管理员先在「系统设置」填入 FlyIAM 地址与令牌，随后自动补全
// Casdoor ClientID/Secret，无需手工填写。
func (s *ServiceContext) EnsureCasdoorCredentials() {
	if s == nil || s.cfgStore == nil || s.Settings == nil {
		return
	}
	ensureCasdoorCredentials(s.cfgStore, s.Settings)
}

// initDB 初始化数据库连接
// ensureDatabase 确保目标数据库存在（首次部署时自动创建）。//
// 先尝试连接目标库；若因「库不存在」失败，则连接 postgres 维护库执行
// CREATE DATABASE。权限不足或其它错误仅告警，交由后续连接给出明确报错。
func ensureDatabase(c config.Config) {
	probe, err := sql.Open("postgres", c.DSN())
	if err == nil {
		pingErr := probe.Ping()
		probe.Close()
		if pingErr == nil {
			return
		}
		if !strings.Contains(strings.ToLower(pingErr.Error()), "does not exist") {
			return
		}
	}

	admin, err := sql.Open("postgres", c.MaintenanceDSN())
	if err != nil {
		log.Printf("⚠️ 自动建库：无法连接维护库，请确认数据库 %q 已创建: %v", c.Database.DBName, err)
		return
	}
	defer admin.Close()
	if err := admin.Ping(); err != nil {
		log.Printf("⚠️ 自动建库：维护库不可达，请确认数据库 %q 已创建: %v", c.Database.DBName, err)
		return
	}
	stmt := fmt.Sprintf("CREATE DATABASE %s", quoteIdent(c.Database.DBName))
	if _, err := admin.Exec(stmt); err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "already exists") {
			return
		}
		log.Printf("⚠️ 自动建库失败（可能权限不足），请确认数据库 %q 已创建: %v", c.Database.DBName, err)
		return
	}
	log.Printf("✅ 已自动创建数据库: %s", c.Database.DBName)
}

// quoteIdent 为标识符加双引号（防注入）
func quoteIdent(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

func initDB(c config.Config) *sql.DB {
	ensureDatabase(c)

	db, err := sql.Open("postgres", c.DSN())
	if err != nil {
		log.Fatalf("连接数据库失败: %v", err)
	}

	db.SetMaxOpenConns(c.Database.MaxOpenConns)
	db.SetMaxIdleConns(c.Database.MaxIdleConns)
	db.SetConnMaxLifetime(time.Duration(c.Database.ConnMaxLifetime) * time.Second)

	if err := db.Ping(); err != nil {
		log.Fatalf("数据库连接测试失败: %v", err)
	}

	log.Println("数据库连接成功")
	return db
}

// initSchema 初始化数据库表结构
//
// 说明:
//   - 使用 CREATE TABLE IF NOT EXISTS，可重复执行且幂等
//   - 每次启动都执行，确保新增的表/索引能自动创建
func initSchema(db *sql.DB, c config.Config) error {
	log.Println("初始化数据库表结构...")

	// 多副本并发 DDL 会触发 PostgreSQL 建表/建索引竞态，用 advisory lock 串行化
	if lockConn, err := acquireSchemaLock(db); err != nil {
		log.Printf("⚠️ 获取建表锁失败（继续执行，多副本下可能偶发竞态）: %v", err)
	} else {
		defer releaseSchemaLock(lockConn)
	}

	if err := createServiceGroupTables(db); err != nil {
		return err
	}
	// 用户字段定义表（与 FlyIAM 对齐）并写入内置字段（幂等）
	if err := createUserFieldDefsTable(db); err != nil {
		return err
	}
	// 应用设置表（页面可配置，DB 优先 / env 兜底）
	if err := createAppSettingsTable(db); err != nil {
		return err
	}
	if err := createUserFieldSyncTables(db); err != nil {
		return err
	}
	if err := createApiTokenTable(db); err != nil {
		return err
	}
	if err := userfield.NewLogic(sqlx.NewSqlConnFromDB(db)).SeedBuiltin(context.Background()); err != nil {
		log.Printf("⚠️ 初始化内置用户字段失败: %v", err)
	}
	// 自动清理废弃的表与列（白名单，幂等），升级无需人工干预
	cleanupDeprecatedSchema(db)
	// 旧库结构迁移（历史版本表结构变更，幂等）
	if err := migrateLegacySchema(db); err != nil {
		return err
	}
	log.Println("数据库初始化完成")
	return nil
}

// createAppSettingsTable 创建应用设置表（页面可配置，DB 优先 / env 兜底）
func createAppSettingsTable(db *sql.DB) error {
	schema := `
	CREATE TABLE IF NOT EXISTS app_settings (
		key VARCHAR(128) PRIMARY KEY,
		value TEXT NOT NULL DEFAULT '',
		updated_at TIMESTAMPTZ DEFAULT NOW()
	);
	`
	_, err := db.Exec(schema)
	return err
}

// createApiTokenTable 创建服务间 API 令牌表（页面生成，仅存哈希）
func createApiTokenTable(db *sql.DB) error {
	schema := `
	CREATE TABLE IF NOT EXISTS api_tokens (
		id BIGSERIAL PRIMARY KEY,
		username VARCHAR(128) NOT NULL DEFAULT '',
		name VARCHAR(128) NOT NULL DEFAULT '',
		token_hash VARCHAR(64) NOT NULL UNIQUE,
		token_prefix VARCHAR(64) NOT NULL DEFAULT '',
		expires_at TIMESTAMPTZ,
		enabled BOOLEAN NOT NULL DEFAULT TRUE,
		last_used_at TIMESTAMPTZ,
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	);
	CREATE INDEX IF NOT EXISTS idx_api_tokens_created ON api_tokens(created_at DESC);
	`
	_, err := db.Exec(schema)
	return err
}

// migrateLegacyServiceToken 把「设置 → 服务间 API」的旧静态令牌迁移到 api_tokens。
//
// 令牌管理已迁移到独立页面，旧设置项不再出现在设置页。为了不让已接入的
// upgrade_mgr 等调用方失效，启动时把旧令牌（明文不变）导入为一条页面令牌，
// 然后删除旧设置行，避免下次再迁移。
func migrateLegacyServiceToken(db *sql.DB) {
	var value string
	err := db.QueryRow(`SELECT value FROM app_settings WHERE key='service_api.token'`).Scan(&value)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			log.Printf("⚠️ 读取历史服务令牌失败（跳过迁移）: %v", err)
		}
		return
	}
	value = strings.TrimSpace(value)
	if value == "" {
		// 旧设置存在但为空：直接清掉，避免长期留一条无意义记录。
		_, _ = db.Exec(`DELETE FROM app_settings WHERE key='service_api.token'`)
		return
	}
	if err := apitoken.NewLogic(sqlx.NewSqlConnFromDB(db)).
		ImportLegacyToken(context.Background(), value); err != nil {
		log.Printf("⚠️ 迁移历史服务令牌失败（旧令牌仍可通过配置文件/环境变量使用）: %v", err)
		return
	}
	if _, err := db.Exec(`DELETE FROM app_settings WHERE key='service_api.token'`); err != nil {
		log.Printf("⚠️ 清理旧服务令牌设置失败: %v", err)
		return
	}
	log.Println("ℹ️ 已将「设置 → 服务间 API」的令牌迁移到「API 令牌」页面（名称：历史静态令牌（自动迁移））")
}

// createUserFieldDefsTable 创建用户字段定义表（与 FlyIAM 结构对齐）
func createUserFieldDefsTable(db *sql.DB) error {
	schema := `
	CREATE TABLE IF NOT EXISTS user_field_defs (
		id BIGSERIAL PRIMARY KEY,
		field_key VARCHAR(64) NOT NULL UNIQUE,
		label VARCHAR(128) NOT NULL,
		field_type VARCHAR(32) NOT NULL DEFAULT 'text',
		options TEXT DEFAULT '',
		show_in_list BOOLEAN NOT NULL DEFAULT TRUE,
		show_in_form BOOLEAN NOT NULL DEFAULT TRUE,
		editable BOOLEAN NOT NULL DEFAULT TRUE,
		builtin BOOLEAN NOT NULL DEFAULT FALSE,
		sort_order INT NOT NULL DEFAULT 0,
		created_at TIMESTAMPTZ DEFAULT NOW(),
		updated_at TIMESTAMPTZ DEFAULT NOW()
	);
	`
	_, err := db.Exec(schema)
	return err
}

// createUserFieldSyncTables 创建用户字段自动同步的配置表与日志表
func createUserFieldSyncTables(db *sql.DB) error {
	schema := `
	-- 自动同步配置（单例，页面可配置）
	CREATE TABLE IF NOT EXISTS userfield_sync_config (
		id SMALLINT PRIMARY KEY,
		enabled BOOLEAN NOT NULL DEFAULT FALSE,
		interval VARCHAR(20) NOT NULL DEFAULT '6h',
		sync_on_startup BOOLEAN NOT NULL DEFAULT FALSE,
		last_run_at TIMESTAMPTZ,
		last_status VARCHAR(20) DEFAULT '',
		last_message TEXT DEFAULT '',
		updated_at TIMESTAMPTZ DEFAULT NOW()
	);
	-- 同步日志（历史查询）
	CREATE TABLE IF NOT EXISTS userfield_sync_logs (
		id BIGSERIAL PRIMARY KEY,
		status VARCHAR(20) NOT NULL DEFAULT 'running',
		trigger_type VARCHAR(20) NOT NULL DEFAULT 'manual',
		total INT NOT NULL DEFAULT 0,
		added INT NOT NULL DEFAULT 0,
		updated INT NOT NULL DEFAULT 0,
		message TEXT DEFAULT '',
		started_at TIMESTAMPTZ DEFAULT NOW(),
		completed_at TIMESTAMPTZ
	);
	CREATE INDEX IF NOT EXISTS idx_userfield_sync_logs_started
		ON userfield_sync_logs(started_at DESC);
	`
	_, err := db.Exec(schema)
	return err
}

// deprecatedTables 明确废弃的表（程序不再读写，启动时自动清理）。
//
// 白名单机制：只清理确知无用的历史遗留表，绝不动态推断，避免误删第三方表。
var deprecatedTables = []string{
	"users",                  // 旧版本本地用户表（现用户唯一存储于 Casdoor）
	"user_roles",             // 旧版本用户-角色关联表
	"permissions",            // 旧版本权限表
	"role_permissions",       // 旧版本角色-权限关联表
	"role_group_permissions", // 旧版本角色-服务组授权表
}

// deprecatedColumns 明确废弃的列（{表, 列}），启动时自动清理。
var deprecatedColumns = []struct{ table, column string }{
	// 预留：后续如有列废弃在此登记
}

// cleanupDeprecatedSchema 自动清理废弃的表与列（幂等，多副本安全）
func cleanupDeprecatedSchema(db *sql.DB) {
	for _, t := range deprecatedTables {
		var exists bool
		if err := db.QueryRow(`SELECT EXISTS (SELECT 1 FROM information_schema.tables
			WHERE table_schema='public' AND table_name=$1)`, t).Scan(&exists); err != nil || !exists {
			continue
		}
		if _, err := db.Exec("DROP TABLE IF EXISTS " + quoteIdent(t) + " CASCADE"); err != nil {
			log.Printf("⚠️ 清理废弃表 %s 失败: %v", t, err)
			continue
		}
		log.Printf("🧹 已自动清理废弃表: %s", t)
	}

	for _, c := range deprecatedColumns {
		var exists bool
		if err := db.QueryRow(`SELECT EXISTS (SELECT 1 FROM information_schema.columns
			WHERE table_schema='public' AND table_name=$1 AND column_name=$2)`,
			c.table, c.column).Scan(&exists); err != nil || !exists {
			continue
		}
		stmt := fmt.Sprintf("ALTER TABLE %s DROP COLUMN IF EXISTS %s",
			quoteIdent(c.table), quoteIdent(c.column))
		if _, err := db.Exec(stmt); err != nil {
			log.Printf("⚠️ 清理废弃列 %s.%s 失败: %v", c.table, c.column, err)
			continue
		}
		log.Printf("🧹 已自动清理废弃列: %s.%s", c.table, c.column)
	}
}

// schemaLockKey consul_mgr 建表 advisory lock 键
const schemaLockKey int64 = 0x636F6E73756C01 // "consul\x01"

func acquireSchemaLock(db *sql.DB) (*sql.Conn, error) {
	conn, err := db.Conn(context.Background())
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := conn.ExecContext(ctx, "SELECT pg_advisory_lock($1)", schemaLockKey); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}

func releaseSchemaLock(conn *sql.Conn) {
	if conn == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _ = conn.ExecContext(ctx, "SELECT pg_advisory_unlock($1)", schemaLockKey)
	_ = conn.Close()
}

// migrateLegacySchema 向前兼容旧库结构（幂等）。
//
// 背景：历史版本 roles 表无 permissions 列、audit_logs.user_id 与
// service_groups.created_by 曾为 INT。CREATE TABLE IF NOT EXISTS 对已存在的表
// 不会补列/改类型，若不迁移，旧库升级后会运行期报错。
func migrateLegacySchema(db *sql.DB) error {
	stmts := []string{
		// roles：补齐 permissions 列（旧版权限走关联表）
		`ALTER TABLE roles ADD COLUMN IF NOT EXISTS permissions TEXT[] DEFAULT '{}'`,
		`ALTER TABLE roles ADD COLUMN IF NOT EXISTS description TEXT`,
		`ALTER TABLE roles ADD COLUMN IF NOT EXISTS code VARCHAR(100) NOT NULL DEFAULT ''`,
		`ALTER TABLE roles ADD COLUMN IF NOT EXISTS updated_at TIMESTAMP DEFAULT NOW()`,
		// audit_logs：user_id / group_id 由 INT 改为字符串/整型（旧库为 INT）
		`ALTER TABLE audit_logs ALTER COLUMN user_id TYPE VARCHAR(100) USING user_id::text`,
		// service_groups.created_by：旧库为 INT，改为字符串
		`ALTER TABLE service_groups ALTER COLUMN created_by TYPE VARCHAR(100) USING created_by::text`,
		// 团队成员/授权相关列补齐
		`ALTER TABLE team_members ADD COLUMN IF NOT EXISTS username VARCHAR(100)`,
		`ALTER TABLE team_members ADD COLUMN IF NOT EXISTS display_name VARCHAR(200)`,
		`ALTER TABLE teams ADD COLUMN IF NOT EXISTS created_by VARCHAR(100)`,
		`ALTER TABLE teams ADD COLUMN IF NOT EXISTS status SMALLINT DEFAULT 1`,
		`ALTER TABLE team_group_permissions ADD COLUMN IF NOT EXISTS services TEXT[] DEFAULT '{}'`,
		`ALTER TABLE service_group_users ADD COLUMN IF NOT EXISTS username VARCHAR(100) NOT NULL DEFAULT ''`,
		`ALTER TABLE service_group_users ADD COLUMN IF NOT EXISTS created_by VARCHAR(100)`,
	}
	for _, q := range stmts {
		if _, err := db.Exec(q); err != nil {
			// 表不存在（全新库尚未建）等情况忽略，CREATE 会处理
			log.Printf("ℹ️ 旧库迁移跳过（%s）: %v", firstLine(q), err)
		}
	}
	return nil
}

// firstLine 取 SQL 首行用于日志
func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i > 0 {
		return strings.TrimSpace(s[:i])
	}
	return strings.TrimSpace(s)
}

// initCasdoorClient 初始化 Casdoor 客户端
func initCasdoorClient(c config.Config) (*casdoor.Client, error) {
	// 构造 Casdoor 配置
	casdoorConfig := &casdoor.Config{
		Endpoint:         c.Casdoor.Endpoint,
		PublicEndpoint:   c.Casdoor.PublicEndpoint,
		ClientId:         c.Casdoor.ClientId,
		ClientSecret:     c.Casdoor.ClientSecret,
		Certificate:      c.Casdoor.Certificate,
		OrganizationName: c.Casdoor.OrganizationName,
		ApplicationName:  c.Casdoor.ApplicationName,
	}

	// 端点自检：确认 Endpoint 指向的是 Casdoor API 而非前端页面/其他服务，
	// 否则后续调用会以 "invalid character '<' looking for beginning of value" 失败，难以定位。
	if err := casdoor.ProbeAPI(casdoorConfig.Endpoint); err != nil {
		return nil, fmt.Errorf("Casdoor 端点自检失败: %w", err)
	}

	// 创建 Casdoor 客户端
	client, err := casdoor.NewClient(casdoorConfig)
	if err != nil {
		return nil, fmt.Errorf("创建 Casdoor 客户端失败: %w", err)
	}

	log.Printf("Casdoor 客户端初始化成功: %s", c.Casdoor.Endpoint)
	return client, nil
}

// createServiceGroupTables 创建服务组相关表
func createServiceGroupTables(db *sql.DB) error {
	schema := `
	-- 服务组表
	CREATE TABLE IF NOT EXISTS service_groups (
		id BIGSERIAL PRIMARY KEY,
		name VARCHAR(100) NOT NULL UNIQUE,
		code VARCHAR(100) NOT NULL DEFAULT '',
		consul_address VARCHAR(255) NOT NULL,
		consul_token VARCHAR(255),
		consul_datacenter VARCHAR(50) DEFAULT 'dc1',
		description TEXT,
		status SMALLINT DEFAULT 1,
		created_by VARCHAR(100),
		created_at TIMESTAMP DEFAULT NOW(),
		updated_at TIMESTAMP DEFAULT NOW()
	);

	-- 兼容旧库：补齐可能缺失的列
	ALTER TABLE service_groups ADD COLUMN IF NOT EXISTS code VARCHAR(100) NOT NULL DEFAULT '';
	ALTER TABLE service_groups ADD COLUMN IF NOT EXISTS consul_datacenter VARCHAR(50) DEFAULT 'dc1';
	ALTER TABLE service_groups ADD COLUMN IF NOT EXISTS status SMALLINT DEFAULT 1;
	ALTER TABLE service_groups ADD COLUMN IF NOT EXISTS created_by VARCHAR(100);
	ALTER TABLE service_groups ADD COLUMN IF NOT EXISTS datacenter VARCHAR(50);

	-- 服务组用户权限表
	CREATE TABLE IF NOT EXISTS service_group_users (
		id BIGSERIAL PRIMARY KEY,
		group_id BIGINT NOT NULL,
		user_id VARCHAR(100) NOT NULL,
		username VARCHAR(100) NOT NULL DEFAULT '',
		permissions TEXT[] DEFAULT '{read}',
		created_by VARCHAR(100),
		created_at TIMESTAMP DEFAULT NOW(),
		updated_at TIMESTAMP DEFAULT NOW(),
		FOREIGN KEY (group_id) REFERENCES service_groups(id) ON DELETE CASCADE,
		UNIQUE(group_id, user_id)
	);

	-- 兼容旧库：补齐可能缺失的列，并为 username 提供默认值
	-- （历史库里 username 为 NOT NULL 且无默认值，会导致插入失败）
	ALTER TABLE service_group_users ADD COLUMN IF NOT EXISTS username VARCHAR(100);
	ALTER TABLE service_group_users ALTER COLUMN username SET DEFAULT '';
	ALTER TABLE service_group_users ADD COLUMN IF NOT EXISTS updated_at TIMESTAMP DEFAULT NOW();
	ALTER TABLE service_group_users ADD COLUMN IF NOT EXISTS created_by VARCHAR(100);
	ALTER TABLE service_group_users ALTER COLUMN permissions SET DEFAULT '{read}';

	-- 服务组角色权限表（历史表：按服务组+角色名授权，保留兼容）
	CREATE TABLE IF NOT EXISTS service_group_roles (
		id BIGSERIAL PRIMARY KEY,
		group_id BIGINT NOT NULL,
		role_name VARCHAR(100) NOT NULL,
		permissions TEXT[] DEFAULT '{read}',
		created_by VARCHAR(100),
		created_at TIMESTAMP DEFAULT NOW(),
		updated_at TIMESTAMP DEFAULT NOW(),
		FOREIGN KEY (group_id) REFERENCES service_groups(id) ON DELETE CASCADE,
		UNIQUE(group_id, role_name)
	);

	ALTER TABLE service_group_roles ADD COLUMN IF NOT EXISTS updated_at TIMESTAMP DEFAULT NOW();
	ALTER TABLE service_group_roles ADD COLUMN IF NOT EXISTS created_by VARCHAR(100);
	ALTER TABLE service_group_roles ALTER COLUMN permissions SET DEFAULT '{read}';

	-- ============================================================
	-- 人员组织：角色 / 团队 / 团队成员 / 团队-服务组授权
	-- ============================================================

	-- 角色：可复用的权限集合（read/write/delete）
	CREATE TABLE IF NOT EXISTS roles (
		id BIGSERIAL PRIMARY KEY,
		name VARCHAR(100) NOT NULL UNIQUE,
		code VARCHAR(100) NOT NULL DEFAULT '',
		description TEXT,
		permissions TEXT[] DEFAULT '{}',
		created_at TIMESTAMP DEFAULT NOW(),
		updated_at TIMESTAMP DEFAULT NOW()
	);

	-- 团队
	CREATE TABLE IF NOT EXISTS teams (
		id BIGSERIAL PRIMARY KEY,
		name VARCHAR(100) NOT NULL UNIQUE,
		code VARCHAR(100) NOT NULL DEFAULT '',
		description TEXT,
		status SMALLINT DEFAULT 1,
		created_by VARCHAR(100),
		created_at TIMESTAMP DEFAULT NOW(),
		updated_at TIMESTAMP DEFAULT NOW()
	);

	-- 团队成员（user_id 为 Casdoor 用户 ID）
	CREATE TABLE IF NOT EXISTS team_members (
		id BIGSERIAL PRIMARY KEY,
		team_id BIGINT NOT NULL,
		user_id VARCHAR(100) NOT NULL,
		username VARCHAR(100),
		display_name VARCHAR(200),
		created_at TIMESTAMP DEFAULT NOW(),
		FOREIGN KEY (team_id) REFERENCES teams(id) ON DELETE CASCADE,
		UNIQUE(team_id, user_id)
	);

	-- 团队-服务组授权：permissions 为直接权限，role_ids 为引用角色的权限（取并集），
	-- services 为授权的服务名（空 = 无权限；包含 "*" = 该服务组下全部服务）
	CREATE TABLE IF NOT EXISTS team_group_permissions (
		id BIGSERIAL PRIMARY KEY,
		team_id BIGINT NOT NULL,
		group_id BIGINT NOT NULL,
		permissions TEXT[] DEFAULT '{}',
		role_ids BIGINT[] DEFAULT '{}',
		services TEXT[] DEFAULT '{}',
		created_at TIMESTAMP DEFAULT NOW(),
		updated_at TIMESTAMP DEFAULT NOW(),
		FOREIGN KEY (team_id) REFERENCES teams(id) ON DELETE CASCADE,
		FOREIGN KEY (group_id) REFERENCES service_groups(id) ON DELETE CASCADE,
		UNIQUE(team_id, group_id)
	);

	-- 兼容旧库：补齐 services 列
	ALTER TABLE team_group_permissions ADD COLUMN IF NOT EXISTS services TEXT[] DEFAULT '{}';

	-- Consul 实例持久化表
	CREATE TABLE IF NOT EXISTS consul_instances (
		id BIGSERIAL PRIMARY KEY,
		instance_id VARCHAR(255) NOT NULL,
		service_name VARCHAR(100) NOT NULL,
		group_id BIGINT NOT NULL,
		address VARCHAR(100) NOT NULL,
		port INT NOT NULL,
		tags TEXT[] DEFAULT '{}',
		meta JSONB,
		health_check JSONB,
		status VARCHAR(20) DEFAULT 'passing',
		datacenter VARCHAR(50) DEFAULT 'dc1',
		node_name VARCHAR(100),
		created_by VARCHAR(100),
		created_at TIMESTAMP DEFAULT NOW(),
		updated_at TIMESTAMP DEFAULT NOW(),
		FOREIGN KEY (group_id) REFERENCES service_groups(id) ON DELETE CASCADE,
		UNIQUE(group_id, instance_id)
	);

	-- 审计日志表
	CREATE TABLE IF NOT EXISTS audit_logs (
		id BIGSERIAL PRIMARY KEY,
		user_id VARCHAR(100),
		username VARCHAR(100),
		action VARCHAR(50),
		resource_type VARCHAR(50),
		resource_id VARCHAR(100),
		resource_name VARCHAR(255),
		group_id BIGINT,
		details JSONB,
		ip_address VARCHAR(50),
		user_agent TEXT,
		status VARCHAR(20),
		error_message TEXT,
		created_at TIMESTAMP DEFAULT NOW()
	);

	-- 创建索引
	CREATE INDEX IF NOT EXISTS idx_service_groups_code ON service_groups(code);
	CREATE INDEX IF NOT EXISTS idx_service_group_users_group ON service_group_users(group_id);
	CREATE INDEX IF NOT EXISTS idx_service_group_users_user ON service_group_users(user_id);
	CREATE INDEX IF NOT EXISTS idx_service_group_roles_group ON service_group_roles(group_id);
	CREATE INDEX IF NOT EXISTS idx_teams_code ON teams(code);
	CREATE INDEX IF NOT EXISTS idx_team_members_team ON team_members(team_id);
	CREATE INDEX IF NOT EXISTS idx_team_members_user ON team_members(user_id);
	CREATE INDEX IF NOT EXISTS idx_team_group_team ON team_group_permissions(team_id);
	CREATE INDEX IF NOT EXISTS idx_team_group_group ON team_group_permissions(group_id);
	CREATE INDEX IF NOT EXISTS idx_roles_code ON roles(code);
	CREATE INDEX IF NOT EXISTS idx_consul_instances_group ON consul_instances(group_id);
	CREATE INDEX IF NOT EXISTS idx_consul_instances_service ON consul_instances(service_name);
	CREATE INDEX IF NOT EXISTS idx_consul_instances_status ON consul_instances(status);
	CREATE INDEX IF NOT EXISTS idx_consul_instances_created ON consul_instances(created_at DESC);
	CREATE INDEX IF NOT EXISTS idx_consul_instances_datacenter ON consul_instances(datacenter);
	CREATE INDEX IF NOT EXISTS idx_consul_instances_meta ON consul_instances USING GIN (meta);
	CREATE INDEX IF NOT EXISTS idx_audit_logs_user ON audit_logs(user_id);
	CREATE INDEX IF NOT EXISTS idx_audit_logs_created ON audit_logs(created_at DESC);
	CREATE INDEX IF NOT EXISTS idx_audit_logs_group ON audit_logs(group_id);
	-- 列表/过滤高频字段补索引
	CREATE INDEX IF NOT EXISTS idx_service_groups_created ON service_groups(created_at DESC);
	CREATE INDEX IF NOT EXISTS idx_audit_logs_username ON audit_logs(username);
	CREATE INDEX IF NOT EXISTS idx_audit_logs_action ON audit_logs(action);
	CREATE INDEX IF NOT EXISTS idx_audit_logs_resource ON audit_logs(resource_type);
	CREATE INDEX IF NOT EXISTS idx_audit_logs_status ON audit_logs(status);
	`

	_, err := db.Exec(schema)
	if err != nil {
		return fmt.Errorf("创建表失败: %w", err)
	}

	log.Println("服务组和实例相关表创建成功")
	return nil
}
