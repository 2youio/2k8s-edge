package agent

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/controller/nodes"
)

func TestVirtualIP(t *testing.T) {
	h := newHost(t, nil, configMap("10.4.0.1", ""))
	label := func(v string) {
		h.setNode(func(n *corev1.Node) {
			n.Labels[edgev1.LabelVirtualIP], n.Labels[edgev1.LabelNodeIP] = v, "192.168.1.5"
		})
	}
	ip, next := netip.MustParseAddr("198.18.0.1"), netip.MustParseAddr("198.18.0.2")
	check := func(when, nodeIP string, links ...netip.Addr) {
		t.Helper()
		if !slices.Equal(h.links, links) || h.env != "KUBELET_EXTRA_ARGS=--node-ip="+nodeIP+"\n" {
			t.Fatalf("%s: links %s, env %q", when, h.links, h.env)
		}
	}

	h.linkErr = errors.New("no such module")
	label(ip.String())
	if err := h.agent().Reconcile(t.Context()); err == nil {
		t.Fatal("no error")
	}
	if c := nodes.Condition(h.node(), edgev1.ConditionEdgeSoftwareCurrent); h.env != "" || c == nil || !strings.Contains(c.Message, "no such module") {
		t.Fatalf("a kubelet told of an address that is not there: env %q, condition %+v", h.env, c)
	}
	h.linkErr = nil
	h.pass()
	check("first", ip.String(), ip)

	// While the kubelet does not take a new config, it keeps the address that it has.
	h.setConfig(configMap("10.4.0.1", "maxPods: -1\n"))
	h.bad["maxPods: -1"] = true
	label(next.String())
	h.pass()
	check("another address, rolled back", ip.String(), ip, next)
	h.links = nil // a reboot, and no core
	if err := h.agent().restoreVirtualIPs(t.Context()); err != nil {
		t.Fatal(err)
	}
	check("a reboot", ip.String(), ip, next)
	h.setNode(func(n *corev1.Node) { delete(n.Labels, edgev1.LabelVirtualIP) })
	h.pass()
	check("no address, rolled back", ip.String(), ip)

	h.setConfig(configMap("10.4.0.1", ""))
	label(next.String())
	h.pass()
	check("another address", next.String(), next)
	h.setNode(func(n *corev1.Node) { delete(n.Labels, edgev1.LabelVirtualIP) })
	h.pass()
	check("no address", "192.168.1.5")
	if err := h.agent().restoreVirtualIPs(t.Context()); err != nil || len(h.links) > 0 {
		t.Fatalf("links %s are back: %v", h.links, err)
	}
}

// ipLink is ip(8) with one link.
type ipLink struct {
	exists, up bool
	addrs      []string
}

func (l *ipLink) run(_ context.Context, name string, args ...string) (string, error) {
	cmd := strings.Join(append([]string{name}, args...), " ")
	if cmd == "ip link add "+VirtualLink+" type dummy" && !l.exists {
		l.exists = true
		return "", nil
	}
	if !l.exists {
		return "", errors.New("no such device")
	}
	switch {
	case cmd == "ip -4 -o addr show dev "+VirtualLink:
		out := ""
		for _, a := range l.addrs {
			out += "5: v    inet " + a + " scope global v\\       valid_lft forever preferred_lft forever\n"
		}
		return out, nil
	case strings.HasPrefix(cmd, "ip addr add "):
		if !slices.Contains(l.addrs, args[2]) {
			l.addrs = append(l.addrs, args[2])
		}
	case strings.HasPrefix(cmd, "ip addr del "):
		l.addrs = slices.DeleteFunc(l.addrs, func(a string) bool { return a == args[2] })
	case cmd == "ip link set "+VirtualLink+" up":
		l.up = true
	case cmd == "ip link del "+VirtualLink:
		*l = ipLink{}
	default:
		return "", errors.New("unknown: " + cmd)
	}
	return "", nil
}

func TestDummyLink(t *testing.T) {
	var l ipLink
	d := DummyLink{Run: l.run}
	if err := d.Set(t.Context(), nil); err != nil {
		t.Fatalf("no link: %v", err)
	}
	a, b := netip.MustParseAddr("198.18.0.1"), netip.MustParseAddr("198.18.0.2")
	for _, ips := range [][]netip.Addr{{a}, {a}, {a, b}, {b}, {a}} {
		if err := d.Set(t.Context(), ips); err != nil {
			t.Fatal(err)
		}
		var want []string
		for _, ip := range ips {
			want = append(want, ip.String()+"/32")
		}
		if !l.up || !slices.Equal(l.addrs, want) {
			t.Fatalf("%s: %+v", ips, l)
		}
	}
	if err := d.Set(t.Context(), nil); err != nil || l.exists {
		t.Fatalf("%+v, %v", l, err)
	}
}
