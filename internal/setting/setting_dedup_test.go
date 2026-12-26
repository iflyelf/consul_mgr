package setting

import (
	"reflect"
	"testing"

	"github.com/iflyelf/consul_mgr/internal/config"
)

func TestDedupSettingsRegistry(t *testing.T) {
	items := make(map[string]Item)
	for _, it := range Registry {
		items[it.Key] = it
	}
	c := &config.Config{}
	c.Dedup.IntervalSeconds = 60

	set := func(key, val string) {
		it, ok := items[key]
		if !ok {
			t.Fatalf("registry missing key %s", key)
		}
		it.Set(c, val)
	}
	get := func(key string) string {
		it, ok := items[key]
		if !ok {
			t.Fatalf("registry missing key %s", key)
		}
		return it.Get(c)
	}

	set("dedup.enabled", "true")
	set("dedup.interval_seconds", "120")
	set("dedup.run_on_start", "true")
	set("dedup.dry_run", "true")
	set("dedup.exclude_services", "consul, node_exporter")

	if !c.Dedup.Enabled || c.Dedup.IntervalSeconds != 120 || !c.Dedup.RunOnStart || !c.Dedup.DryRun {
		t.Fatalf("unexpected dedup config: %+v", c.Dedup)
	}
	if !reflect.DeepEqual(c.Dedup.ExcludeServices, []string{"consul", "node_exporter"}) {
		t.Fatalf("unexpected exclude services: %v", c.Dedup.ExcludeServices)
	}
	if get("dedup.enabled") != "true" || get("dedup.interval_seconds") != "120" ||
		get("dedup.exclude_services") != "consul,node_exporter" {
		t.Fatalf("unexpected Get values")
	}

	// 非法周期值不覆盖原值
	set("dedup.interval_seconds", "0")
	if c.Dedup.IntervalSeconds != 120 {
		t.Fatalf("invalid interval should be ignored, got %d", c.Dedup.IntervalSeconds)
	}
}
