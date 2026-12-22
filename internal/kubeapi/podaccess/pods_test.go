package podaccess

import (
	"context"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/2youio/2k8s-edge/internal/tunnel"
)

func withIP(name, ip string, change func(*corev1.Pod)) *corev1.Pod {
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "a", Name: name}, Status: corev1.PodStatus{Phase: corev1.PodRunning, PodIPs: []corev1.PodIP{{IP: ip}}}}
	if change != nil {
		change(p)
	}
	return p
}

func TestOnlyPodsOfTheNode(t *testing.T) {
	p := NewPods()
	for _, pod := range []*corev1.Pod{
		withIP("web", "10.1.0.5", nil),
		withIP("starts", "10.1.0.6", func(p *corev1.Pod) { p.Status.Phase = corev1.PodPending }),
		withIP("host", "192.0.2.10", func(p *corev1.Pod) { p.Spec.HostNetwork = true }),
		withIP("done", "10.1.0.7", func(p *corev1.Pod) { p.Status.Phase = corev1.PodSucceeded }),
		withIP("odd", "127.0.0.1", nil),
	} {
		if err := p.pods.Add(pod); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	for addr, want := range map[string]string{
		"10.1.0.5:80": "", "10.1.0.5:22": "", "10.1.0.6:80": "",
		"192.0.2.10:22": "no pod", "10.1.0.7:80": "no pod", // whose address another machine may have by now
		"10.1.0.1:22": "no pod", "10.1.0.99:80": "no pod", "192.168.0.7:80": "no pod", "[::1]:22": "no pod",
		"127.0.0.1:22": "address of the host", "web:80": "ParseAddr", "": "not an ip:port",
	} {
		err := p.check(ctx, addr)
		if (err == nil) != (want == "") || err != nil && !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v", addr, err)
		}
	}
	// A pod that the apiserver has just heard of.
	go func() { time.Sleep(200 * time.Millisecond); _ = p.pods.Add(withIP("new", "10.1.0.8", nil)) }()
	if err := p.check(t.Context(), "10.1.0.8:80"); err != nil {
		t.Error(err)
	}
}

func TestRefusedPodStreams(t *testing.T) {
	p := NewPods()
	hub, edge := net.Pipe()
	go p.Serve(tunnel.Header{Target: tunnel.TargetPod, Addr: "192.0.2.10:22"}, edge)
	var r tunnel.Reply
	_ = hub.SetDeadline(time.Now().Add(10 * time.Second))
	if err := tunnel.ReadFrame(hub, &r); err != nil || !strings.Contains(r.Error, "no pod of this node") {
		t.Errorf("%+v %v", r, err)
	}
	if testutil.ToFloat64(p.Refused) != 1 {
		t.Error("not counted")
	}
	if _, err := hub.Read(make([]byte, 1)); err != io.EOF {
		t.Errorf("left open: %v", err)
	}
}
