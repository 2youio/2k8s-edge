package podway

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/2youio/2k8s-edge/internal/tunnel/tunneltest"
)

const inNamespace = "PODWAY_TEST_NAMESPACE"

// namespace runs the calling test again as root of a network namespace of its own. It returns
// false in the outer process, which then ends.
func namespace(t *testing.T) bool {
	t.Helper()
	if os.Getenv(inNamespace) != "" {
		return true
	}
	cmd := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$", "-test.v")
	cmd.Env = append(os.Environ(), inNamespace+"=1")
	cmd.SysProcAttr = &syscall.SysProcAttr{Cloneflags: syscall.CLONE_NEWUSER | syscall.CLONE_NEWNET,
		UidMappings: []syscall.SysProcIDMap{{HostID: os.Getuid(), Size: 1}},
		GidMappings: []syscall.SysProcIDMap{{HostID: os.Getgid(), Size: 1}}}
	out, err := cmd.CombinedOutput()
	t.Logf("%s", out)
	switch {
	case len(out) == 0 && err != nil:
		t.Skipf("no namespaces here: %v", err)
	case err != nil:
		t.Fatal(err)
	case strings.Contains(string(out), "--- SKIP"):
		t.Skip("not enough rights in a namespace")
	}
	return false
}

func sh(t *testing.T, script string) string {
	t.Helper()
	out, err := exec.Command("sh", "-ec", script).CombinedOutput()
	if err != nil {
		t.Skipf("%s: %v: %s", script, err, out)
	}
	return string(out)
}

const (
	service = "10.96.0.50:443"
	pod     = "10.112.0.5:8443"
)

// What kube-proxy makes of the Service on this host, with the source rewritten as it does it.
var kubeProxy = map[string]string{
	"iptables": `iptables -t nat -N KS; iptables -t nat -N KP
iptables -t nat -A OUTPUT -j KS; iptables -t nat -A PREROUTING -j KS
iptables -t nat -A KS ! -s 10.244.0.0/16 -d 10.96.0.50 -p tcp --dport 443 -j MARK --or-mark 0x4000
iptables -t nat -A KS -d 10.96.0.50 -p tcp --dport 443 -j DNAT --to-destination ` + pod + `
iptables -t nat -A KP -m mark ! --mark 0x4000/0x4000 -j RETURN
iptables -t nat -A KP -j MARK --xor-mark 0x4000
iptables -t nat -A KP -j MASQUERADE --random-fully
iptables -t nat -A POSTROUTING -j KP`,
	"nftables": `nft 'table ip kp {
chain s { ip saddr != 10.244.0.0/16 ip daddr 10.96.0.50 tcp dport 443 meta mark set mark or 0x4000; ip daddr 10.96.0.50 tcp dport 443 dnat to ` + pod + `; }
chain out { type nat hook output priority -100; jump s; }
chain pre { type nat hook prerouting priority -100; jump s; }
chain post { type nat hook postrouting priority 100; meta mark & 0x4000 == 0 return; meta mark set mark xor 0x4000; masquerade fully-random; }
}'`,
}

func TestWithIptables(t *testing.T) { testNetwork(t, "iptables") }
func TestWithNftables(t *testing.T) { testNetwork(t, "nftables") }

// A host of the control plane with a pod of its own, and a listener on all its addresses.
func testNetwork(t *testing.T, mode string) {
	if !namespace(t) {
		return
	}
	sh(t, `ip link set lo up
ip link add eth0 type veth peer name peer0; ip addr add 192.0.2.10/24 dev eth0; ip link set eth0 up; ip link set peer0 up
ip route add default via 192.0.2.1`)
	sh(t, kubeProxy[mode])
	other := exec.Command("unshare", "--net", "sleep", "600")
	if err := other.Start(); err != nil {
		t.Skip(err)
	}
	t.Cleanup(func() { _ = other.Process.Kill(); _ = other.Wait() })
	pid := strconv.Itoa(other.Process.Pid)
	own, _ := os.Readlink("/proc/self/ns/net")
	tunneltest.Eventually(t, func() bool {
		ns, err := os.Readlink("/proc/" + pid + "/ns/net")
		return err == nil && ns != own
	})
	in := "nsenter --net=/proc/" + pid + "/ns/net "
	sh(t, "ip link add c0 type veth peer name eth0 netns "+pid+"; ip addr add 10.244.0.1/32 dev c0; ip link set c0 up; ip route add 10.244.0.9 dev c0\n"+
		in+"ip link set eth0 up; "+in+"ip addr add 10.244.0.9/32 dev eth0; "+in+"ip route add 10.244.0.1 dev eth0; "+in+"ip route add default via 10.244.0.1\n"+
		"echo 1 >/proc/sys/net/ipv4/ip_forward")
	wild, err := net.Listen("tcp", "0.0.0.0:2222")
	if err != nil {
		t.Fatal(err)
	}
	defer wild.Close()
	go func() {
		for {
			c, err := wild.Accept()
			if err != nil {
				return
			}
			_, _ = io.WriteString(c, "the host itself")
			c.Close()
		}
	}()

	c := Config{Ranges: prefixes("10.112.0.0/12", "10.200.0.0/16"), Port: 10447, Socket: filepath.Join(t.TempDir(), "s")}
	run := func() (stop func()) {
		ready := make(chan struct{})
		stop = tunneltest.Run(t, func(ctx context.Context) error { return Run(ctx, c, func() { close(ready) }) })
		<-ready
		return stop
	}
	stopHost := run()
	var many []netip.Prefix // more than one transaction takes
	for i := range 1000 {
		many = append(many, netip.PrefixFrom(netip.AddrFrom4([4]byte{10, 200, byte(i >> 2), byte(i << 6)}), 26))
	}
	next := make(chan []netip.Prefix)
	told := make(chan error)
	stopHub := tunneltest.Run(t, func(ctx context.Context) error {
		c.Ask(ctx, slog.Default(), func(ctx context.Context, ln net.Listener, tell func([]netip.Prefix) error) error {
			go func() {
				defer context.AfterFunc(ctx, func() { ln.Close() })()
				for {
					c, err := ln.Accept()
					if err != nil {
						return
					}
					_, _ = io.WriteString(c, "hub for "+c.LocalAddr().String())
					c.Close()
				}
			}()
			for {
				select {
				case <-ctx.Done():
					return nil
				case p := <-next:
					told <- tell(p)
				}
			}
		})
		return nil
	})
	tell := func(p []netip.Prefix) {
		t.Helper()
		next <- p
		if err := <-told; err != nil {
			t.Fatal(err)
		}
	}
	want := func(addr, answer string) {
		t.Helper()
		if got := dial(addr); got != answer {
			t.Errorf("%s: %q, want %q", addr, got, answer)
		}
	}
	tell(prefixes("10.112.0.0/26"))
	want(service, "hub for "+pod)
	want(pod, "hub for "+pod)
	want("10.112.0.5:2222", "hub for 10.112.0.5:2222")
	want(c.Probe().String(), "hub for "+c.Probe().String())
	want("192.0.2.10:2222", "the host itself")
	want("10.244.0.1:2222", "the host itself")
	if got := dial("10.112.0.70:2222"); strings.HasPrefix(got, "hub") || strings.HasPrefix(got, "the host") {
		t.Errorf("a podCIDR of no edge: %q", got)
	}
	// Neither pods of this host nor others get in.
	for _, addr := range []string{service, pod, "10.112.0.5:2222"} {
		host, port, _ := net.SplitHostPort(addr)
		out, _ := exec.Command("sh", "-c", in+"timeout 2 nc "+host+" "+port+" </dev/null").CombinedOutput()
		if len(out) > 0 && (strings.Contains(string(out), "hub") || strings.Contains(string(out), "host itself")) {
			t.Errorf("a pod got to %s: %s", addr, out)
		}
	}
	tell(append(many, prefixes("10.112.1.0/26")...))
	want("10.200.249.200:1", "hub for 10.200.249.200:1")
	want("10.112.1.1:1", "hub for 10.112.1.1:1")
	tell(prefixes("10.112.1.0/26"))
	if got := dial("10.200.0.1:2222"); strings.HasPrefix(got, "hub") {
		t.Errorf("a node that is gone: %q", got)
	}

	stopHub()
	tunneltest.Eventually(t, func() bool { return strings.Contains(dial("10.112.1.1:2222"), "reset") })
	stopHost()
	if out := sh(t, "nft list tables; ip rule; ip route show table all"); strings.Contains(out, "edge-pods") || strings.Contains(out, "10447") {
		t.Errorf("left on the host:\n%s", out)
	}
	run() // and again, as after a restart
	began := time.Now()
	if got := dial(c.Probe().String()); !strings.Contains(got, "reset") || time.Since(began) > time.Second {
		t.Errorf("without a hub: %q after %s", got, time.Since(began))
	}
}
