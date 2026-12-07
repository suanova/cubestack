package resolve

import (
	"time"

	"k8s.io/apimachinery/pkg/types"
)

// Cache is a placeholder for the per-replica resolved-volume cache.
// The real TTL + bounded-LRU implementation, and its tests, land in the next
// task and replace this file wholesale (design §7.3).
type Cache struct{}

func NewCache(time.Duration, int) *Cache { return &Cache{} }

func (c *Cache) Get(types.UID, string, time.Time) (*Volume, bool) { return nil, false }

func (c *Cache) Put(*Volume, time.Time) {}

func (c *Cache) Drop(types.UID) {}
