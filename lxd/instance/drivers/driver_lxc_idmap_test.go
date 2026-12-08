package drivers

import (
	"testing"

	"golang.org/x/sys/unix"

	"github.com/canonical/lxd/lxd/idmap"
)

func TestIdmappedStorageCacheLRU(t *testing.T) {
	const maxEntries = 3

	cache := newIdmappedStorageCache[unix.Fsid](maxEntries)

	k0 := unix.Fsid{Val: [2]int32{0, 0}}
	k1 := unix.Fsid{Val: [2]int32{1, 0}}
	k2 := unix.Fsid{Val: [2]int32{2, 0}}
	k3 := unix.Fsid{Val: [2]int32{3, 0}}

	cache.set(k0, idmap.IdmapStorageIdmapped)
	cache.set(k1, idmap.IdmapStorageNone)
	cache.set(k2, idmap.IdmapStorageIdmapped)

	if cache.len() != maxEntries {
		t.Fatalf("cache len = %d, want %d", cache.len(), maxEntries)
	}

	// Accessing k0 promotes it to most recently used so k1 becomes the eviction target.
	val, ok := cache.get(k0)
	if !ok || val != idmap.IdmapStorageIdmapped {
		t.Fatalf("cache.get(k0) = (%q, %v), want (%q, true)", val, ok, idmap.IdmapStorageIdmapped)
	}

	// Updating an existing key at capacity updates its value without evicting anything.
	cache.set(k2, idmap.IdmapStorageNone)

	if cache.len() != maxEntries {
		t.Fatalf("cache len after updating existing key = %d, want %d", cache.len(), maxEntries)
	}

	// Inserting k3 evicts only the least recently used entry (k1).
	cache.set(k3, idmap.IdmapStorageIdmapped)

	if cache.len() != maxEntries {
		t.Fatalf("cache len after eviction = %d, want %d", cache.len(), maxEntries)
	}

	_, ok = cache.get(k1)
	if ok {
		t.Fatal("expected least recently used key k1 to be evicted")
	}

	for _, tc := range []struct {
		key  unix.Fsid
		want idmap.IdmapStorageType
	}{
		{key: k0, want: idmap.IdmapStorageIdmapped},
		{key: k2, want: idmap.IdmapStorageNone},
		{key: k3, want: idmap.IdmapStorageIdmapped},
	} {
		got, ok := cache.get(tc.key)
		if !ok || got != tc.want {
			t.Fatalf("cache.get(%v) = (%q, %v), want (%q, true)", tc.key, got, ok, tc.want)
		}
	}
}
