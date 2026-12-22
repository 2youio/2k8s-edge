package hub

import (
	"slices"
	"testing"
	"time"
)

func TestRegistryLaterConnectWins(t *testing.T) {
	r := NewRegistry("core-a")
	t0 := time.Now()
	r.SetLocal("n", t0)
	r.SyncRemote("core-b", 1, map[string]time.Time{"n": t0.Add(time.Second)})
	if h, s, ok := r.Holder("n"); !ok || h != "core-b" || !s.Equal(t0.Add(time.Second)) {
		t.Fatalf("holder %s", h)
	}
	r.SyncRemote("core-c", 2, map[string]time.Time{"n": t0.Add(-time.Second)})
	if h, _, _ := r.Holder("n"); h != "core-b" {
		t.Fatalf("earlier claim won: %s", h)
	}
	if r.Conflicts() != 1 {
		t.Fatalf("conflicts %d", r.Conflicts())
	}
}

func TestRegistryTieGoesToLowerName(t *testing.T) {
	r := NewRegistry("core-b")
	t0 := time.Now()
	r.SetLocal("n", t0)
	r.SyncRemote("core-c", 1, map[string]time.Time{"n": t0})
	if h, _, _ := r.Holder("n"); h != "core-b" {
		t.Fatalf("tie: %s", h)
	}
	r.SyncRemote("core-a", 2, map[string]time.Time{"n": t0})
	if h, _, _ := r.Holder("n"); h != "core-a" {
		t.Fatalf("tie: %s", h)
	}
}

func TestRegistryLocal(t *testing.T) {
	r := NewRegistry("core-a")
	t0 := time.Now()
	r.SetLocal("n", t0)
	if r.DeleteLocal("n", t0.Add(time.Second)) {
		t.Fatal("deleted a newer claim with an old since")
	}
	if !r.DeleteLocal("n", t0) {
		t.Fatal("not deleted")
	}
	if _, _, ok := r.Holder("n"); ok {
		t.Fatal("still held")
	}
	if r.DeleteLocal("n", t0) {
		t.Fatal("deleted twice")
	}
	r.SetLocal("m", t0)
	c := r.LocalClaims()
	c["x"] = t0
	if len(r.LocalClaims()) != 1 {
		t.Fatal("LocalClaims not a copy")
	}
}

func TestRegistryRemoteGenerations(t *testing.T) {
	r := NewRegistry("core-a")
	t0 := time.Now()
	if r.ClaimRemote("core-b", 1, "n", t0) || r.ReleaseRemote("core-b", 1, "n", t0) || r.DropRemote("core-b", 1) != nil {
		t.Fatal("unknown hub accepted")
	}
	r.SyncRemote("core-b", 1, nil)
	if !r.ClaimRemote("core-b", 1, "n", t0) {
		t.Fatal("claim refused")
	}
	r.SyncRemote("core-b", 2, map[string]time.Time{"n": t0, "m": t0}) // reconnected
	if r.ClaimRemote("core-b", 1, "x", t0) || r.ReleaseRemote("core-b", 1, "n", t0) {
		t.Fatal("stale generation applied")
	}
	if r.DropRemote("core-b", 1) != nil {
		t.Fatal("stale connection dropped the new one")
	}
	if r.ReleaseRemote("core-b", 2, "n", t0.Add(time.Second)) {
		t.Fatal("released with wrong since")
	}
	if !r.ReleaseRemote("core-b", 2, "n", t0) {
		t.Fatal("release refused")
	}
	if slices.Sorted(slices.Values(r.Hubs())) == nil || len(r.Hubs()) != 2 {
		t.Fatalf("hubs %v", r.Hubs())
	}
	nodes := r.DropRemote("core-b", 2)
	if !slices.Equal(nodes, []string{"m"}) {
		t.Fatalf("dropped %v", nodes)
	}
	if !slices.Equal(r.Hubs(), []string{"core-a"}) {
		t.Fatalf("hubs %v", r.Hubs())
	}
}
