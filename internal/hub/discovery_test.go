package hub

import (
	"context"
	"slices"
	"sync"
	"testing"

	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func ptr[T any](v T) *T { return &v }

func slice(name, service string, eps ...discoveryv1.Endpoint) *discoveryv1.EndpointSlice {
	return &discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "2k8s-edge",
			Labels: map[string]string{discoveryv1.LabelServiceName: service}},
		AddressType: discoveryv1.AddressTypeIPv4,
		Endpoints:   eps,
	}
}

func ep(addr, node string, ready *bool) discoveryv1.Endpoint {
	e := discoveryv1.Endpoint{Addresses: []string{addr}, Conditions: discoveryv1.EndpointConditions{Ready: ready}}
	if node != "" {
		e.NodeName = &node
	}
	return e
}

func TestPeersFromSlices(t *testing.T) {
	got := PeersFromSlices([]*discoveryv1.EndpointSlice{
		slice("a", "p", ep("10.0.0.2", "core-b", ptr(true)), ep("10.0.0.3", "core-c", ptr(false)), ep("10.0.0.1", "core-a", nil)),
		slice("b", "p", ep("10.0.0.2", "core-b", ptr(true)), ep("10.0.0.9", "", nil), discoveryv1.Endpoint{}),
	}, 10444)
	want := []Peer{{"10.0.0.9", "10.0.0.9:10444"}, {"core-a", "10.0.0.1:10444"}, {"core-b", "10.0.0.2:10444"}}
	if !slices.Equal(got, want) {
		t.Fatalf("got %v", got)
	}
}

func TestDrainingHubStaysPeer(t *testing.T) {
	e := ep("10.0.0.1", "core-a", ptr(false))
	e.Conditions.Terminating = ptr(true)
	if got := PeersFromSlices([]*discoveryv1.EndpointSlice{slice("a", "p", e)}, 1); len(got) != 1 {
		t.Fatalf("terminating hub dropped: %v", got)
	}
}

func TestWatchPeers(t *testing.T) {
	c := fake.NewClientset(slice("s1", "2k8s-hub-peers", ep("10.0.0.1", "core-a", nil)),
		slice("other", "something-else", ep("10.9.9.9", "x", nil)))
	ctx, cancel := context.WithCancel(context.Background())
	var mu sync.Mutex
	var seen [][]Peer
	done := make(chan error, 1)
	go func() {
		done <- WatchPeers(ctx, c, "2k8s-edge", "2k8s-hub-peers", 10444, func(p []Peer) {
			mu.Lock()
			seen = append(seen, p)
			mu.Unlock()
		})
	}()
	last := func() []Peer {
		mu.Lock()
		defer mu.Unlock()
		if len(seen) == 0 {
			return nil
		}
		return seen[len(seen)-1]
	}
	eventually(t, func() bool { return slices.Equal(last(), []Peer{{"core-a", "10.0.0.1:10444"}}) })

	_, err := c.DiscoveryV1().EndpointSlices("2k8s-edge").Create(ctx,
		slice("s2", "2k8s-hub-peers", ep("10.0.0.2", "core-b", nil)), metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool { return len(last()) == 2 })
	if err := c.DiscoveryV1().EndpointSlices("2k8s-edge").Delete(ctx, "s1", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool { return slices.Equal(last(), []Peer{{"core-b", "10.0.0.2:10444"}}) })
	s2 := slice("s2", "2k8s-hub-peers", ep("10.0.0.2", "core-b", ptr(false)))
	if _, err := c.DiscoveryV1().EndpointSlices("2k8s-edge").Update(ctx, s2, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool { mu.Lock(); defer mu.Unlock(); return len(seen) == 4 && len(seen[3]) == 0 })
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	for _, p := range seen {
		for _, q := range p {
			if q.Name == "x" {
				t.Fatal("other Service's endpoint used")
			}
		}
	}
}
