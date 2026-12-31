package cache

import (
	"errors"
	"fmt"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/rulego/rulego/api/types"
)

func atomicTestCache(t *testing.T, capacity int) *MemoryCache {
	t.Helper()
	c := NewMemoryCacheWithCap(time.Minute, capacity)
	t.Cleanup(c.StopGC)
	return c
}
func atomicTestApply(t *testing.T, c *MemoryCache, expected map[string]interface{}, missing []string, updates map[string]interface{}, deletes []string, ttl string) {
	t.Helper()
	ok, err := c.CompareAndMutate(expected, missing, updates, deletes, ttl)
	if err != nil || !ok {
		t.Fatalf("atomic apply failed: %t %v", ok, err)
	}
}
func TestAtomicCacheGroupAndConflict(t *testing.T) {
	c := atomicTestCache(t, 0)
	atomicTestApply(t, c, nil, []string{"latest", "alias"}, map[string]interface{}{"latest": "A", "alias": "A", "old": "stale"}, nil, "")
	atomicTestApply(t, c, map[string]interface{}{"latest": "A", "alias": "A"}, nil, map[string]interface{}{"latest": "B", "alias": "B"}, []string{"old"}, "0")
	before := c.GetByPrefix("")
	for _, expected := range []map[string]interface{}{
		{"latest": "A", "alias": "B"}, {"latest": "B", "alias": "A"}, {"missing": nil},
	} {
		ok, err := c.CompareAndMutate(expected, nil, map[string]interface{}{"alias": "old-overwrite", "new": "new"}, []string{"latest"}, "1m")
		if err != nil || ok || !reflect.DeepEqual(before, c.GetByPrefix("")) {
			t.Fatal("conflict partially changed group")
		}
	}
}

func TestAtomicCacheEmptyCapabilityProbe(t *testing.T) {
	c := atomicTestCache(t, 3)
	_ = c.Set("keep", "unchanged", "")
	c.mu.Lock()
	c.items["expired"] = item{value: "expired", expiration: time.Now().Add(-time.Second).UnixNano()}
	before := make(map[string]item, len(c.items))
	for key, value := range c.items {
		before[key] = value
	}
	c.mu.Unlock()
	ok, err := c.CompareAndMutate(map[string]interface{}{}, []string{}, map[string]interface{}{}, []string{}, "1ms")
	c.mu.RLock()
	unchanged := reflect.DeepEqual(before, c.items)
	gcStarted := c.ticker != nil
	c.mu.RUnlock()
	if !ok || err != nil || !unchanged || gcStarted {
		t.Fatal("empty capability probe mutated cache or started GC")
	}
}

func TestAtomicCacheMissingNilExpiredAndExactValues(t *testing.T) {
	c := atomicTestCache(t, 0)
	atomicTestApply(t, c, nil, nil, map[string]interface{}{"nil": nil, "number": int64(1), "mutable": map[string]string{"k": "v"}}, nil, "")
	if ok, err := c.CompareAndMutate(nil, []string{"nil"}, map[string]interface{}{"bad": true}, nil, ""); ok || err != nil {
		t.Fatal("stored nil treated as missing")
	}
	atomicTestApply(t, c, map[string]interface{}{"nil": nil}, []string{"absent"}, map[string]interface{}{"matched": true}, nil, "")
	if ok, err := c.CompareAndMutate(map[string]interface{}{"number": float64(1)}, nil, nil, []string{"matched"}, ""); ok || err != nil {
		t.Fatal("numeric types were coerced instead of exact")
	}
	if ok, err := c.CompareAndMutate(map[string]interface{}{"mutable": "value"}, nil, nil, []string{"matched"}, ""); ok || err != nil {
		t.Fatal("mutable stored object matched scalar")
	}
	c.mu.Lock()
	c.items["expired"] = item{value: "A", expiration: time.Now().Add(-time.Second).UnixNano()}
	c.mu.Unlock()
	if ok, err := c.CompareAndMutate(map[string]interface{}{"expired": "A"}, nil, nil, []string{"matched"}, ""); ok || err != nil {
		t.Fatal("expired value matched")
	}
	atomicTestApply(t, c, nil, []string{"expired"}, map[string]interface{}{"expired": "B"}, nil, "")
	if v, err := c.Get("expired"); err != nil || v != "B" {
		t.Fatal("expired key did not permit regeneration")
	}
}

func TestAtomicCacheInputAndTTLNoPartialWrites(t *testing.T) {
	c := atomicTestCache(t, 0)
	_ = c.Set("keep", "original", "")
	for _, tc := range []struct {
		expected map[string]interface{}
		missing  []string
		updates  map[string]interface{}
		deletes  []string
		ttl      string
	}{
		{updates: map[string]interface{}{"new": 1}, deletes: []string{"keep"}, ttl: "invalid"},
		{expected: map[string]interface{}{"keep": map[string]string{"k": "v"}}, updates: map[string]interface{}{"new": 1}},
		{expected: map[string]interface{}{"keep": "original"}, missing: []string{"keep"}},
		{missing: []string{"absent", "absent"}, updates: map[string]interface{}{"new": 1}},
		{updates: map[string]interface{}{"keep": 1}, deletes: []string{"keep"}},
		{deletes: []string{"keep", "keep"}},
		{updates: map[string]interface{}{"": 1}, deletes: []string{"keep"}},
		{expected: map[string]interface{}{"": nil}, deletes: []string{"keep"}},
		{missing: []string{""}, deletes: []string{"keep"}},
		{deletes: []string{""}},
	} {
		before := c.GetByPrefix("")
		ok, err := c.CompareAndMutate(tc.expected, tc.missing, tc.updates, tc.deletes, tc.ttl)
		if ok || err == nil || !reflect.DeepEqual(before, c.GetByPrefix("")) {
			t.Fatal("invalid input partially changed cache")
		}
	}
	for _, ttl := range []string{"", "0", "-1s"} {
		atomicTestApply(t, c, nil, nil, map[string]interface{}{"ttl": "forever"}, nil, ttl)
		c.mu.RLock()
		expiration := c.items["ttl"].expiration
		c.mu.RUnlock()
		if expiration != 0 {
			t.Fatal("nonpositive TTL changed Set semantics")
		}
	}
	atomicTestApply(t, c, nil, nil, map[string]interface{}{"first": "ttl", "second": "ttl"}, nil, "25ms")
	c.mu.RLock()
	first, second := c.items["first"], c.items["second"]
	gcStarted := c.ticker != nil
	c.mu.RUnlock()
	if first.expiration == 0 || first.expiration != second.expiration || !gcStarted {
		t.Fatal("group TTL or existing GC lifecycle changed")
	}
	time.Sleep(35 * time.Millisecond)
	if _, err := c.Get("first"); !errors.Is(err, types.ErrCacheMiss) {
		t.Fatal("atomic TTL did not expire")
	}
}

func TestAtomicCacheCapacityProtectsGroup(t *testing.T) {
	c := atomicTestCache(t, 2)
	_ = c.Set("old-a", "a", "")
	_ = c.Set("old-b", "b", "")
	before := c.GetByPrefix("")
	ok, err := c.CompareAndMutate(nil, nil, map[string]interface{}{"a": 1, "b": 2, "c": 3}, []string{"old-a"}, "")
	if ok || err == nil || !reflect.DeepEqual(before, c.GetByPrefix("")) {
		t.Fatal("impossible capacity batch partially mutated cache")
	}
	atomicTestApply(t, c, nil, nil, map[string]interface{}{"latest": "B", "alias": "B"}, nil, "")
	if !reflect.DeepEqual(c.GetByPrefix(""), map[string]interface{}{"latest": "B", "alias": "B"}) {
		t.Fatal("capacity eviction discarded inserted group keys")
	}
	atomicTestApply(t, c, map[string]interface{}{"latest": "B", "alias": "B"}, nil, map[string]interface{}{"new-latest": "C"}, []string{"latest", "alias"}, "")
	if len(c.GetByPrefix("")) != 1 {
		t.Fatal("deletes did not free batch capacity")
	}
	c = atomicTestCache(t, 3)
	c.mu.Lock()
	c.items["old"] = item{value: "old", lastAccess: 1}
	c.items["recent"] = item{value: "recent", lastAccess: 2}
	c.items["newest"] = item{value: "newest", lastAccess: 3}
	c.mu.Unlock()
	atomicTestApply(t, c, nil, nil, map[string]interface{}{"inserted": "new"}, nil, "")
	if c.Has("old") || !c.Has("recent") || !c.Has("inserted") {
		t.Fatal("batch changed oldest-access eviction policy")
	}
}

func TestAtomicCacheOrdinarySetVsStaleMutation(t *testing.T) {
	c := atomicTestCache(t, 0)
	for i := 0; i < 100; i++ {
		_ = c.Set("latest", "A", "")
		_ = c.Set("alias", "A", "")
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			if err := c.Set("latest", "B", ""); err != nil {
				t.Error(err)
			}
		}()
		go func() {
			defer wg.Done()
			<-start
			if _, err := c.CompareAndMutate(map[string]interface{}{"latest": "A", "alias": "A"}, nil, map[string]interface{}{"alias": "stale-A"}, []string{"latest"}, ""); err != nil {
				t.Error(err)
			}
		}()
		close(start)
		wg.Wait()
		if v, err := c.Get("latest"); err != nil || v != "B" {
			t.Fatal("stale conditional erased newer ordinary Set")
		}
		before := c.GetByPrefix("")
		if ok, err := c.CompareAndMutate(map[string]interface{}{"latest": "A"}, nil, map[string]interface{}{"latest": "A", "alias": "A"}, nil, ""); ok || err != nil || !reflect.DeepEqual(before, c.GetByPrefix("")) {
			t.Fatal("late callback overwrote B")
		}
	}
}

func TestAtomicCacheMultiKeyReaders(t *testing.T) {
	c := atomicTestCache(t, 0)
	atomicTestApply(t, c, nil, nil, map[string]interface{}{"pair:alias": "0", "pair:latest": "0"}, nil, "")
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-done:
				return
			default:
			}
			values := c.GetByPrefix("pair:")
			if values["pair:alias"] != values["pair:latest"] {
				t.Error("reader observed half-written group")
				return
			}
		}
	}()
	for i := 1; i <= 200; i++ {
		old, next := fmt.Sprint(i-1), fmt.Sprint(i)
		atomicTestApply(t, c, map[string]interface{}{"pair:alias": old, "pair:latest": old}, nil, map[string]interface{}{"pair:alias": next, "pair:latest": next}, nil, "")
	}
	close(done)
	wg.Wait()
}

type baseOnlyAtomicTestCache struct{ types.Cache }

func TestAtomicNamespaceCache(t *testing.T) {
	c := atomicTestCache(t, 0)
	namespaced := NewNamespaceCache(c, "chain:")
	ok, err := namespaced.CompareAndMutate(nil, []string{"latest"}, map[string]interface{}{"latest": "A", "alias": "A"}, nil, "")
	if !ok || err != nil {
		t.Fatal(err)
	}
	if !c.Has("chain:latest") || c.Has("latest") {
		t.Fatal("namespace escaped")
	}
	ok, err = namespaced.CompareAndMutate(map[string]interface{}{"latest": "A", "alias": "A"}, nil, map[string]interface{}{"latest": "B"}, []string{"alias"}, "")
	if !ok || err != nil || c.Has("chain:alias") {
		t.Fatal("namespaced group deletion failed")
	}
	if ok, err := namespaced.CompareAndMutate(nil, nil, map[string]interface{}{"": "bad"}, nil, ""); ok || err == nil {
		t.Fatal("empty relative key was hidden by prefix")
	}
	unsupported := NewNamespaceCache(baseOnlyAtomicTestCache{c}, "other:")
	if ok, err := unsupported.CompareAndMutate(nil, nil, map[string]interface{}{"new": 1}, nil, ""); ok || !errors.Is(err, types.ErrAtomicCacheNotSupported) || c.Has("other:new") {
		t.Fatal("unsupported cache used non-atomic fallback")
	}
	var absent *NamespaceCache
	if ok, err := absent.CompareAndMutate(nil, nil, nil, nil, ""); ok || !errors.Is(err, types.ErrCacheNotInitialized) {
		t.Fatal("nil cache did not fail explicitly")
	}
}
