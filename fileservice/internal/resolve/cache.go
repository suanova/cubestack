package resolve

import (
	"container/list"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/types"
)

// Cache keeps resolved volumes per PVC UID for a short TTL. It only saves the
// PV lookup and path parsing: every request still reads the PVC, which is what
// notices a deleted or recreated claim (design §7.3). Per replica, in memory,
// never persisted or shared.
type Cache struct {
	mu    sync.Mutex
	ttl   time.Duration
	max   int
	items map[types.UID]*list.Element
	ll    *list.List
}

type cacheEntry struct {
	uid     types.UID
	vol     *Volume
	expires time.Time
}

func NewCache(ttl time.Duration, max int) *Cache {
	return &Cache{
		ttl:   ttl,
		max:   max,
		items: make(map[types.UID]*list.Element),
		ll:    list.New(),
	}
}

// Get returns the cached volume when it is unexpired and still bound to the
// same PV: a different PV means the claim was recreated or rebound.
func (c *Cache) Get(uid types.UID, pvName string, now time.Time) (*Volume, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	el, ok := c.items[uid]
	if !ok {
		return nil, false
	}
	e := el.Value.(*cacheEntry)
	if !now.Before(e.expires) || e.vol.PVName != pvName {
		c.removeLocked(el)
		return nil, false
	}
	c.ll.MoveToFront(el)
	return e.vol, true
}

func (c *Cache) Put(v *Volume, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if el, ok := c.items[v.PVCUID]; ok {
		e := el.Value.(*cacheEntry)
		e.vol = v
		e.expires = now.Add(c.ttl)
		c.ll.MoveToFront(el)
		return
	}
	c.items[v.PVCUID] = c.ll.PushFront(&cacheEntry{uid: v.PVCUID, vol: v, expires: now.Add(c.ttl)})
	for c.ll.Len() > c.max {
		if oldest := c.ll.Back(); oldest != nil {
			c.removeLocked(oldest)
		}
	}
}

func (c *Cache) Drop(uid types.UID) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if el, ok := c.items[uid]; ok {
		c.removeLocked(el)
	}
}

func (c *Cache) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.ll.Len()
}

func (c *Cache) removeLocked(el *list.Element) {
	delete(c.items, el.Value.(*cacheEntry).uid)
	c.ll.Remove(el)
}
