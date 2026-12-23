package runlog

import (
	"fmt"
	"reflect"
	"sync"
	"testing"
)

func TestMemoryDebugStore(t *testing.T) {
	s := newMemoryDebugStore()
	add := func(chainId, nodeId string, ts int64) {
		s.Add("u1", chainId, nodeId, map[string]interface{}{"ts": ts}, 2)
	}
	// 每节点只留最近 2 条
	add("base", "n1", 1)
	add("base", "n1", 2)
	add("base", "n1", 3)
	if items := s.Items("u1", "base", "n1"); len(items) != 2 || items[0]["ts"] != int64(2) {
		t.Fatalf("超出上限应丢最旧, got %v", items)
	}
	// 桶清单：基础桶在前，实例桶按名称排序
	add("base@g2", "n1", 4)
	add("base@g1", "n1", 5)
	want := []string{"base", "base@g1", "base@g2"}
	if got := s.Buckets("u1", "base"); !reflect.DeepEqual(got, want) {
		t.Fatalf("buckets = %v, want %v", got, want)
	}
	// 跨用户、未写入的节点都取不到
	if s.Items("u2", "base", "n1") != nil {
		t.Error("跨用户不应取到数据")
	}
	if s.Items("u1", "base", "missing") != nil {
		t.Error("未写入的节点应返回 nil")
	}
	// 清基础桶不影响实例桶
	s.Clear("u1", "base")
	if got := s.Buckets("u1", "base"); !reflect.DeepEqual(got, want[1:]) {
		t.Fatalf("clear base buckets = %v, want %v", got, want[1:])
	}
}

// 写、读、清同时落在同一组键上，且是多节点链：每个节点首次写入都往节点表插一行，
// 读方此刻正在同一张表上取别的节点。节点表的访问必须在锁内，
// 漏锁时运行时对并发读写 map 直接 fatal，不依赖 -race 也能拦住
func TestMemoryDebugStore_ConcurrentAccess(t *testing.T) {
	svc := newDebugDataService(newMemoryDebugStore(), 8)
	chains := []string{"base", "base@g1"}
	node := func(i int) string { return fmt.Sprintf("n%d", i%64) }
	var wg sync.WaitGroup
	for _, chainId := range chains {
		for w := 0; w < 4; w++ {
			wg.Add(1)
			go func(chainId string) {
				defer wg.Done()
				for i := 0; i < 2000; i++ {
					svc.Add("u1", chainId, node(i), map[string]interface{}{"ts": int64(i)})
				}
			}(chainId)
			wg.Add(1)
			go func(chainId string) {
				defer wg.Done()
				for i := 0; i < 2000; i++ {
					if svc.GetPage("u1", chainId, node(i), 1, 4)["total"] == nil {
						t.Error("并发读应始终返回完整分页")
						return
					}
					svc.GetPageAggregated("u1", "base", node(i), 1, 4, "", "", nil)
				}
			}(chainId)
		}
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 400; i++ {
			svc.Clear("u1", chains[i%2])
		}
	}()
	wg.Wait()
}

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
	backend := newMemoryDebugStore()
	s := newDebugDataService(backend, 60)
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
	t.Logf("buckets=%v", backend.Buckets("u1", "base"))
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
