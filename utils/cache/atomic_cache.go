package cache

import (
	"errors"
	"reflect"
	"sort"
	"time"

	"github.com/rulego/rulego/api/types"
)

// Atomic conditions compare immutable values only. Avoid DeepEqual on mutable
// objects stored by ordinary Set: cache locking cannot protect caller mutations
// inside such objects. Providers can compare serialized snapshots/version keys.
func immutableCacheValue(value interface{}) bool {
	if value == nil {
		return true
	}
	switch reflect.TypeOf(value).Kind() {
	case reflect.Bool, reflect.String, reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
		reflect.Float32, reflect.Float64, reflect.Complex64, reflect.Complex128:
		return true
	default:
		return false
	}
}

func validateAtomicMutation(expectedValues map[string]interface{}, expectedMissing []string, updates map[string]interface{}, deletes []string, ttl string) (time.Duration, error) {
	var duration time.Duration
	var err error
	if ttl != "" {
		duration, err = time.ParseDuration(ttl)
		if err != nil {
			return 0, err
		}
	}
	for key, value := range expectedValues {
		if key == "" || !immutableCacheValue(value) {
			return 0, errors.New("cache: expected keys must be nonempty and values immutable scalars or nil")
		}
	}
	missing := make(map[string]bool, len(expectedMissing))
	for _, key := range expectedMissing {
		_, present := expectedValues[key]
		if key == "" || present || missing[key] {
			return 0, errors.New("cache: expected missing keys must be nonempty, unique and disjoint from expected values")
		}
		missing[key] = true
	}
	for key := range updates {
		if key == "" {
			return 0, errors.New("cache: update keys must be nonempty")
		}
	}
	deleted := make(map[string]bool, len(deletes))
	for _, key := range deletes {
		_, updated := updates[key]
		if key == "" || updated || deleted[key] {
			return 0, errors.New("cache: delete keys must be nonempty, unique and disjoint from updates")
		}
		deleted[key] = true
	}
	return duration, nil
}

// CompareAndMutate shares c.mu with Set/Get/Delete/GC. Condition evaluation
// does not refresh lastAccess or remove expired entries on conflict. The whole
// eviction plan is prepared before making any mutations; every updated key is
// protected from this batch's eviction, just as Set protects its inserted key.
func (c *MemoryCache) CompareAndMutate(expectedValues map[string]interface{}, expectedMissing []string, updates map[string]interface{}, deletes []string, ttl string) (bool, error) {
	if c == nil {
		return false, types.ErrCacheNotInitialized
	}
	duration, err := validateAtomicMutation(expectedValues, expectedMissing, updates, deletes, ttl)
	if err != nil {
		return false, err
	}
	c.mu.Lock()
	if c.maxItems > 0 && len(updates) > c.maxItems {
		c.mu.Unlock()
		return false, errors.New("cache: atomic update batch exceeds capacity")
	}
	now := time.Now()
	nanos := now.UnixNano()
	live := func(it item) bool { return it.expiration <= 0 || nanos <= it.expiration }
	for key, expected := range expectedValues {
		current, found := c.items[key]
		if !found || !live(current) || !immutableCacheValue(current.value) || current.value != expected {
			c.mu.Unlock()
			return false, nil
		}
	}
	for _, key := range expectedMissing {
		if current, found := c.items[key]; found && live(current) {
			c.mu.Unlock()
			return false, nil
		}
	}
	finalSize := len(c.items)
	deleted := make(map[string]bool, len(deletes))
	for _, key := range deletes {
		deleted[key] = true
		if _, found := c.items[key]; found {
			finalSize--
		}
	}
	for key := range updates {
		if _, found := c.items[key]; !found {
			finalSize++
		}
	}
	var evictions []string
	if c.maxItems > 0 && finalSize > c.maxItems {
		for key := range c.items {
			_, protected := updates[key]
			if !protected && !deleted[key] {
				evictions = append(evictions, key)
			}
		}
		needed := finalSize - c.maxItems
		if len(evictions) < needed {
			c.mu.Unlock()
			return false, errors.New("cache: atomic update batch cannot fit capacity")
		}
		sort.Slice(evictions, func(i, j int) bool {
			a, b := c.items[evictions[i]], c.items[evictions[j]]
			if a.lastAccess == b.lastAccess {
				return evictions[i] < evictions[j]
			}
			return a.lastAccess < b.lastAccess
		})
		evictions = evictions[:needed]
	}
	var expiration int64
	if duration > 0 {
		expiration = now.Add(duration).UnixNano()
	}
	for _, key := range deletes {
		delete(c.items, key)
	}
	for _, key := range evictions {
		delete(c.items, key)
	}
	for key, value := range updates {
		c.items[key] = item{value: value, expiration: expiration, lastAccess: nanos}
	}
	shouldStartGC := len(updates) > 0 && expiration > 0 && c.ticker == nil
	c.mu.Unlock()
	if shouldStartGC {
		c.StartGC()
	}
	return true, nil
}

// CompareAndMutate preserves one underlying atomic operation for the whole
// namespaced group. Unsupported custom caches fail explicitly, never fall back
// to a sequence of Get/Set/Delete calls.
func (c *NamespaceCache) CompareAndMutate(expectedValues map[string]interface{}, expectedMissing []string, updates map[string]interface{}, deletes []string, ttl string) (bool, error) {
	if c == nil || c.Cache == nil {
		return false, types.ErrCacheNotInitialized
	}
	atomic, ok := c.Cache.(types.AtomicCache)
	if !ok {
		return false, types.ErrAtomicCacheNotSupported
	}
	if _, err := validateAtomicMutation(expectedValues, expectedMissing, updates, deletes, ttl); err != nil {
		return false, err
	}
	prefixValues := func(values map[string]interface{}) map[string]interface{} {
		result := make(map[string]interface{}, len(values))
		for key, value := range values {
			result[c.Namespace+key] = value
		}
		return result
	}
	prefixKeys := func(keys []string) []string {
		result := make([]string, len(keys))
		for i, key := range keys {
			result[i] = c.Namespace + key
		}
		return result
	}
	return atomic.CompareAndMutate(prefixValues(expectedValues), prefixKeys(expectedMissing), prefixValues(updates), prefixKeys(deletes), ttl)
}

var _ types.AtomicCache = (*MemoryCache)(nil)
var _ types.AtomicCache = (*NamespaceCache)(nil)
