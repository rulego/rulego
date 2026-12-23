package runlog

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/rulego/rulego/api/types"
	"github.com/rulego/rulego/server/app"
	"github.com/rulego/rulego/server/config"
	"github.com/rulego/rulego/server/internal/runlogutil"
	"github.com/rulego/rulego/server/internal/store/filestore"
	"github.com/rulego/rulego/server/internal/store/nopstore"
	"github.com/rulego/rulego/server/model"
	"github.com/rulego/rulego/server/services"
	"github.com/rulego/rulego/server/store"
)

func TestRunlogModuleInterface(t *testing.T) {
	m := New()
	if m.Name() != "runlog" {
		t.Errorf("Name() = %q, want %q", m.Name(), "runlog")
	}
	if m.Priority() != 45 {
		t.Errorf("Priority() = %d, want 45", m.Priority())
	}
}

func TestRunlogModuleInitRegistersService(t *testing.T) {
	tmpDir := t.TempDir()
	m := New()
	container := app.NewContainer()
	cfg := config.Config{DataDir: tmpDir}
	container.Register("core.config", &cfg)
	logger := types.DefaultLogger()
	container.Register("core.logger", logger)
	provider := filestore.NewFileStoreProvider(cfg, nil)
	provider.SetRunLogStore(nopstore.NopRunLogStore{})
	container.Register("store.provider", store.StoreProvider(provider))

	ctx := &app.ModuleContext{Container: container, Config: &cfg, Logger: logger}
	if err := m.Init(ctx); err != nil {
		t.Fatal(err)
	}

	if _, ok := container.Get(services.KeyRunLogService); !ok {
		t.Error("module.runlog.service not registered")
	}
}

func TestRunlogModuleStartStop(t *testing.T) {
	m := New()
	if err := m.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := m.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestRunlogServiceImplListEmpty(t *testing.T) {
	cfg := &config.Config{}
	svc := &runLogServiceImpl{cfg: cfg, store: nopstore.NopRunLogStore{}}

	events, total, err := svc.List("admin", "", time.Time{}, time.Time{}, 20, 1)
	if err != nil {
		t.Fatal(err)
	}
	if total != 0 {
		t.Errorf("total = %d, want 0 for empty store", total)
	}
	if events != nil {
		t.Errorf("events should be nil for nop store")
	}
}

func TestRunlogServiceImplGetNonexistent(t *testing.T) {
	cfg := &config.Config{}
	svc := &runLogServiceImpl{cfg: cfg, store: nopstore.NopRunLogStore{}}

	_, err := svc.Get("admin", "nonexistent")
	// NopRunLogStore returns zero value, no error
	if err != nil {
		t.Logf("Get() on nonexistent returned error (acceptable): %v", err)
	}
}

func TestRunlogServiceImplDeleteNonexistent(t *testing.T) {
	cfg := &config.Config{}
	svc := &runLogServiceImpl{cfg: cfg, store: nopstore.NopRunLogStore{}}

	err := svc.Delete("admin", "nonexistent")
	if err != nil {
		t.Fatalf("NopRunLogStore.Delete should return nil, got: %v", err)
	}
}

// Compile-time interface check
var _ services.RunLogService = (*runLogServiceImpl)(nil)

// TestDebugDataStore_UserIsolation 不同用户同名链的调试数据互不可见。
func TestDebugDataStore_UserIsolation(t *testing.T) {
	s := newDebugDataService(newMemoryDebugStore(), 10)
	s.Add("alice", "chain-1", "n1", map[string]interface{}{"ts": int64(1), "user": "alice"})
	s.Add("bob", "chain-1", "n1", map[string]interface{}{"ts": int64(2), "user": "bob"})

	if got := s.GetPage("alice", "chain-1", "n1", 1, 20); got["total"].(int) != 1 {
		t.Errorf("alice total = %v, want 1", got["total"])
	}
	if got := s.GetPage("bob", "chain-1", "n1", 1, 20); got["total"].(int) != 1 {
		t.Errorf("bob total = %v, want 1", got["total"])
	}
	s.Clear("alice", "chain-1")
	if got := s.GetPage("alice", "chain-1", "n1", 1, 20); got["total"].(int) != 0 {
		t.Errorf("alice total after clear = %v, want 0", got["total"])
	}
	if got := s.GetPage("bob", "chain-1", "n1", 1, 20); got["total"].(int) != 1 {
		t.Errorf("bob total after alice clear = %v, want 1", got["total"])
	}
}

// TestLocalDebugBus_ConcurrentStop 并发分发与 stop+close 不应 panic。
func TestLocalDebugBus_ConcurrentStop(t *testing.T) {
	svc := newDebugDataService(newMemoryDebugStore(), 10)
	done := make(chan struct{})
	var wg sync.WaitGroup
	// 3 个发送者持续分发
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-done:
					return
				default:
					svc.Publish("alice", "chain-1", map[string]interface{}{"ts": int64(1)})
				}
			}
		}()
	}
	// 订阅/停订/关闭循环
	for i := 0; i < 50; i++ {
		ch := make(chan map[string]interface{}, 1)
		stop := svc.Subscribe("alice", "chain-1", func(data map[string]interface{}) {
			select {
			case ch <- data:
			default:
			}
		})
		stop()
		stop() // 幂等
		close(ch)
	}
	close(done)
	wg.Wait()
}

// TestLocalDebugBus_UserFilter 分发只投递给同用户同链的订阅者。
func TestLocalDebugBus_UserFilter(t *testing.T) {
	svc := newDebugDataService(newMemoryDebugStore(), 10)
	aliceCh := make(chan map[string]interface{}, 1)
	bobCh := make(chan map[string]interface{}, 1)
	stopAlice := svc.Subscribe("alice", "c", func(data map[string]interface{}) { aliceCh <- data })
	stopBob := svc.Subscribe("bob", "c", func(data map[string]interface{}) { bobCh <- data })
	defer stopAlice()
	defer stopBob()

	svc.Publish("alice", "c", map[string]interface{}{"ts": int64(1)})
	select {
	case <-aliceCh:
	default:
		t.Error("alice client should receive")
	}
	select {
	case <-bobCh:
		t.Error("bob client should not receive alice data")
	default:
	}
}

// recordingDebugStore 记录服务传下来的原语调用，验证 maxSize 透传与聚合走 Buckets。
type recordingDebugStore struct {
	maxSizes []int
	buckets  []string
	items    map[string][]map[string]interface{}
}

func (r *recordingDebugStore) Add(_, _, _ string, _ map[string]interface{}, maxSize int) {
	r.maxSizes = append(r.maxSizes, maxSize)
}

func (r *recordingDebugStore) Buckets(_, base string) []string {
	r.buckets = append(r.buckets, base)
	return []string{base, base + "@g1"}
}

func (r *recordingDebugStore) Items(_, chainId, _ string) []map[string]interface{} {
	return r.items[chainId]
}

func (r *recordingDebugStore) Clear(_, _ string) {}

// recordingDebugBus 同时接管实时分发，记录 Publish 与 Subscribe。
type recordingDebugBus struct {
	recordingDebugStore
	published  []string
	subscribed []string
}

func (r *recordingDebugBus) Publish(_, chainId string, _ map[string]interface{}) {
	r.published = append(r.published, chainId)
}

func (r *recordingDebugBus) Subscribe(_, chainId string, _ func(map[string]interface{})) func() {
	r.subscribed = append(r.subscribed, chainId)
	return func() {}
}

// TestDebugDataService_Passthrough 服务只做查询语义：maxSize 透传给后端，聚合按后端的桶取数。
func TestDebugDataService_Passthrough(t *testing.T) {
	backend := &recordingDebugStore{items: map[string][]map[string]interface{}{
		"base":    {{"ts": int64(100)}},
		"base@g1": {{"ts": int64(200)}},
	}}
	svc := newDebugDataService(backend, 7)
	svc.Add("u1", "base", "n1", map[string]interface{}{"ts": int64(100)})
	if len(backend.maxSizes) != 1 || backend.maxSizes[0] != 7 {
		t.Fatalf("Add 应把 maxSize=7 传给后端, got %v", backend.maxSizes)
	}
	agg := svc.GetPageAggregated("u1", "base", "n1", 1, 20, "", "", nil)
	if agg["total"] != 2 || len(backend.buckets) != 1 {
		t.Fatalf("聚合应按后端 Buckets 合并 2 条, total=%v buckets=%v", agg["total"], backend.buckets)
	}
	if items := agg["items"].([]interface{}); items[0].(map[string]interface{})["ts"] != int64(200) {
		t.Errorf("聚合首条应为最新 ts=200, got %v", items[0])
	}
}

// TestDebugDataService_BackendBusTakesOver 后端实现了 DebugDataBus 时，实时分发归它。
func TestDebugDataService_BackendBusTakesOver(t *testing.T) {
	backend := &recordingDebugBus{}
	svc := newDebugDataService(backend, 7)
	svc.Publish("u1", "c1", nil)
	stop := svc.Subscribe("u1", "c2", func(map[string]interface{}) {})
	stop()
	if len(backend.published) != 1 || backend.published[0] != "c1" {
		t.Errorf("Publish 应转给后端总线, got %v", backend.published)
	}
	if len(backend.subscribed) != 1 || backend.subscribed[0] != "c2" {
		t.Errorf("Subscribe 应转给后端总线, got %v", backend.subscribed)
	}
}

// debugProviderStub 让宿主 StoreProvider 带上可选的调试存储扩展。
type debugProviderStub struct {
	store.StoreProvider
	debug store.DebugDataStore
	err   error
}

func (p debugProviderStub) GetDebugDataStore() (store.DebugDataStore, error) {
	return p.debug, p.err
}

// TestRunlogModuleInit_InjectedDebugStore 宿主注入的调试存储生效；返回错误或 nil 时回退内存。
func TestRunlogModuleInit_InjectedDebugStore(t *testing.T) {
	old := DefaultDebugDataStore
	t.Cleanup(func() { DefaultDebugDataStore = old })

	newCtx := func(provider store.StoreProvider) *app.ModuleContext {
		tmpDir := t.TempDir()
		cfg := config.Config{DataDir: tmpDir}
		container := app.NewContainer()
		container.Register("core.config", &cfg)
		logger := types.DefaultLogger()
		container.Register("core.logger", logger)
		container.Register("store.provider", provider)
		return &app.ModuleContext{Container: container, Config: &cfg, Logger: logger}
	}
	fileProvider := func() store.StoreProvider {
		cfg := config.Config{}
		p := filestore.NewFileStoreProvider(cfg, nil)
		p.SetRunLogStore(nopstore.NopRunLogStore{})
		return p
	}

	backend := &recordingDebugStore{}
	if err := New().Init(newCtx(debugProviderStub{StoreProvider: fileProvider(), debug: backend})); err != nil {
		t.Fatal(err)
	}
	DefaultDebugDataStore.Add("u1", "c1", "n1", nil)
	if len(backend.maxSizes) != 1 {
		t.Fatalf("注入的调试存储应收到 Add, got %v", backend.maxSizes)
	}

	// 返回错误：回退进程内存，功能不缺
	if err := New().Init(newCtx(debugProviderStub{StoreProvider: fileProvider(), debug: backend, err: errors.New("boom")})); err != nil {
		t.Fatal(err)
	}
	DefaultDebugDataStore.Add("u1", "c1", "n1", map[string]interface{}{"ts": int64(1)})
	if got := DefaultDebugDataStore.GetPage("u1", "c1", "n1", 1, 20); got["total"] != 1 {
		t.Fatalf("注入失败时应回退内存, total = %v", got["total"])
	}
	if len(backend.maxSizes) != 1 {
		t.Errorf("注入失败后不应再写宿主后端, got %v", backend.maxSizes)
	}
}

// capturingRunLogStore 捕获 Save 的 Event 供断言
type capturingRunLogStore struct {
	events []model.Event
}

func (s *capturingRunLogStore) Save(username string, event model.Event) error {
	s.events = append(s.events, event)
	return nil
}
func (s *capturingRunLogStore) List(username, chainId string, startTime, endTime time.Time, size, page int) ([]model.Event, int, error) {
	return nil, 0, nil
}
func (s *capturingRunLogStore) Get(username, logId string) (model.Event, error) {
	return model.Event{}, nil
}
func (s *capturingRunLogStore) Delete(username, logId string) error            { return nil }
func (s *capturingRunLogStore) DeleteByChainId(username, chainId string) error { return nil }

// TestSaveRunLog_InstanceAttribution 实例运行（链id@键）落库归档到基础链 id 并带
// InstanceKey，链自身运行不受影响——列表按 链id: 前缀查询，不拆键则实例执行
// 对运行记录列表永远不可见
func TestSaveRunLog_InstanceAttribution(t *testing.T) {
	fake := &capturingRunLogStore{}
	svc := &runLogServiceImpl{cfg: &config.Config{}, store: fake}

	save := func(id string) {
		snapshot := types.RuleChainRunSnapshot{}
		snapshot.RuleChain.RuleChain.ID = id
		snapshot.StartTs = time.Now().UnixMilli()
		snapshot.EndTs = snapshot.StartTs + 10
		if err := svc.SaveRunLog("admin", nil, snapshot, runlogutil.LevelSummary, "manual"); err != nil {
			t.Fatal(err)
		}
	}
	save("thing_chain@night")
	save("thing_chain")

	if len(fake.events) != 2 {
		t.Fatalf("saved %d events, want 2", len(fake.events))
	}
	inst, plain := fake.events[0], fake.events[1]
	if inst.ChainId != "thing_chain" || inst.InstanceKey != "night" {
		t.Errorf("instance event chainId=%q instanceKey=%q, want chainId=thing_chain instanceKey=night", inst.ChainId, inst.InstanceKey)
	}
	if plain.ChainId != "thing_chain" || plain.InstanceKey != "" {
		t.Errorf("plain event chainId=%q instanceKey=%q, want chainId=thing_chain empty instanceKey", plain.ChainId, plain.InstanceKey)
	}
}

// 历史含 @ 的链 id：isChain 能识别时不拆成实例，且判定结果缓存避免重复查存储
func TestSaveRunLog_LegacyChainIdWithAt(t *testing.T) {
	fake := &capturingRunLogStore{}
	checks := 0
	svc := &runLogServiceImpl{
		cfg:   &config.Config{},
		store: fake,
		isChain: func(_, id string) bool {
			checks++
			return id == "legacy@chain"
		},
	}
	save := func(id string) {
		snapshot := types.RuleChainRunSnapshot{}
		snapshot.RuleChain.RuleChain.ID = id
		snapshot.StartTs = time.Now().UnixMilli()
		snapshot.EndTs = snapshot.StartTs + 10
		if err := svc.SaveRunLog("admin", nil, snapshot, runlogutil.LevelSummary, "manual"); err != nil {
			t.Fatal(err)
		}
	}
	save("legacy@chain")
	save("legacy@chain")
	save("base@instance")
	save("base@instance")
	if len(fake.events) != 4 {
		t.Fatalf("saved %d events, want 4", len(fake.events))
	}
	if checks != 2 {
		t.Errorf("isChain called %d times, want 2 (cached per id)", checks)
	}
	legacy, inst := fake.events[0], fake.events[2]
	if legacy.ChainId != "legacy@chain" || legacy.InstanceKey != "" {
		t.Errorf("legacy chain event chainId=%q instanceKey=%q, want unsplit", legacy.ChainId, legacy.InstanceKey)
	}
	if inst.ChainId != "base" || inst.InstanceKey != "instance" {
		t.Errorf("instance event chainId=%q instanceKey=%q, want base/instance", inst.ChainId, inst.InstanceKey)
	}
}
