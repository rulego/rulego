package types

import "errors"

var ErrCacheMiss = errors.New("cache: key is missing")
var ErrAtomicCacheNotSupported = errors.New("cache: atomic mutation is not supported")

// AtomicCache is an optional capability; it does not expand the Cache method
// set required from custom implementations. All conditions and related updates
// or deletes are evaluated atomically with ordinary cache operations.
type AtomicCache interface {
	// CompareAndMutate requires every expectedValues key to be present, live and
	// exactly equal (Go scalar type and value, or stored nil). expectedMissing
	// keys must be absent or expired; stored nil is present. Expectations must
	// be immutable scalars, not maps, slices, pointers or objects.
	//
	// On conflict it returns false, nil and makes no changes. Invalid input/TTL
	// or an impossible capacity batch returns false, error without partial
	// writes. All updates receive the same TTL. Updates and deletes must be
	// disjoint, as must expectedValues and expectedMissing. Inputs must not be
	// mutated by the caller until the method returns. No retries are implicit.
	CompareAndMutate(expectedValues map[string]interface{}, expectedMissing []string, updates map[string]interface{}, deletes []string, ttl string) (bool, error)
}

// Cache defines the interface for cache storage
// Provides key-value based storage and retrieval functionality with expiration support
// Implementation classes must ensure thread safety
type Cache interface {
	// Set stores a key-value pair in cache with optional expiration
	// Parameters:
	//   - key: cache key (string)
	//   - value: value to store (interface{})
	//   - ttl: time-to-live duration string (e.g. "10m", "1h")
	// Returns:
	//   - error: returns error if ttl format is invalid
	// Note: If ttl is 0 or empty string, the item will never expire
	Set(key string, value interface{}, ttl string) error
	// Get retrieves a value from cache by key
	// Parameters:
	//   - key: cache key to lookup (string)
	// Returns:
	//   - interface{}: stored value, nil if not exists or expired
	//   - error: returns types.ErrCacheMiss if key not found, or other error if operation failed
	// Note: All implementations MUST return types.ErrCacheMiss when the key does not exist or has expired,
	// to allow callers to distinguish cache miss from real errors.
	Get(key string) (interface{}, error)
	// Has checks if a key exists in cache
	// Parameters:
	//   - key: cache key to check (string)
	// Returns:
	//   - bool: true if key exists and not expired, false otherwise
	Has(key string) bool
	// Delete removes a cache item by key
	// Parameters:
	//   - key: cache key to delete (string)
	// Returns:
	//   - error: current implementation always returns nil
	Delete(key string) error
	// DeleteByPrefix removes all cache items with the specified prefix
	// Parameters:
	//   - prefix: key prefix to match (string)
	// Returns:
	//   - error: current implementation always returns nil
	DeleteByPrefix(prefix string) error

	// GetByPrefix retrieves all values with keys matching the specified prefix
	// Parameters:
	//   - prefix: key prefix to match (string)
	// Returns:
	//   - map[string]interface{}: map of matching key-value pairs
	GetByPrefix(prefix string) map[string]interface{}
}
