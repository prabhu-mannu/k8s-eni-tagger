package cache

import (
	"context"
	"sync"

	"k8s-eni-tagger/pkg/aws"
	"k8s-eni-tagger/pkg/metrics"

	"sigs.k8s.io/controller-runtime/pkg/log"
)

// CachedEntry represents a cached ENI lookup with validation metadata.
type CachedEntry struct {
	Info   *aws.ENIInfo
	PodUID string
}

// Cache defines the interface for ENI caching. The podUID parameter on
// GetENIInfoByIP and Invalidate is the requesting pod's UID; cache entries are
// only returned (or deleted) when the cached PodUID matches, which prevents
// stale results when an IP is reassigned to a different pod.
type Cache interface {
	GetENIInfoByIP(ctx context.Context, ip string, podUID string) (*aws.ENIInfo, error)
	Invalidate(ctx context.Context, ip string, podUID string)
	Seed(ip string, podUID string, info *aws.ENIInfo)
	UpdateTags(ip string, podUID string, added map[string]string, removed []string)
}

// ENICache provides caching for ENI lookups based on pod lifecycle.
// Since an ENI-to-IP mapping doesn't change during a pod's lifetime,
// entries are cached until explicitly invalidated (on pod deletion).
// This reduces AWS API calls significantly.
//
// Entries treat *aws.ENIInfo as immutable: UpdateTags replaces the Info
// pointer (copy-on-write) rather than mutating it, so callers holding a
// returned *ENIInfo never observe concurrent modification.
type ENICache struct {
	mu        sync.RWMutex
	cache     map[string]CachedEntry
	awsClient aws.Client
}

// NewENICache creates a new ENI cache
func NewENICache(awsClient aws.Client) *ENICache {
	return &ENICache{
		cache:     make(map[string]CachedEntry),
		awsClient: awsClient,
	}
}

// GetENIInfoByIP returns ENI info for an IP, using cache if available.
// It requires the expected PodUID to validate the cache entry.
func (c *ENICache) GetENIInfoByIP(ctx context.Context, ip string, podUID string) (*aws.ENIInfo, error) {
	// Try in-memory cache first
	if info, ok := c.get(ctx, ip, podUID); ok {
		metrics.CacheHitsTotal.Inc()
		return info, nil
	}
	metrics.CacheMissesTotal.Inc()

	// Cache miss or UID mismatch - call AWS API
	info, err := c.awsClient.GetENIInfoByIP(ctx, ip)
	if err != nil {
		return nil, err
	}

	// Store in cache (persists until pod deletion)
	c.set(ip, info, podUID)
	return info, nil
}

// get retrieves from in-memory cache with validation.
func (c *ENICache) get(ctx context.Context, ip string, podUID string) (*aws.ENIInfo, bool) {
	c.mu.RLock()
	entry, ok := c.cache[ip]
	c.mu.RUnlock()

	if !ok {
		return nil, false
	}

	if entry.PodUID != podUID {
		log.FromContext(ctx).V(1).Info("Cache miss due to pod UID mismatch", "ip", ip, "cachedPodUID", entry.PodUID, "requestedPodUID", podUID)
		return nil, false
	}

	return entry.Info, true
}

// set stores in in-memory cache
func (c *ENICache) set(ip string, info *aws.ENIInfo, podUID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cache[ip] = CachedEntry{
		Info:   info,
		PodUID: podUID,
	}
}

// Seed pre-populates the cache with an entry, typically during cold-start
// warmup. It never overwrites an existing entry: a concurrent reconcile may
// already have stored a fresher result for the same IP.
func (c *ENICache) Seed(ip string, podUID string, info *aws.ENIInfo) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, exists := c.cache[ip]; exists {
		return
	}
	c.cache[ip] = CachedEntry{
		Info:   info,
		PodUID: podUID,
	}
}

// UpdateTags applies a tag delta to the cached entry for ip, if present and
// owned by podUID. The cached ENIInfo snapshot would otherwise keep the tags
// observed at lookup time, which breaks hash-based conflict detection on
// subsequent cache hits. The Info is replaced copy-on-write so readers holding
// the previous pointer are unaffected.
func (c *ENICache) UpdateTags(ip string, podUID string, added map[string]string, removed []string) {
	c.mu.Lock()
	defer c.mu.Unlock()

	entry, ok := c.cache[ip]
	if !ok || entry.PodUID != podUID || entry.Info == nil {
		return
	}

	newInfo := *entry.Info
	newInfo.Tags = make(map[string]string, len(entry.Info.Tags)+len(added))
	for k, v := range entry.Info.Tags {
		newInfo.Tags[k] = v
	}
	for k, v := range added {
		newInfo.Tags[k] = v
	}
	for _, k := range removed {
		delete(newInfo.Tags, k)
	}

	entry.Info = &newInfo
	c.cache[ip] = entry
}

// Invalidate removes an entry from the cache when the pod UID matches.
func (c *ENICache) Invalidate(ctx context.Context, ip string, podUID string) {
	c.mu.Lock()
	defer c.mu.Unlock()

	entry, exists := c.cache[ip]
	if !exists {
		return
	}
	if entry.PodUID != podUID {
		log.FromContext(ctx).V(1).Info("Skipped cache invalidation due to pod UID mismatch", "ip", ip, "cachedPodUID", entry.PodUID, "requestedPodUID", podUID)
		return
	}
	delete(c.cache, ip)
}

// Size returns the current cache size (for testing/metrics)
func (c *ENICache) Size() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return len(c.cache)
}
