package runlog

import (
	"sort"
	"strings"
	"sync"

	"github.com/rulego/rulego/server/store"
)

// 调试条目来源：instance=实例运行（引擎 id=链id@键），try=临时试跑（一次性引擎
// id=try-纳秒，回写基础链桶），chain=本链/子链手动调试（缺省，历史数据无此字段）
const (
	DebugSourceInstance = "instance"
	DebugSourceTry      = "try"
	DebugSourceChain    = "chain"
	tryEnginePrefix     = "try-"
)

// DebugSourceOf 按调试事件携带的链 id 判定来源与实例键。
// 取最后一个 @ 分割；调用方需确认存储中不存在同名链（历史链 id 可含 @）。
func DebugSourceOf(chainId string) (source, instanceKey string) {
	if strings.HasPrefix(chainId, tryEnginePrefix) {
		return DebugSourceTry, ""
	}
	if i := strings.LastIndex(chainId, "@"); i > 0 && i < len(chainId)-1 {
		return DebugSourceInstance, chainId[i+1:]
	}
	return DebugSourceChain, ""
}

// DebugDataService 调试数据服务：在 store.DebugDataStore 之上做排序、分页、聚合，
// 实时事件经 store.DebugDataBus 分发。DefaultDebugDataStore 即本类型。
type DebugDataService struct {
	backend store.DebugDataStore
	bus     store.DebugDataBus
	maxSize int
}

// newDebugDataService backend 未实现 store.DebugDataBus 时，实时推送只在进程内生效。
func newDebugDataService(backend store.DebugDataStore, maxSize int) *DebugDataService {
	if maxSize <= 0 {
		maxSize = 60
	}
	bus, ok := backend.(store.DebugDataBus)
	if !ok {
		bus = newLocalDebugBus()
	}
	return &DebugDataService{backend: backend, bus: bus, maxSize: maxSize}
}

// Add 存一条调试事件（按 username+chainId 隔离，不同用户同名链互不可见）
func (s *DebugDataService) Add(username, chainId, nodeId string, data map[string]interface{}) {
	s.backend.Add(username, chainId, nodeId, data, s.maxSize)
}

// Publish 向 WebSocket 客户端分发调试事件
func (s *DebugDataService) Publish(username, chainId string, data map[string]interface{}) {
	s.bus.Publish(username, chainId, data)
}

// Subscribe 订阅一条链的实时调试事件，语义见 store.DebugDataBus
func (s *DebugDataService) Subscribe(username, chainId string, fn func(data map[string]interface{})) func() {
	return s.bus.Subscribe(username, chainId, fn)
}

// Clear 清空指定规则链的调试数据
func (s *DebugDataService) Clear(username, chainId string) {
	s.backend.Clear(username, chainId)
}

// GetPage 获取指定节点的调试数据（ts 降序分页）
func (s *DebugDataService) GetPage(username, chainId, nodeId string, page, size int) map[string]interface{} {
	// 后端可能直接返回内部切片，排序前拷一份
	items := append([]map[string]interface{}(nil), s.backend.Items(username, chainId, nodeId)...)
	if len(items) == 0 {
		return emptyPage(page, size)
	}
	page, size = normalizePage(page, size)
	sortByTsDesc(items)
	return map[string]interface{}{
		"page":  page,
		"size":  size,
		"total": len(items),
		"items": pageItems(items, page, size),
	}
}

// GetPageAggregated 聚合查询：基础链桶 + 全部实例桶（base@键）的节点日志合并，
// 按 ts 降序分页。filterSource/filterKey 非空时过滤（"all"/空=不过滤）。
// sources 为实例来源清单（实例桶有任意节点的数据即列入，不受筛选影响，供前端
// 筛选项），label 优先实例名（names 缺省回退键名）。filterKey 只在
// filterSource=instance 时生效。
func (s *DebugDataService) GetPageAggregated(username, base, nodeId string, page, size int, filterSource, filterKey string, names map[string]string) map[string]interface{} {
	merged := make([]map[string]interface{}, 0, 16)
	sources := make([]map[string]string, 0, 4)
	for _, bucket := range s.backend.Buckets(username, base) {
		merged = append(merged, s.backend.Items(username, bucket, nodeId)...)
		if bucket == base {
			continue
		}
		key := strings.TrimPrefix(bucket, base+"@")
		label := key
		if n, ok := names[key]; ok && n != "" {
			label = n
		}
		sources = append(sources, map[string]string{"source": DebugSourceInstance, "key": key, "label": label})
	}
	hasTry := false
	for _, it := range merged {
		if it["source"] == DebugSourceTry {
			hasTry = true
			break
		}
	}
	if hasTry {
		sources = append(sources, map[string]string{"source": DebugSourceTry, "key": "", "label": "试跑"})
	}

	filtered := make([]map[string]interface{}, 0, len(merged))
	for _, it := range merged {
		src, _ := it["source"].(string)
		if src == "" {
			src = DebugSourceChain
		}
		if filterSource != "" && filterSource != "all" && filterSource != src {
			continue
		}
		if filterSource == DebugSourceInstance && filterKey != "" && it["instanceKey"] != filterKey {
			continue
		}
		filtered = append(filtered, it)
	}

	sortByTsDesc(filtered)
	page, size = normalizePage(page, size)
	return map[string]interface{}{
		"page":    page,
		"size":    size,
		"total":   len(filtered),
		"items":   pageItems(filtered, page, size),
		"sources": sources,
	}
}

func emptyPage(page, size int) map[string]interface{} {
	return map[string]interface{}{
		"page":  page,
		"size":  size,
		"total": 0,
		"items": []interface{}{},
	}
}

func normalizePage(page, size int) (int, int) {
	if page <= 0 {
		page = 1
	}
	if size <= 0 {
		size = 20
	}
	return page, size
}

// sortByTsDesc 按 ts 降序，ts 相同保持存储顺序
func sortByTsDesc(items []map[string]interface{}) {
	sort.SliceStable(items, func(i, j int) bool {
		tsI, _ := items[i]["ts"].(int64)
		tsJ, _ := items[j]["ts"].(int64)
		return tsI > tsJ
	})
}

func pageItems(items []map[string]interface{}, page, size int) []interface{} {
	start := (page - 1) * size
	if start >= len(items) {
		return []interface{}{}
	}
	end := start + size
	if end > len(items) {
		end = len(items)
	}
	result := make([]interface{}, 0, end-start)
	for _, it := range items[start:end] {
		result = append(result, it)
	}
	return result
}

// memoryDebugStore 进程内桶式存储：username+chainId 桶 -> nodeId 定长队列
type memoryDebugStore struct {
	buckets map[string]map[string]*fixedQueue
	mu      sync.RWMutex
}

var (
	_ store.DebugDataStore = (*memoryDebugStore)(nil)
	_ store.DebugDataBus   = (*localDebugBus)(nil)
)

func newMemoryDebugStore() *memoryDebugStore {
	return &memoryDebugStore{buckets: make(map[string]map[string]*fixedQueue)}
}

func (s *memoryDebugStore) Add(username, chainId, nodeId string, data map[string]interface{}, maxSize int) {
	key := debugKey(username, chainId)
	s.mu.Lock()
	nodes, ok := s.buckets[key]
	if !ok {
		nodes = make(map[string]*fixedQueue)
		s.buckets[key] = nodes
	}
	q, ok := nodes[nodeId]
	if !ok {
		q = newFixedQueue(maxSize)
		nodes[nodeId] = q
	}
	s.mu.Unlock()
	q.Push(data)
}

// Buckets 基础桶在前，实例桶按 base@ 前缀扫桶名后按名称排序
func (s *memoryDebugStore) Buckets(username, base string) []string {
	prefix := debugKey(username, base+"@")
	var instances []string
	s.mu.RLock()
	_, hasBase := s.buckets[debugKey(username, base)]
	for k := range s.buckets {
		if strings.HasPrefix(k, prefix) {
			instances = append(instances, k[len(prefix):])
		}
	}
	s.mu.RUnlock()
	sort.Strings(instances)

	buckets := make([]string, 0, len(instances)+1)
	if hasBase {
		buckets = append(buckets, base)
	}
	for _, id := range instances {
		buckets = append(buckets, base+"@"+id)
	}
	return buckets
}

func (s *memoryDebugStore) Items(username, chainId, nodeId string) []map[string]interface{} {
	// 内层 map 的读取必须在读锁内：Add 会在写锁里往里插新节点，锁外读是并发 map 读写
	s.mu.RLock()
	var q *fixedQueue
	if nodes, ok := s.buckets[debugKey(username, chainId)]; ok {
		q = nodes[nodeId]
	}
	s.mu.RUnlock()
	if q == nil {
		return nil
	}
	return q.Items()
}

func (s *memoryDebugStore) Clear(username, chainId string) {
	s.mu.Lock()
	delete(s.buckets, debugKey(username, chainId))
	s.mu.Unlock()
}

// fixedQueue 固定大小的队列
type fixedQueue struct {
	items   []map[string]interface{}
	maxSize int
	mu      sync.RWMutex
}

func newFixedQueue(maxSize int) *fixedQueue {
	if maxSize <= 0 {
		maxSize = 60
	}
	return &fixedQueue{
		items:   make([]map[string]interface{}, 0, maxSize),
		maxSize: maxSize,
	}
}

func (q *fixedQueue) Push(item map[string]interface{}) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.items) == q.maxSize {
		q.items = q.items[1:]
	}
	q.items = append(q.items, item)
}

func (q *fixedQueue) Items() []map[string]interface{} {
	q.mu.RLock()
	defer q.mu.RUnlock()
	result := make([]map[string]interface{}, len(q.items))
	copy(result, q.items)
	return result
}
