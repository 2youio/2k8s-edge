package redirect

import (
	"context"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/google/nftables"
)

const inNamespace = "REDIRECT_TEST_NAMESPACE"

// namespace runs the calling test again as root of a network namespace of its own, whose
// default route is a dummy link. It returns false in the outer process, which then ends.
func namespace(t *testing.T) bool {
	t.Helper()
	if os.Getenv(inNamespace) != "" {
		for _, args := range []string{"link set lo up", "link add d0 type dummy", "addr add 10.9.9.1/24 dev d0",
			"link set d0 up", "route add default via 10.9.9.2"} {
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
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	c := Config{Range: netip.MustParsePrefix("198.18.0.0/16"), Port: 10250, To: uint16(ln.Addr().(*net.TCPAddr).Port)}
	nl, err := nftables.New()
	if err != nil {
		t.Fatal(err)
	}
	// What an earlier process left on an old kernel is replaced.
	stale := c
	stale.To = 1
	if err := install(nl, stale, 0); err != nil {
		t.Fatal(err)
	}

	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	ready, done := make(chan struct{}), make(chan error, 1)
	go func() { done <- Run(ctx, c, func() { close(ready) }) }()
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
		got, err := ln.Accept()
		if err != nil {
			t.Fatal(err)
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
	for _, addr := range []string{"198.18.0.7:10250", "198.18.255.1:10250"} {
		if got, err := dial(addr); err != nil || got.String() != addr {
			t.Errorf("%s: arrived as %s, %v", addr, got, err)
		}
	}
	// Another port and another address go their own way, which here leads nowhere.
	for _, addr := range []string{"198.18.0.7:22", "198.19.0.7:10250"} {
		if conn, err := net.DialTimeout("tcp", addr, 200*time.Millisecond); err == nil {
			conn.Close()
			t.Errorf("%s was redirected", addr)
		}
	}
	if got, err := dial(ln.Addr().String()); err == nil && c.Range.Contains(got.Addr()) {
		t.Errorf("a direct connection looks redirected to %s", got)
	}
	// Another process cannot take or flush the table while this one lives.
	if err := install(nl, stale, 0); err == nil {
		t.Error("the table was replaced")
	}
	nl.FlushRuleset()
	if err := nl.Flush(); err != nil {
		t.Fatal(err)
	}
	if got, err := dial("198.18.0.7:10250"); err != nil {
		t.Errorf("after a flush of the host's rules: %s, %v", got, err)
	}

	stop()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if list, err := nl.ListTables(); err != nil || len(list) > 0 {
		t.Fatalf("left behind: %v, %v", list, err)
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
