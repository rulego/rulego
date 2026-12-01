package runlog

import (
	"sort"
	"strings"
	"sync"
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
// 实例键字符集不含 @，链 id 本身也不含 @（分隔符唯一），取最后一个 @ 分割。
func DebugSourceOf(chainId string) (source, instanceKey string) {
	if strings.HasPrefix(chainId, tryEnginePrefix) {
		return DebugSourceTry, ""
	}
	if i := strings.LastIndex(chainId, "@"); i > 0 && i < len(chainId)-1 {
		return DebugSourceInstance, chainId[i+1:]
	}
	return DebugSourceChain, ""
}

// DebugDataStore 基于内存的调试数据存储
// 每个节点保留固定条数，最旧的数据会被自动删除
type DebugDataStore struct {
	// chainData 规则链ID -> 节点调试数据
	chainData map[string]*nodeDebugData
	// maxSize 每个节点允许的最大数量
	maxSize int
	mu      sync.RWMutex
}

// NewDebugDataStore 创建调试数据存储
func NewDebugDataStore(maxSize int) *DebugDataStore {
	if maxSize <= 0 {
		maxSize = 60
	}
	return &DebugDataStore{
		chainData: make(map[string]*nodeDebugData),
		maxSize:   maxSize,
	}
}

// Add 添加调试数据（按 username+chainId 隔离，不同用户同名链互不可见）
func (s *DebugDataStore) Add(username, chainId, nodeId string, data map[string]interface{}) {
	key := debugKey(username, chainId)
	s.mu.Lock()
	nodes, ok := s.chainData[key]
	if !ok {
		nodes = newNodeDebugData(s.maxSize)
		s.chainData[key] = nodes
	}
	s.mu.Unlock()
	nodes.Add(nodeId, data)
}

// GetPage 获取指定节点的调试数据（分页）
func (s *DebugDataStore) GetPage(username, chainId, nodeId string, page, size int) map[string]interface{} {
	s.mu.RLock()
	nodes, ok := s.chainData[debugKey(username, chainId)]
	s.mu.RUnlock()
	if !ok {
		return emptyPage(page, size)
	}
	return nodes.GetPage(nodeId, page, size)
}

// Clear 清空指定规则链的调试数据
func (s *DebugDataStore) Clear(username, chainId string) {
	s.mu.Lock()
	delete(s.chainData, debugKey(username, chainId))
	s.mu.Unlock()
}

// instanceBucketIds 返回 base 链的实例日志桶（chainId 形如 base@键）中有数据的桶 id
func (s *DebugDataStore) instanceBucketIds(username, base string) []string {
	prefix := debugKey(username, base+"@")
	ids := make([]string, 0, 4)
	s.mu.RLock()
	for k := range s.chainData {
		if strings.HasPrefix(k, prefix) {
			ids = append(ids, k[len(prefix):])
		}
	}
	s.mu.RUnlock()
	sort.Strings(ids)
	return ids
}

// GetPageAggregated 聚合查询：基础链桶 + 全部实例桶（base@键）的节点日志合并，
// 按 ts 降序分页。filterSource/filterKey 非空时过滤（"all"/空=不过滤）。
// sources 为该节点全部数据的来源清单（不受筛选影响，供前端筛选项），label 优先
// 实例名（names 缺省回退键名）。filterKey 只在 filterSource=instance 时生效。
func (s *DebugDataStore) GetPageAggregated(username, base, nodeId string, page, size int, filterSource, filterKey string, names map[string]string) map[string]interface{} {
	buckets := append([]string{base}, s.instanceBucketIds(username, base)...)
	merged := make([]map[string]interface{}, 0, 16)
	sourceSeen := make(map[string]bool)
	sources := make([]map[string]string, 0, 4)
	for _, cid := range buckets {
		lookup := cid
		if cid != base {
			lookup = base + "@" + cid
		}
		s.mu.RLock()
		nodes, ok := s.chainData[debugKey(username, lookup)]
		s.mu.RUnlock()
		if !ok {
			continue
		}
		merged = append(merged, nodes.Items(nodeId)...)
		if cid != base {
			key := cid
			id := DebugSourceInstance + ":" + key
			if !sourceSeen[id] {
				sourceSeen[id] = true
				label := key
				if n, ok := names[key]; ok && n != "" {
					label = n
				}
				sources = append(sources, map[string]string{"source": DebugSourceInstance, "key": key, "label": label})
			}
		}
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

	sort.Slice(filtered, func(i, j int) bool {
		tsI, _ := filtered[i]["ts"].(int64)
		tsJ, _ := filtered[j]["ts"].(int64)
		return tsI > tsJ
	})

	total := len(filtered)
	if page <= 0 {
		page = 1
	}
	if size <= 0 {
		size = 20
	}
	start := (page - 1) * size
	items := []interface{}{}
	if start < total {
		end := start + size
		if end > total {
			end = total
		}
		for _, it := range filtered[start:end] {
			items = append(items, it)
		}
	}
	return map[string]interface{}{
		"page":    page,
		"size":    size,
		"total":   total,
		"items":   items,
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

// nodeDebugData 节点调试数据
type nodeDebugData struct {
	data    map[string]*fixedQueue
	maxSize int
	mu      sync.RWMutex
}

func newNodeDebugData(maxSize int) *nodeDebugData {
	return &nodeDebugData{
		data:    make(map[string]*fixedQueue),
		maxSize: maxSize,
	}
}

func (d *nodeDebugData) Add(nodeId string, item map[string]interface{}) {
	d.mu.Lock()
	q, ok := d.data[nodeId]
	if !ok {
		q = newFixedQueue(d.maxSize)
		d.data[nodeId] = q
	}
	d.mu.Unlock()
	q.Push(item)
}

// Items 返回节点队列的全部条目（副本切片，条目为共享 map），聚合查询用
func (d *nodeDebugData) Items(nodeId string) []map[string]interface{} {
	d.mu.RLock()
	q, ok := d.data[nodeId]
	d.mu.RUnlock()
	if !ok {
		return nil
	}
	return q.Items()
}

func (d *nodeDebugData) GetPage(nodeId string, page, size int) map[string]interface{} {
	d.mu.RLock()
	q, ok := d.data[nodeId]
	d.mu.RUnlock()
	if !ok {
		return emptyPage(page, size)
	}

	items := q.Items()
	// 按 ts 降序排序
	sort.Slice(items, func(i, j int) bool {
		tsI, _ := items[i]["ts"].(int64)
		tsJ, _ := items[j]["ts"].(int64)
		return tsI > tsJ
	})

	total := len(items)
	if page <= 0 {
		page = 1
	}
	if size <= 0 {
		size = 20
	}
	start := (page - 1) * size
	if start >= total {
		return map[string]interface{}{
			"page":  page,
			"size":  size,
			"total": total,
			"items": []interface{}{},
		}
	}
	end := start + size
	if end > total {
		end = total
	}

	return map[string]interface{}{
		"page":  page,
		"size":  size,
		"total": total,
		"items": items[start:end],
	}
}

// fixedQueue 固定大小的队列
type fixedQueue struct {
	items   []map[string]interface{}
	maxSize int
	mu      sync.RWMutex
}

func newFixedQueue(maxSize int) *fixedQueue {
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

func (q *fixedQueue) Len() int {
	q.mu.RLock()
	defer q.mu.RUnlock()
	return len(q.items)
}
