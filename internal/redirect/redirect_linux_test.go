package redirect

import (
	"context"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/google/nftables"
	"github.com/google/nftables/expr"
	"golang.org/x/sys/unix"

	"github.com/2youio/2k8s-edge/internal/tunnel"
)

const inNamespace = "REDIRECT_TEST_NAMESPACE"

// namespace runs the calling test again as root of a network namespace of its own, whose
// default route is a dummy link. It returns false in the outer process, which then ends.
func namespace(t *testing.T) bool {
	t.Helper()
	if os.Getenv(inNamespace) != "" {
		for _, args := range []string{"link set lo up", "link add d0 type dummy", "addr add 10.9.9.1/24 dev d0",
			"link set d0 up", "route add default via 10.9.9.2",
			"addr add fd99::1/64 dev d0 nodad", "-6 route add default via fd99::2"} {
			if out, err := exec.Command("ip", strings.Fields(args)...).CombinedOutput(); err != nil {
				t.Skipf("ip %s: %v: %s", args, err, out)
			}
		}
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

func TestRedirect(t *testing.T) {
	if !namespace(t) {
		return
	}
	const port = 10446
	lns, err := Listen(port)
	if err != nil {
		t.Fatal(err)
	}
	if len(lns) != 2 {
		t.Skip("no IPv6 here") // it has to be tested somewhere: CI has it
	}
	accepted := make(chan net.Conn)
	for _, ln := range lns {
		go func() { _ = tunnel.AcceptAll(t.Context(), ln, func(c net.Conn) { accepted <- c }) }()
	}
	c := Config{Port: 10450, To: port}
	nl, err := nftables.New()
	if err != nil {
		t.Fatal(err)
	}
	// What an earlier process left on an old kernel is replaced.
	stale := c
	stale.To = 1
	for _, f := range []nftables.TableFamily{nftables.TableFamilyIPv4, nftables.TableFamilyIPv6} {
		if err := install(nl, stale, f, 0); err != nil {
			t.Fatal(err)
		}
	}
	service(t, nl)

	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	ready, done := make(chan struct{}), make(chan error, 1)
	go func() { done <- Run(ctx, c, func(bool) { close(ready) }) }()
	select {
	case <-ready:
	case err := <-done:
		t.Fatal(err)
	}

	dial := func(addr string) (netip.AddrPort, error) {
		conn, err := net.DialTimeout("tcp", addr, time.Second)
		if err != nil {
			return netip.AddrPort{}, err
		}
		defer conn.Close()
		var got net.Conn
		select {
		case got = <-accepted:
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: connected to something else", addr)
		}
		defer got.Close()
		if _, err := io.WriteString(got, "x"); err != nil {
			t.Fatal(err)
		}
		if _, err := io.ReadFull(conn, make([]byte, 1)); err != nil {
			t.Fatal(err)
		}
		return OriginalDst(got)
	}
	for _, addr := range []string{"192.0.2.7:10450", "10.9.9.1:10450", "127.0.0.1:10450", "[2001:db8::7]:10450", "[fd99::1]:10450", "[::1]:10450"} {
		if got, err := dial(addr); err != nil || got.String() != addr {
			t.Errorf("%s: arrived as %s, %v", addr, got, err)
		}
	}
	// Another port goes its own way, which here leads nowhere, and a Service with this port to its pod.
	for _, addr := range []string{"192.0.2.7:22", "[2001:db8::7]:10250", serviceIP + ":10450"} {
		if conn, err := net.DialTimeout("tcp", addr, 200*time.Millisecond); err == nil {
			conn.Close()
			t.Errorf("%s was redirected", addr)
		}
	}
	for _, ln := range lns {
		if got, err := dial(ln.Addr().String()); err == nil && got.Port() == c.Port {
			t.Errorf("a direct connection looks redirected to %s", got)
		}
	}
	// Another process cannot take or flush the table while this one lives.
	if err := install(nl, stale, nftables.TableFamilyIPv4, 0); err == nil {
		t.Error("the table was replaced")
	}
	nl.FlushRuleset()
	if err := nl.Flush(); err != nil {
		t.Fatal(err)
	}
	if got, err := dial("192.0.2.7:10450"); err != nil {
		t.Errorf("after a flush of the host's rules: %s, %v", got, err)
	}

	stop()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if list, err := nl.ListTables(); err != nil || slices.ContainsFunc(list, func(t *nftables.Table) bool { return t.Name == tableName }) {
		t.Fatalf("left behind: %v, %v", list, err)
	}
}

const serviceIP = "10.96.0.7"

// service makes a rule like kube-proxy's, at its priority: serviceIP leads to a pod of the dummy link.
func service(t *testing.T, nl *nftables.Conn) {
	t.Helper()
	tab := nl.AddTable(&nftables.Table{Name: "proxy", Family: nftables.TableFamilyIPv4})
	chain := nl.AddChain(&nftables.Chain{Name: "output", Table: tab, Type: nftables.ChainTypeNAT,
		Hooknum: nftables.ChainHookOutput, Priority: nftables.ChainPriorityNATDest})
	nl.AddRule(&nftables.Rule{Table: tab, Chain: chain, Exprs: []expr.Any{
		&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseNetworkHeader, Offset: 16, Len: 4}, // daddr
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: net.ParseIP(serviceIP).To4()},
		&expr.Immediate{Register: 1, Data: net.IPv4(10, 9, 9, 77).To4()},
		&expr.NAT{Type: expr.NATTypeDestNAT, Family: unix.NFPROTO_IPV4, RegAddrMin: 1},
	}})
	if err := nl.Flush(); err != nil {
		t.Fatal(err)
	}
}

func TestOriginalDstOfOthers(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	if _, err := OriginalDst(a); err == nil {
		t.Fatal("a pipe has an original destination")
	}
}
