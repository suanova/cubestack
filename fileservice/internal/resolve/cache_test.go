package resolve

import (
	"context"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
)

func vol(uid types.UID, pvName string) *Volume {
	return &Volume{Namespace: ns, PVCName: pvcName, PVCUID: uid, PVName: pvName, SpaceRoot: "/cephfs/x"}
}

func TestCacheHitAndExpiry(t *testing.T) {
	now := time.Unix(1000, 0)
	c := NewCache(30*time.Second, 4)
	c.Put(vol(pvcUID, pvName), now)

	if _, ok := c.Get(pvcUID, pvName, now.Add(29*time.Second)); !ok {
		t.Fatal("want a hit inside the TTL")
	}
	if _, ok := c.Get(pvcUID, pvName, now.Add(30*time.Second)); ok {
		t.Fatal("want a miss at the TTL boundary")
	}
	if c.Len() != 0 {
		t.Errorf("expired entry not evicted: len = %d", c.Len())
	}
}

func TestCacheInvalidatesOnRebind(t *testing.T) {
	now := time.Unix(1000, 0)
	c := NewCache(30*time.Second, 4)
	c.Put(vol(pvcUID, pvName), now)

	if _, ok := c.Get(pvcUID, "pvc-other", now); ok {
		t.Fatal("want a miss when the bound PV changed")
	}
}

func TestCacheEvictsLeastRecentlyUsed(t *testing.T) {
	now := time.Unix(1000, 0)
	c := NewCache(time.Minute, 2)
	c.Put(vol("uid-1", "pv-1"), now)
	c.Put(vol("uid-2", "pv-2"), now)
	c.Get("uid-1", "pv-1", now) // uid-1 becomes most recent
	c.Put(vol("uid-3", "pv-3"), now)

	if _, ok := c.Get("uid-2", "pv-2", now); ok {
		t.Error("uid-2 should have been evicted")
	}
	if _, ok := c.Get("uid-1", "pv-1", now); !ok {
		t.Error("uid-1 should still be cached")
	}
	if _, ok := c.Get("uid-3", "pv-3", now); !ok {
		t.Error("uid-3 should be cached")
	}
}

func TestCacheDrop(t *testing.T) {
	now := time.Unix(1000, 0)
	c := NewCache(time.Minute, 4)
	c.Put(vol(pvcUID, pvName), now)
	c.Drop(pvcUID)
	if _, ok := c.Get(pvcUID, pvName, now); ok {
		t.Fatal("dropped entry still served")
	}
}

// countingReader proves a cache hit saves the PV lookup, which is the only
// reason the cache exists, while the PVC lookup keeps happening so a deleted or
// recreated claim is still noticed.
type countingReader struct {
	*fakeReader
	pvcReads int
	pvReads  int
}

func (c *countingReader) PVC(ctx context.Context, namespace, name string) (*corev1.PersistentVolumeClaim, error) {
	c.pvcReads++
	return c.fakeReader.PVC(ctx, namespace, name)
}

func (c *countingReader) PV(ctx context.Context, name string) (*corev1.PersistentVolume, error) {
	c.pvReads++
	return c.fakeReader.PV(ctx, name)
}

func TestResolverServesSecondRequestFromCache(t *testing.T) {
	reader := &countingReader{fakeReader: &fakeReader{pvc: managedPVC(), pv: cephFSPV()}}
	r := New(reader, testConfig(), NewCache(time.Minute, 4))

	for i := 0; i < 3; i++ {
		if _, err := r.Resolve(context.Background(), ns, pvcName, pvcUID); err != nil {
			t.Fatalf("resolve %d: %v", i, err)
		}
	}
	if reader.pvReads != 1 {
		t.Errorf("PV reads = %d, want 1", reader.pvReads)
	}
	if reader.pvcReads != 3 {
		t.Errorf("PVC reads = %d, want 3 (the claim is read on every request)", reader.pvcReads)
	}
}
