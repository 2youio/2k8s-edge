package hub

import (
	"slices"
	"testing"
	"time"
)

func wantHolder(t *testing.T, r *Registry, node, want string) {
	t.Helper()
	if h, ok := r.Holder(node); h != want || ok != (want != "") {
		t.Fatalf("holder of %s: %q, want %q", node, h, want)
	}
}

func TestRegistryLaterConnectWins(t *testing.T) {
	r := NewRegistry("core-b")
	r.Claim("n")
	since := r.Local("n")
	c, _ := r.Join("core-c")
	r.SetRemote(c, "n", since.Add(-time.Second))
	wantHolder(t, r, "n", "core-b")
	if r.Conflicts() != 1 {
		t.Fatalf("conflicts %d", r.Conflicts())
	}
	r.SetRemote(c, "n", since) // a tie goes to the lower name
	wantHolder(t, r, "n", "core-b")
	a, _ := r.Join("core-a")
	r.SetRemote(a, "n", since)
	wantHolder(t, r, "n", "core-a")
	r.SetRemote(c, "n", since.Add(time.Second))
	wantHolder(t, r, "n", "core-c")
}

func TestRegistryClaimBeatsAFastClock(t *testing.T) {
	r := NewRegistry("core-b")
	a, _ := r.Join("core-a")
	r.SetRemote(a, "n", time.Now().Add(time.Hour))
	r.Claim("n") // connected after that, whatever core-a's clock says
	wantHolder(t, r, "n", "core-b")
}

func TestRegistryRelease(t *testing.T) {
	r := NewRegistry("core-a")
	r.Claim("n")
	r.Release("n")
	wantHolder(t, r, "n", "")
	if !r.Local("n").IsZero() {
		t.Fatal("claim kept")
	}
}

func TestRegistryRemoteConnections(t *testing.T) {
	r := NewRegistry("core-a")
	now := time.Now()
	old, lost := r.Join("core-b")
	if len(lost) != 0 {
		t.Fatalf("lost %v", lost)
	}
	r.SetRemote(old, "n", now)
	cur, lost := r.Join("core-b")
	if !slices.Equal(lost, []string{"n"}) {
		t.Fatalf("lost %v", lost)
	}
	wantHolder(t, r, "n", "")
	r.SetRemote(cur, "m", now)
	r.SetRemote(cur, "k", now)
	r.SetRemote(old, "x", now) // stale: no effect
	wantHolder(t, r, "x", "")
	if r.Leave(old) != nil {
		t.Fatal("stale connection dropped the new one")
	}
	r.SetRemote(cur, "k", time.Time{})
	wantHolder(t, r, "k", "")
	if got := slices.Sorted(slices.Values(r.Hubs())); !slices.Equal(got, []string{"core-a", "core-b"}) {
		t.Fatalf("hubs %v", got)
	}
	if nodes := r.Leave(cur); !slices.Equal(nodes, []string{"m"}) {
		t.Fatalf("left %v", nodes)
	}
	if !slices.Equal(r.Hubs(), []string{"core-a"}) {
		t.Fatalf("hubs %v", r.Hubs())
	}
}

func TestRegistryClaimsInWallTime(t *testing.T) {
	r := NewRegistry("core-a")
	r.Claim("n")
	if since := r.Local("n"); since != since.Round(0) {
		t.Fatalf("claim %v has a monotonic time, which peers do not see", since)
	}
}
