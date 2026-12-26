package instance

import (
	"context"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/hashicorp/consul/api"
	"github.com/zeromicro/go-zero/core/logx"

	"github.com/iflyelf/consul_mgr/internal/pkg/distlock"
	"github.com/iflyelf/consul_mgr/internal/pkg/parallel"
	"github.com/iflyelf/consul_mgr/internal/svc"
)

const clusterDedupLockKey int64 = 733001002

// ClusterDedupSummary 全集群自动去重结果摘要
type ClusterDedupSummary struct {
	Groups      int `json:"groups"`       // 扫描的服务组数量
	Duplicates  int `json:"duplicates"`   // 发现重复 ServiceID 数量
	Deleted     int `json:"deleted"`      // 实际清理的重复副本数
	WouldDelete int `json:"would_delete"` // 预检模式下将清理的副本数
	Failed      int `json:"failed"`       // 清理失败数
}

type dedupGroupRow struct {
	ID   int64  `db:"id"`
	Name string `db:"name"`
}

type duplicateReplica struct {
	node string
	addr string
	dc   string
}

type duplicateTask struct {
	serviceID string
	keepNode  string
	replicas  []duplicateReplica
}

// StartDedupScheduler 启动全集群定期自动去重调度器。
// 多副本部署时通过 PostgreSQL advisory lock 保证同一时刻仅一个副本执行；
// 每 5 秒检查一次配置快照，页面修改开关/周期/预检/排除服务后可即时生效。
func StartDedupScheduler(ctx context.Context, svcCtx *svc.ServiceContext) {
	go func() {
		cfg := svcCtx.Config()
		enabled := cfg.Dedup.Enabled
		lastRun := time.Now()
		if enabled {
			interval := time.Duration(cfg.Dedup.IntervalSeconds) * time.Second
			if interval <= 0 {
				interval = time.Hour
			}
			logx.Infof("[cluster-dedup] 已启用全集群定时自动去重: 周期=%s 启动执行=%v 预检=%v 排除服务=%v",
				interval, cfg.Dedup.RunOnStart, cfg.Dedup.DryRun, cfg.Dedup.ExcludeServices)
			if cfg.Dedup.RunOnStart {
				lastRun = time.Now()
				runClusterDedupOnce(ctx, svcCtx)
			}
		} else {
			logx.Infof("[cluster-dedup] 全集群自动去重未启用（可在页面「系统设置 → 全集群自动去重」中开启）")
		}

		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-ticker.C:
				cfg := svcCtx.Config()
				if !cfg.Dedup.Enabled {
					if enabled {
						logx.Infof("[cluster-dedup] 页面配置已关闭全集群自动去重")
						enabled = false
					}
					continue
				}
				if !enabled {
					enabled = true
					lastRun = now
					interval := time.Duration(cfg.Dedup.IntervalSeconds) * time.Second
					if interval <= 0 {
						interval = time.Hour
					}
					logx.Infof("[cluster-dedup] 页面配置已开启全集群自动去重，立即执行一次（周期=%s，预检=%v）", interval, cfg.Dedup.DryRun)
					runClusterDedupOnce(ctx, svcCtx)
					continue
				}
				interval := time.Duration(cfg.Dedup.IntervalSeconds) * time.Second
				if interval <= 0 {
					interval = time.Hour
				}
				if now.Sub(lastRun) >= interval {
					lastRun = now
					runClusterDedupOnce(ctx, svcCtx)
				}
			}
		}
	}()
}

func runClusterDedupOnce(ctx context.Context, svcCtx *svc.ServiceContext) {
	lock, ok, err := distlock.TryAcquire(ctx, svcCtx.RawDB, clusterDedupLockKey)
	if err != nil {
		logx.Errorf("[cluster-dedup] 获取分布式锁失败: %v", err)
		return
	}
	if !ok {
		logx.Infof("[cluster-dedup] 其他副本正在执行自动去重，跳过本次")
		return
	}
	defer lock.Release()

	summary, err := RunClusterDedup(ctx, svcCtx)
	if err != nil {
		logx.Errorf("[cluster-dedup] 自动去重失败: %v", err)
		return
	}
	logx.Infof("[cluster-dedup] 自动去重完成: 服务组=%d 重复实例=%d 删除副本=%d 预检将删除=%d 失败=%d",
		summary.Groups, summary.Duplicates, summary.Deleted, summary.WouldDelete, summary.Failed)
}

// RunClusterDedupNow 立即执行一次全集群去重（页面手动触发）。
// 与定时任务共用分布式锁，避免多个任务同时执行；当前配置为 DryRun 时只预检不删除。
func RunClusterDedupNow(ctx context.Context, svcCtx *svc.ServiceContext) (*ClusterDedupSummary, error) {
	lock, ok, err := distlock.TryAcquire(ctx, svcCtx.RawDB, clusterDedupLockKey)
	if err != nil {
		return nil, fmt.Errorf("获取分布式锁失败: %w", err)
	}
	if !ok {
		return nil, fmt.Errorf("已有去重任务正在执行，请稍后再试")
	}
	defer lock.Release()
	return RunClusterDedup(ctx, svcCtx)
}

// RunClusterDedup 扫描所有启用的服务组并清理跨节点重复的服务副本。
func RunClusterDedup(ctx context.Context, svcCtx *svc.ServiceContext) (*ClusterDedupSummary, error) {
	cfg := svcCtx.Config()
	exclude := make(map[string]bool)
	for _, s := range cfg.Dedup.ExcludeServices {
		if v := strings.ToLower(strings.TrimSpace(s)); v != "" {
			exclude[v] = true
		}
	}
	// 始终排除 consul：每个 Consul 节点都会注册自身的 consul 服务，属于合法多节点存在
	exclude["consul"] = true

	var groups []dedupGroupRow
	query := `SELECT id, name FROM service_groups WHERE COALESCE(status,1) = 1 AND COALESCE(consul_address,'') <> ''`
	if err := svcCtx.DB.QueryRowsCtx(ctx, &groups, query); err != nil {
		return nil, fmt.Errorf("查询服务组失败: %w", err)
	}

	summary := &ClusterDedupSummary{Groups: len(groups)}
	for _, g := range groups {
		deleted, wouldDelete, duplicates, failed := deduplicateGroup(ctx, svcCtx, g, exclude, cfg.Dedup.DryRun)
		summary.Duplicates += duplicates
		summary.Deleted += deleted
		summary.WouldDelete += wouldDelete
		summary.Failed += failed
		if deleted > 0 {
			svcCtx.InvalidateGroupCaches(ctx, g.ID)
		}
	}
	return summary, nil
}

func deduplicateGroup(
	ctx context.Context,
	svcCtx *svc.ServiceContext,
	g dedupGroupRow,
	exclude map[string]bool,
	dryRun bool,
) (deleted, wouldDelete, duplicates, failed int) {
	mc, err := svcCtx.GetConsulClient(ctx, g.ID)
	if err != nil {
		logx.Errorf("[cluster-dedup] 服务组 %s(%d) 获取 Consul 客户端失败: %v", g.Name, g.ID, err)
		return 0, 0, 0, 1
	}
	client := mc.GetAPIClient()

	targetNode, _, terr := mc.TargetNode()
	if terr != nil {
		logx.Errorf("[cluster-dedup] 服务组 %s(%d) 获取固定写入节点失败: %v", g.Name, g.ID, terr)
		return 0, 0, 0, 1
	}

	services, _, err := client.Catalog().Services(&api.QueryOptions{RequireConsistent: true})
	if err != nil {
		logx.Errorf("[cluster-dedup] 服务组 %s(%d) 查询服务列表失败: %v", g.Name, g.ID, err)
		return 0, 0, 0, 1
	}

	names := make([]string, 0, len(services))
	for name := range services {
		if exclude[strings.ToLower(strings.TrimSpace(name))] {
			continue
		}
		names = append(names, name)
	}
	sort.Strings(names)

	concurrency := svcCtx.ConsulConcurrency()
	perSvc := parallel.Map(names, concurrency, func(name string) []duplicateTask {
		entries, _, eerr := client.Catalog().Service(name, "", &api.QueryOptions{RequireConsistent: true})
		if eerr != nil {
			logx.Errorf("[cluster-dedup] 服务组 %s(%d) 查询服务 %s 实例失败: %v", g.Name, g.ID, name, eerr)
			return nil
		}
		return findDuplicateTasks(name, entries, targetNode)
	})

	var tasks []duplicateTask
	for _, list := range perSvc {
		tasks = append(tasks, list...)
	}
	if len(tasks) == 0 {
		return 0, 0, 0, 0
	}
	sort.Slice(tasks, func(i, j int) bool { return tasks[i].serviceID < tasks[j].serviceID })

	var del, wd, fail int64
	_ = parallel.ForEach(tasks, concurrency, func(_ int, t duplicateTask) error {
		for _, r := range t.replicas {
			if dryRun {
				logx.Infof("[cluster-dedup] DRY-RUN 将删除重复副本 %s@%s (保留节点 %s)", t.serviceID, r.node, t.keepNode)
				atomic.AddInt64(&wd, 1)
				continue
			}
			if derr := mc.DeregisterInstance(r.node, r.addr, t.serviceID); derr != nil {
				logx.Errorf("[cluster-dedup] 清理重复副本失败 %s@%s: %v", t.serviceID, r.node, derr)
				atomic.AddInt64(&fail, 1)
			} else {
				logx.Infof("[cluster-dedup] 已清理重复副本 %s@%s (保留节点 %s)", t.serviceID, r.node, t.keepNode)
				atomic.AddInt64(&del, 1)
			}
		}
		return nil
	})

	deleted = int(del)
	wouldDelete = int(wd)
	failed = int(fail)
	duplicates = len(tasks)
	return
}

// findDuplicateTasks 从某服务的 Catalog 条目中识别跨节点重复副本。
//
// 安全规则：
//   - 跳过 ServiceID == ServiceName 的服务（常见每节点独立注册的合法多副本）；
//   - 仅当同一 ServiceID 的副本实例定义完全一致（服务名/地址/端口/Tags/Meta）才视为重复；
//   - 无 ServiceAddress 且无 ServiceMeta 时保守跳过，避免误删无法确认身份的每节点服务。
func findDuplicateTasks(serviceName string, entries []*api.CatalogService, targetNode string) []duplicateTask {
	byID := make(map[string][]*api.CatalogService)
	for _, e := range entries {
		if e == nil || strings.TrimSpace(e.ServiceID) == "" {
			continue
		}
		byID[e.ServiceID] = append(byID[e.ServiceID], e)
	}

	var tasks []duplicateTask
	for serviceID, list := range byID {
		if len(list) < 2 || serviceID == serviceName {
			continue
		}
		nodes := make(map[string]*api.CatalogService)
		for _, e := range list {
			if strings.TrimSpace(e.Node) == "" {
				continue
			}
			if _, exists := nodes[e.Node]; !exists {
				nodes[e.Node] = e
			}
		}
		if len(nodes) < 2 {
			continue
		}
		first := list[0]
		if strings.TrimSpace(first.ServiceAddress) == "" && len(first.ServiceMeta) == 0 {
			continue
		}
		identical := true
		for _, e := range list[1:] {
			if !sameCatalogInstance(first, e) {
				identical = false
				break
			}
		}
		if !identical {
			continue
		}

		nodeNames := make([]string, 0, len(nodes))
		for n := range nodes {
			nodeNames = append(nodeNames, n)
		}
		sort.Strings(nodeNames)

		keepNode := nodeNames[0]
		if _, ok := nodes[targetNode]; ok {
			keepNode = targetNode
		}
		var replicas []duplicateReplica
		for _, n := range nodeNames {
			if n == keepNode {
				continue
			}
			e := nodes[n]
			replicas = append(replicas, duplicateReplica{node: n, addr: e.Address, dc: e.Datacenter})
		}
		if len(replicas) == 0 {
			continue
		}
		tasks = append(tasks, duplicateTask{serviceID: serviceID, keepNode: keepNode, replicas: replicas})
	}
	sort.Slice(tasks, func(i, j int) bool { return tasks[i].serviceID < tasks[j].serviceID })
	return tasks
}

func sameCatalogInstance(a, b *api.CatalogService) bool {
	if a == nil || b == nil {
		return false
	}
	if a.ServiceName != b.ServiceName || a.ServiceAddress != b.ServiceAddress || a.ServicePort != b.ServicePort {
		return false
	}
	at := append([]string(nil), a.ServiceTags...)
	bt := append([]string(nil), b.ServiceTags...)
	sort.Strings(at)
	sort.Strings(bt)
	if !reflect.DeepEqual(at, bt) {
		return false
	}
	return reflect.DeepEqual(a.ServiceMeta, b.ServiceMeta)
}
