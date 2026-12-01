package runlog

import (
	"testing"
)

func TestDebugSourceOf(t *testing.T) {
	cases := []struct {
		chainId string
		source  string
		key     string
	}{
		{"thing_multi_inst_test@g1", DebugSourceInstance, "g1"},
		{"try-1733000000000", DebugSourceTry, ""},
		{"plain_chain", DebugSourceChain, ""},
		{"a@b@c", DebugSourceInstance, "c"},
		{"@lonely", DebugSourceChain, ""},
	}
	for _, c := range cases {
		source, key := DebugSourceOf(c.chainId)
		if source != c.source || key != c.key {
			t.Errorf("DebugSourceOf(%q) = (%q,%q), want (%q,%q)", c.chainId, source, key, c.source, c.key)
		}
	}
}

func TestGetPageAggregated(t *testing.T) {
	s := NewDebugDataStore(60)
	entry := func(ts int64, source, instanceKey string) map[string]interface{} {
		return map[string]interface{}{"nodeId": "n1", "ts": ts, "source": source, "instanceKey": instanceKey}
	}
	// 基础桶：本链一条 + 试跑一条；实例桶：g1 一条、g2 一条
	s.Add("u1", "base", "n1", entry(100, DebugSourceChain, ""))
	s.Add("u1", "base", "n1", entry(300, DebugSourceTry, ""))
	s.Add("u1", "base@g1", "n1", entry(200, DebugSourceInstance, "g1"))
	s.Add("u1", "base@g2", "n1", entry(150, DebugSourceInstance, "g2"))
	names := map[string]string{"g1": "机组1-4"}

	// 旧行为：不带 scope 只查基础桶
	old := s.GetPage("u1", "base", "n1", 1, 20)
	if old["total"] != 2 {
		t.Fatalf("旧行为基础桶 total = %v, want 2", old["total"])
	}

	// 聚合：合并 4 条按 ts 降序；来源清单含两个实例与试跑，label 优先实例名
	t.Logf("buckets=%v", s.instanceBucketIds("u1", "base"))
	agg := s.GetPageAggregated("u1", "base", "n1", 1, 20, "", "", names)
	if agg["total"] != 4 {
		t.Fatalf("聚合 total = %v, want 4", agg["total"])
	}
	items := agg["items"].([]interface{})
	if items[0].(map[string]interface{})["ts"] != int64(300) {
		t.Errorf("聚合首条应为最新 ts=300, got %v", items[0].(map[string]interface{})["ts"])
	}
	sources := agg["sources"].([]map[string]string)
	if len(sources) != 3 {
		t.Fatalf("来源清单 = %d 项, want 3（g1/g2/试跑）", len(sources))
	}
	if sources[0]["label"] != "机组1-4" {
		t.Errorf("g1 来源 label 应回退实例名, got %q", sources[0]["label"])
	}

	// 过滤：仅实例 g1；仅试跑；组合过滤键不生效于非 instance 来源
	if r := s.GetPageAggregated("u1", "base", "n1", 1, 20, DebugSourceInstance, "g1", names); r["total"] != 1 {
		t.Errorf("过滤 g1 total = %v, want 1", r["total"])
	}
	if r := s.GetPageAggregated("u1", "base", "n1", 1, 20, DebugSourceTry, "", names); r["total"] != 1 {
		t.Errorf("过滤试跑 total = %v, want 1", r["total"])
	}
	if r := s.GetPageAggregated("u1", "base", "n1", 1, 20, DebugSourceChain, "g1", names); r["total"] != 1 {
		t.Errorf("chain 来源不受 instanceKey 影响, total = %v, want 1", r["total"])
	}

	// 分页：size=2 第二页应为剩下两条（ts 降序 150、100）
	p2 := s.GetPageAggregated("u1", "base", "n1", 2, 2, "", "", names)
	items2 := p2["items"].([]interface{})
	if p2["total"] != 4 || len(items2) != 2 || items2[0].(map[string]interface{})["ts"] != int64(150) {
		t.Errorf("第二页分页不符: total=%v len=%d", p2["total"], len(items2))
	}

	// 用户隔离：其他用户聚合为空
	if r := s.GetPageAggregated("u2", "base", "n1", 1, 20, "", "", names); r["total"] != 0 {
		t.Errorf("跨用户应查不到, total = %v", r["total"])
	}
}
