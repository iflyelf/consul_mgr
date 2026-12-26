package consul

import (
	"fmt"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/hashicorp/consul/api"

	"github.com/iflyelf/consul_mgr/internal/pkg/parallel"
)

// Client Consul 客户端封装
type Client struct {
	client     *api.Client
	config     *Config
	address    string
	token      string
	datacenter string
	httpClient *http.Client
}

// Config Consul 配置
type Config struct {
	Address    string
	Token      string
	Datacenter string
	Timeout    time.Duration
}

// NewClient 创建 Consul 客户端
func NewClient(cfg *Config) (*Client, error) {
	config := api.DefaultConfig()
	config.Address = cfg.Address
	config.Token = cfg.Token
	config.Datacenter = cfg.Datacenter

	// 关键：Consul 通常部署在内网，必须禁用 HTTP 代理，
	// 否则 HTTP_PROXY 环境变量会导致请求被代理拦截而超时。
	timeout := 10 * time.Second
	if cfg.Timeout > 0 {
		timeout = cfg.Timeout
	}
	httpClient := &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			Proxy: nil, // 不使用代理
			// 连接池：并发批量查询各服务时，默认 MaxIdleConnsPerHost=2
			// 会导致大量连接反复新建，显著拖慢。这里放宽以提升复用率。
			MaxIdleConns:        200,
			MaxIdleConnsPerHost: 64,
			MaxConnsPerHost:     0, // 不限制总连接数
			IdleConnTimeout:     90 * time.Second,
		},
	}
	config.HttpClient = httpClient

	client, err := api.NewClient(config)
	if err != nil {
		return nil, fmt.Errorf("创建 Consul 客户端失败: %w", err)
	}

	return &Client{
		client:     client,
		config:     cfg,
		address:    cfg.Address,
		token:      cfg.Token,
		datacenter: cfg.Datacenter,
		httpClient: httpClient,
	}, nil
}

// GetAPIClient 获取原生 API Client
func (c *Client) GetAPIClient() *api.Client {
	return c.client
}

// Address 返回客户端配置的 Consul 地址
func (c *Client) Address() string {
	return c.address
}

// DetectDatacenter 自动检测 Consul 的数据中心
//
// 返回:
//
//	string - 数据中心名称
//	string - 节点名称
//	error - 错误信息
func (c *Client) DetectDatacenter() (string, string, error) {
	self, err := c.client.Agent().Self()
	if err != nil {
		return "", "", fmt.Errorf("获取 Consul 信息失败: %w", err)
	}

	datacenter := ""
	nodeName := ""
	if cfg := self["Config"]; cfg != nil {
		if v, ok := cfg["Datacenter"].(string); ok {
			datacenter = v
		}
		if v, ok := cfg["NodeName"].(string); ok {
			nodeName = v
		}
	}

	if datacenter == "" {
		return "", "", fmt.Errorf("无法检测到数据中心")
	}

	return datacenter, nodeName, nil
}

// TestConnection 测试连接
func (c *Client) TestConnection() error {
	_, err := c.client.Agent().Self()
	if err != nil {
		return fmt.Errorf("连接测试失败: %w", err)
	}
	return nil
}

// GetServices 获取所有服务列表
func (c *Client) GetServices() (map[string][]string, error) {
	services, _, err := c.client.Catalog().Services(&api.QueryOptions{RequireConsistent: true})
	if err != nil {
		return nil, fmt.Errorf("获取服务列表失败: %w", err)
	}
	return services, nil
}

// GetServiceInstances 获取服务的所有实例
func (c *Client) GetServiceInstances(serviceName string) ([]*api.CatalogService, error) {
	services, _, err := c.client.Catalog().Service(serviceName, "", &api.QueryOptions{RequireConsistent: true})
	if err != nil {
		return nil, fmt.Errorf("获取服务实例失败: %w", err)
	}
	return services, nil
}

// GetServiceHealth 获取服务健康状态
func (c *Client) GetServiceHealth(serviceName string) ([]*api.ServiceEntry, error) {
	entries, _, err := c.client.Health().Service(serviceName, "", false, &api.QueryOptions{RequireConsistent: true})
	if err != nil {
		return nil, fmt.Errorf("获取服务健康状态失败: %w", err)
	}
	return entries, nil
}

// RegisterService 注册服务实例
func (c *Client) RegisterService(registration *api.AgentServiceRegistration) error {
	err := c.client.Agent().ServiceRegister(registration)
	if err != nil {
		return fmt.Errorf("注册服务失败: %w", err)
	}
	return nil
}

// CatalogServiceIndex 按 ServiceID 归类的集群 Catalog 条目索引
type CatalogServiceIndex map[string][]*api.CatalogService

// BuildCatalogServiceIndex 扫描集群全部服务，建立 ServiceID -> Catalog 条目索引
//
// 说明：Consul 没有按 ServiceID 直接查询 Catalog 的接口，批量删除时先构建一次索引，
// 避免每个实例都全量扫描所有服务。
func BuildCatalogServiceIndex(client *api.Client) (CatalogServiceIndex, error) {
	services, _, err := client.Catalog().Services(&api.QueryOptions{RequireConsistent: true})
	if err != nil {
		return nil, fmt.Errorf("查询服务列表失败: %w", err)
	}

	names := make([]string, 0, len(services))
	for name := range services {
		names = append(names, name)
	}

	type result struct {
		name    string
		entries []*api.CatalogService
		err     error
	}
	results := parallel.Map(names, parallel.DefaultConcurrency, func(name string) result {
		entries, _, eerr := client.Catalog().Service(name, "", &api.QueryOptions{RequireConsistent: true})
		return result{name: name, entries: entries, err: eerr}
	})

	index := make(CatalogServiceIndex)
	for _, r := range results {
		if r.err != nil {
			return nil, fmt.Errorf("查询服务 %s 实例失败: %w", r.name, r.err)
		}
		for _, e := range r.entries {
			if e == nil || e.ServiceID == "" {
				continue
			}
			index[e.ServiceID] = append(index[e.ServiceID], e)
		}
	}
	return index, nil
}

// findCatalogEntries 查找指定 ServiceID 的 Catalog 条目
func findCatalogEntries(client *api.Client, serviceID string) ([]*api.CatalogService, error) {
	// 先按服务名直查（ServiceID 与 ServiceName 相同时可省去全量扫描）
	if entries, _, err := client.Catalog().Service(serviceID, "", &api.QueryOptions{RequireConsistent: true}); err == nil {
		var hits []*api.CatalogService
		for _, e := range entries {
			if e.ServiceID == serviceID {
				hits = append(hits, e)
			}
		}
		if len(hits) > 0 {
			return hits, nil
		}
	}

	index, err := BuildCatalogServiceIndex(client)
	if err != nil {
		return nil, err
	}
	return index[serviceID], nil
}

// FindCatalogEntries 查找 ServiceID 在集群 Catalog 中的条目
// （供实例详情/更新等跨节点场景使用，避免 VIP 落到非归属节点时 Agent API 404）
func (c *Client) FindCatalogEntries(serviceID string) ([]*api.CatalogService, error) {
	return findCatalogEntries(c.client, serviceID)
}

// RegisterServiceOnNode 在指定节点 Agent 上注册/更新服务
func (c *Client) RegisterServiceOnNode(nodeAddress string, registration *api.AgentServiceRegistration) error {
	agentClient, err := c.agentClientForNode(nodeAddress)
	if err != nil {
		return err
	}
	if err := agentClient.Agent().ServiceRegister(registration); err != nil {
		return fmt.Errorf("注册服务失败: %w", err)
	}
	return nil
}

// orderedTargetNodes 按优先级返回候选写入节点：
// 优先匹配 baseAddress 指向的节点地址（直连单节点场景），其余按节点名排序，
// 保证通过 VIP 也能自动、稳定、可重复地选出固定写入节点。
func orderedTargetNodes(nodes []*api.Node, baseAddress string) []*api.Node {
	baseHost := ""
	if _, hostPort := splitConsulAddress(baseAddress); hostPort != "" {
		if h, _, err := net.SplitHostPort(hostPort); err == nil {
			baseHost = strings.Trim(h, "[]")
		}
	}
	valid := make([]*api.Node, 0, len(nodes))
	for _, n := range nodes {
		if n == nil || strings.TrimSpace(n.Node) == "" || strings.TrimSpace(n.Address) == "" {
			continue
		}
		valid = append(valid, n)
	}
	if len(valid) == 0 {
		return nil
	}
	sort.SliceStable(valid, func(i, j int) bool {
		mi := baseHost != "" && strings.EqualFold(strings.TrimSpace(valid[i].Address), baseHost)
		mj := baseHost != "" && strings.EqualFold(strings.TrimSpace(valid[j].Address), baseHost)
		if mi != mj {
			return mi
		}
		return valid[i].Node < valid[j].Node
	})
	return valid
}

// pickTargetNode 从集群节点中选出固定写入节点。
func pickTargetNode(nodes []*api.Node, baseAddress string) (string, string) {
	ordered := orderedTargetNodes(nodes, baseAddress)
	if len(ordered) == 0 {
		return "", ""
	}
	return ordered[0].Node, ordered[0].Address
}

// TargetNode 返回集群固定写入节点：
// 通过已配置的 VIP/地址查询 Catalog 节点列表，自动获取节点信息并探测可达性，
// 优先选择排序/直连优先后第一个可达节点，避免 VIP 随机落到不同节点产生重复副本。
func (c *Client) TargetNode() (nodeName, nodeAddress string, err error) {
	nodes, _, nerr := c.client.Catalog().Nodes(&api.QueryOptions{RequireConsistent: true})
	if nerr == nil {
		candidates := orderedTargetNodes(nodes, c.address)
		if len(candidates) > 0 {
			// 并行探测各节点 Agent 是否可达，按优先级取第一个可达节点；
			// 全部探测失败时仍返回优先级最高的节点，由后续写入返回明确错误。
			reachable := make([]bool, len(candidates))
			_ = parallel.ForEach(candidates, parallel.DefaultConcurrency, func(i int, n *api.Node) error {
				agentClient, aerr := c.agentClientForNode(n.Address)
				if aerr != nil {
					return nil
				}
				if _, serr := agentClient.Agent().Self(); serr == nil {
					reachable[i] = true
				}
				return nil
			})
			chosen := candidates[0]
			for i, ok := range reachable {
				if ok {
					chosen = candidates[i]
					break
				}
			}
			return chosen.Node, chosen.Address, nil
		}
	}
	// 兜底：从当前连接 Agent 获取节点名与 LAN 地址
	self, serr := c.client.Agent().Self()
	if serr == nil && self != nil {
		if cfg := self["Config"]; cfg != nil {
			if v, ok := cfg["NodeName"].(string); ok && strings.TrimSpace(v) != "" {
				addr := ""
				if a, ok := cfg["AdvertiseAddrLAN"].(string); ok {
					addr = strings.TrimSpace(a)
				}
				if addr == "" {
					if a, ok := cfg["BindAddr"].(string); ok {
						addr = strings.TrimSpace(a)
					}
				}
				if addr != "" && addr != "0.0.0.0" {
					return strings.TrimSpace(v), addr, nil
				}
			}
		}
	}
	if nerr != nil {
		return "", "", fmt.Errorf("获取集群节点列表失败: %w", nerr)
	}
	if serr != nil {
		return "", "", fmt.Errorf("获取固定写入节点失败: %w", serr)
	}
	return "", "", fmt.Errorf("集群中没有可用的 Consul 节点")
}

// RegisterServiceFixed 在固定写入节点上注册/更新服务
func (c *Client) RegisterServiceFixed(registration *api.AgentServiceRegistration) error {
	_, nodeAddress, err := c.TargetNode()
	if err != nil {
		return err
	}
	return c.RegisterServiceOnNode(nodeAddress, registration)
}

// AgentServicesOnNode 获取指定节点 Agent 上的服务列表
func (c *Client) AgentServicesOnNode(nodeAddress string) (map[string]*api.AgentService, error) {
	agentClient, err := c.agentClientForNode(nodeAddress)
	if err != nil {
		return nil, err
	}
	services, err := agentClient.Agent().Services()
	if err != nil {
		return nil, fmt.Errorf("查询节点 %s Agent 服务列表失败: %w", nodeAddress, err)
	}
	return services, nil
}

// AgentServiceOnNode 获取指定节点 Agent 上的单个服务
func (c *Client) AgentServiceOnNode(nodeAddress, serviceID string) (*api.AgentService, error) {
	agentClient, err := c.agentClientForNode(nodeAddress)
	if err != nil {
		return nil, err
	}
	svc, _, err := agentClient.Agent().Service(serviceID, nil)
	if err != nil {
		return nil, err
	}
	return svc, nil
}

// DeregisterService 注销服务实例（直达归属节点 Agent，彻底注销）
//
// 说明:
//
//	Consul 服务实际由注册它的节点 Agent 维护。若只调用 Catalog.Deregister，
//	归属节点 Agent 会在 anti-entropy 周期（默认 1 分钟）把本地服务重新同步回
//	Catalog，表现为「删除后一会儿又自动恢复」。
//	因此必须：
//	  1. 从 Catalog 定位该 ServiceID 所属的全部节点；
//	  2. 直连各归属节点的 Agent API 执行 ServiceDeregister；
//	  3. 再清理 Catalog 记录，保证列表立即一致。
func (c *Client) DeregisterService(serviceID string) error {
	entries, err := findCatalogEntries(c.client, serviceID)
	if err != nil {
		return err
	}
	if len(entries) == 0 {
		// Catalog 中已不存在：兼容刚注册尚未同步到 Catalog 的情况，尝试本地 Agent
		derr := c.client.Agent().ServiceDeregister(serviceID)
		if derr == nil || isUnknownServiceErr(derr) {
			return nil
		}
		return fmt.Errorf("注销服务失败: %w", derr)
	}
	return c.deregisterCatalogEntries(entries, serviceID)
}

// DeregisterServiceWithIndex 使用已构建的 Catalog 索引注销实例（批量删除复用索引）
func (c *Client) DeregisterServiceWithIndex(serviceID string, index CatalogServiceIndex) error {
	entries := index[serviceID]
	if len(entries) == 0 {
		// Catalog 中已不存在：兼容刚注册尚未同步到 Catalog 的情况，尝试本地 Agent
		derr := c.client.Agent().ServiceDeregister(serviceID)
		if derr == nil || isUnknownServiceErr(derr) {
			return nil
		}
		return fmt.Errorf("注销服务失败: %w", derr)
	}
	return c.deregisterCatalogEntries(entries, serviceID)
}

// deregisterCatalogEntries 按 Catalog 条目定位归属节点并彻底注销
func (c *Client) deregisterCatalogEntries(entries []*api.CatalogService, serviceID string) error {
	seen := make(map[string]bool, len(entries))
	for _, e := range entries {
		if e == nil || e.ServiceID != serviceID || seen[e.Node] {
			continue
		}
		seen[e.Node] = true

		nodeAddr := e.Address
		if nodeAddr == "" {
			if node, _, nerr := c.client.Catalog().Node(e.Node, nil); nerr == nil &&
				node != nil && node.Node != nil {
				nodeAddr = node.Node.Address
			}
		}
		if err := c.DeregisterInstance(e.Node, nodeAddr, serviceID); err != nil {
			return err
		}
	}
	return nil
}

// DeregisterInstance 注销指定节点上的实例
//
// 说明：调用方已知实例归属节点时使用（如健康检查/去重结果已带节点信息）。
func (c *Client) DeregisterInstance(node, nodeAddress, serviceID string) error {
	if nodeAddress == "" {
		return fmt.Errorf("注销实例失败: 节点 %s 缺少地址，无法直连 Agent", node)
	}
	agentClient, err := c.agentClientForNode(nodeAddress)
	if err != nil {
		return fmt.Errorf("注销实例失败: 创建节点 %s(%s) Agent 客户端失败: %w", node, nodeAddress, err)
	}

	// 关键步骤：直连归属节点 Agent 注销本地注册，阻止 anti-entropy 重新同步
	if derr := agentClient.Agent().ServiceDeregister(serviceID); derr != nil && !isUnknownServiceErr(derr) {
		return fmt.Errorf("注销节点 %s(%s) 本地服务失败: %w", node, nodeAddress, derr)
	}

	// 立即清理 Catalog 记录（Agent 同步存在延迟；若服务仅为 Catalog 注册，这里也负责删除）
	if _, cerr := c.client.Catalog().Deregister(&api.CatalogDeregistration{
		Node:      node,
		ServiceID: serviceID,
	}, nil); cerr != nil {
		return fmt.Errorf("清理节点 %s 的 Catalog 记录失败: %w", node, cerr)
	}
	return nil
}

// agentClientForNode 为指定节点构造直连 Agent API 的客户端
//
// 说明：服务组的 Consul 地址可能是负载均衡/网关（如 10.1.230.8:8500），
// 请求会被转发到任意 Server 节点；而 Agent API 只能操作本节点本地注册的服务。
// 因此需要按节点地址直连归属节点 Agent（沿用原地址的协议与端口）。
func (c *Client) agentClientForNode(nodeAddress string) (*api.Client, error) {
	scheme, baseHostPort := splitConsulAddress(c.address)
	_, port, err := net.SplitHostPort(baseHostPort)
	if err != nil || port == "" {
		port = "8500"
	}

	host := strings.TrimSpace(nodeAddress)
	if strings.Contains(host, "://") {
		if u, uerr := url.Parse(host); uerr == nil {
			host = u.Hostname()
		}
	}
	if h, _, herr := net.SplitHostPort(host); herr == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	if host == "" {
		return nil, fmt.Errorf("节点地址为空")
	}

	cfg := api.DefaultConfig()
	cfg.Scheme = scheme
	cfg.Address = net.JoinHostPort(host, port)
	cfg.Token = c.token
	cfg.Datacenter = c.datacenter
	cfg.HttpClient = c.httpClient
	return api.NewClient(cfg)
}

// splitConsulAddress 拆分 Consul 地址为协议与 host:port
func splitConsulAddress(address string) (scheme, hostport string) {
	scheme = "http"
	hostport = strings.TrimSpace(address)
	if strings.Contains(hostport, "://") {
		if u, err := url.Parse(hostport); err == nil {
			if u.Scheme != "" {
				scheme = u.Scheme
			}
			hostport = u.Host
		}
	}
	if hostport == "" {
		hostport = "127.0.0.1:8500"
	}
	if _, _, err := net.SplitHostPort(hostport); err != nil {
		// 未带端口时补默认端口
		hostport = net.JoinHostPort(strings.Trim(hostport, "[]"), "8500")
	}
	return scheme, hostport
}

// isUnknownServiceErr 判断是否为「未知服务ID」错误
func isUnknownServiceErr(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "Unknown service ID") ||
		strings.Contains(msg, "Unexpected response code: 404")
}

// GetServiceDetail 获取服务详情（包含健康检查信息）
func (c *Client) GetServiceDetail(serviceID string) (*api.AgentService, error) {
	service, _, err := c.client.Agent().Service(serviceID, nil)
	if err != nil {
		return nil, fmt.Errorf("获取服务详情失败: %w", err)
	}
	return service, nil
}

// GetChecks 获取健康检查列表
func (c *Client) GetChecks() (map[string]*api.AgentCheck, error) {
	checks, err := c.client.Agent().Checks()
	if err != nil {
		return nil, fmt.Errorf("获取健康检查列表失败: %w", err)
	}
	return checks, nil
}

// GetAgentServices 获取代理上的所有服务
func (c *Client) GetAgentServices() (map[string]*api.AgentService, error) {
	services, err := c.client.Agent().Services()
	if err != nil {
		return nil, fmt.Errorf("获取代理服务列表失败: %w", err)
	}
	return services, nil
}

// UpdateServiceTags 更新服务标签
func (c *Client) UpdateServiceTags(serviceID string, tags []string) error {
	// Consul 不支持直接更新标签，需要重新注册
	service, err := c.GetServiceDetail(serviceID)
	if err != nil {
		return err
	}

	registration := &api.AgentServiceRegistration{
		ID:      service.ID,
		Name:    service.Service,
		Tags:    tags,
		Port:    service.Port,
		Address: service.Address,
		Meta:    service.Meta,
	}

	return c.RegisterService(registration)
}

// UpdateServiceMeta 更新服务元数据
func (c *Client) UpdateServiceMeta(serviceID string, meta map[string]string) error {
	service, err := c.GetServiceDetail(serviceID)
	if err != nil {
		return err
	}

	registration := &api.AgentServiceRegistration{
		ID:      service.ID,
		Name:    service.Service,
		Tags:    service.Tags,
		Port:    service.Port,
		Address: service.Address,
		Meta:    meta,
	}

	return c.RegisterService(registration)
}

// FriendlyError 将底层网络/Consul 错误转换为面向用户的友好提示
//
// 参数:
//
//	address - Consul 地址
//	err     - 原始错误
//
// 返回:
//
//	error - 友好错误（含原始信息）
func FriendlyError(address string, err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()

	switch {
	case strings.Contains(msg, "context deadline exceeded"),
		strings.Contains(msg, "Client.Timeout exceeded"),
		strings.Contains(msg, "i/o timeout"):
		return fmt.Errorf("连接 Consul 超时（地址: %s），请检查该地址是否可达、网络是否通、Token 是否正确", address)
	case strings.Contains(msg, "connection refused"):
		return fmt.Errorf("无法连接 Consul（地址: %s），连接被拒绝，请确认 Consul 是否已启动、端口是否正确", address)
	case strings.Contains(msg, "no such host"):
		return fmt.Errorf("Consul 域名无法解析（地址: %s），请检查地址是否正确", address)
	case strings.Contains(msg, "no route to host"):
		return fmt.Errorf("无法路由到 Consul（地址: %s），请检查网络连通性", address)
	case strings.Contains(msg, "permission denied"),
		strings.Contains(msg, "403"):
		return fmt.Errorf("访问 Consul 被拒绝（地址: %s），Token 权限不足或无效", address)
	case strings.Contains(msg, "Unknown service ID"):
		return fmt.Errorf("Consul 中不存在该实例（地址: %s），可能已被注销或不属于该 Consul 节点", address)
	}

	return fmt.Errorf("%s（地址: %s）", msg, address)
}
