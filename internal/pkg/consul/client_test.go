package consul

import (
	"testing"

	"github.com/hashicorp/consul/api"
)

func TestPickTargetNode(t *testing.T) {
	nodes := []*api.Node{
		{Node: "mwc-03", Address: "10.1.230.30"},
		{Node: "mwc-01", Address: "10.1.230.28"},
		{Node: "mwc-02", Address: "10.1.230.29"},
	}

	// 默认按节点名排序选第一个
	name, addr := pickTargetNode(nodes, "10.1.230.8:8500")
	if name != "mwc-01" || addr != "10.1.230.28" {
		t.Fatalf("got %s/%s, want mwc-01/10.1.230.28", name, addr)
	}

	// 直连指定节点地址时优先该节点
	name, addr = pickTargetNode(nodes, "http://10.1.230.29:8500")
	if name != "mwc-02" || addr != "10.1.230.29" {
		t.Fatalf("got %s/%s, want mwc-02/10.1.230.29", name, addr)
	}

	// 空节点列表
	name, addr = pickTargetNode(nil, "10.1.230.8:8500")
	if name != "" || addr != "" {
		t.Fatalf("got %s/%s, want empty", name, addr)
	}
}

func TestOrderedTargetNodes(t *testing.T) {
	nodes := []*api.Node{
		{Node: "mwc-03", Address: "10.1.230.30"},
		{Node: "mwc-01", Address: "10.1.230.28"},
		{Node: "mwc-02", Address: "10.1.230.29"},
	}
	ordered := orderedTargetNodes(nodes, "10.1.230.8:8500")
	if len(ordered) != 3 || ordered[0].Node != "mwc-01" || ordered[1].Node != "mwc-02" || ordered[2].Node != "mwc-03" {
		t.Fatalf("unexpected order: %+v", ordered)
	}
	ordered = orderedTargetNodes(nodes, "10.1.230.30:8500")
	if len(ordered) != 3 || ordered[0].Node != "mwc-03" || ordered[1].Node != "mwc-01" {
		t.Fatalf("unexpected direct-node order: %+v", ordered)
	}
}
