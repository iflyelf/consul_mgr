package instance

import (
	"testing"

	"github.com/hashicorp/consul/api"
)

func TestFindDuplicateTasks(t *testing.T) {
	mk := func(node, nodeAddr, serviceID string, addr string, meta map[string]string) *api.CatalogService {
		return &api.CatalogService{
			Node: node, Address: nodeAddr, Datacenter: "xiaonuo",
			ServiceID: serviceID, ServiceName: "blackbox_exporter",
			ServiceAddress: addr, ServicePort: 8080, ServiceMeta: meta,
		}
	}

	// 同一 ServiceID 在 3 个节点完全一致 -> 保留固定节点 mwc-01，删除另外 2 个
	meta := map[string]string{"instance": "1.1.1.1"}
	entries := []*api.CatalogService{
		mk("mwc-01", "10.1.230.28", "id-1", "", meta),
		mk("mwc-02", "10.1.230.29", "id-1", "", meta),
		mk("mwc-03", "10.1.230.30", "id-1", "", meta),
	}
	tasks := findDuplicateTasks("blackbox_exporter", entries, "mwc-01")
	if len(tasks) != 1 || tasks[0].keepNode != "mwc-01" || len(tasks[0].replicas) != 2 {
		t.Fatalf("unexpected tasks: %+v", tasks)
	}

	// 固定节点不在副本中 -> 保留节点名排序第一台，避免全部删除
	tasks = findDuplicateTasks("blackbox_exporter", entries, "mwc-09")
	if len(tasks) != 1 || tasks[0].keepNode != "mwc-01" || len(tasks[0].replicas) != 2 {
		t.Fatalf("unexpected fallback keep node: %+v", tasks)
	}

	// ServiceID == ServiceName 的每节点合法服务不处理
	sameName := "blackbox_exporter"
	legit := []*api.CatalogService{
		mk("mwc-01", "10.1.230.28", sameName, "10.1.230.28", meta),
		mk("mwc-02", "10.1.230.29", sameName, "10.1.230.29", meta),
	}
	if tasks := findDuplicateTasks("blackbox_exporter", legit, "mwc-01"); len(tasks) != 0 {
		t.Fatalf("expected skip ServiceID==ServiceName, got %+v", tasks)
	}

	// ServiceAddress 不同（每节点独立实例）不处理
	differentAddr := []*api.CatalogService{
		mk("mwc-01", "10.1.230.28", "id-2", "10.0.0.1", meta),
		mk("mwc-02", "10.1.230.29", "id-2", "10.0.0.2", meta),
	}
	if tasks := findDuplicateTasks("blackbox_exporter", differentAddr, "mwc-01"); len(tasks) != 0 {
		t.Fatalf("expected skip different address, got %+v", tasks)
	}

	// 无地址且无 Meta 的实例保守跳过
	empty := []*api.CatalogService{
		mk("mwc-01", "10.1.230.28", "id-3", "", nil),
		mk("mwc-02", "10.1.230.29", "id-3", "", nil),
	}
	if tasks := findDuplicateTasks("blackbox_exporter", empty, "mwc-01"); len(tasks) != 0 {
		t.Fatalf("expected skip no-identity service, got %+v", tasks)
	}

	// Meta 不同不处理
	differentMeta := []*api.CatalogService{
		mk("mwc-01", "10.1.230.28", "id-4", "", map[string]string{"instance": "a"}),
		mk("mwc-02", "10.1.230.29", "id-4", "", map[string]string{"instance": "b"}),
	}
	if tasks := findDuplicateTasks("blackbox_exporter", differentMeta, "mwc-01"); len(tasks) != 0 {
		t.Fatalf("expected skip different meta, got %+v", tasks)
	}
}
