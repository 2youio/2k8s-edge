package podaccess

import (
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/2youio/2k8s-edge/internal/kubeapi/cache"
	"github.com/2youio/2k8s-edge/internal/pki"
	"github.com/2youio/2k8s-edge/internal/tunnel/tunneltest"
)

const inNamespace = "PODACCESS_TEST_NAMESPACE"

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

// A node with a pod that has a route of its own, as with ptp or Calico, a machine beside it in the
// site's network that sends to the pods' address through it, and what kube-proxy does for the Service.
func TestOnTheNetwork(t *testing.T) {
	if !namespace(t) {
		return
	}
	run := func(line string) {
		t.Helper()
		f := strings.Fields(line)
		if out, err := exec.Command(f[0], f[1:]...).CombinedOutput(); err != nil {
			t.Skipf("%s: %v: %s", line, err, out)
		}
	}
	// other starts a network namespace with its end of the link dev, and returns how to run in it.
	other := func(dev string) string {
		t.Helper()
		sleep := exec.Command("unshare", "--net", "sleep", "600")
		if err := sleep.Start(); err != nil {
			t.Skip(err)
		}
		t.Cleanup(func() { _ = sleep.Process.Kill(); _ = sleep.Wait() })
		pid := strconv.Itoa(sleep.Process.Pid)
		own, _ := os.Readlink("/proc/self/ns/net")
		tunneltest.Eventually(t, func() bool { // unshare has done it
			ns, err := os.Readlink("/proc/" + pid + "/ns/net")
			return err == nil && ns != own
		})
		run("ip link add " + dev + " type veth peer name eth0 netns " + pid)
		run("ip link set " + dev + " up")
		in := "nsenter --net=/proc/" + pid + "/ns/net "
		run(in + "ip link set eth0 up")
		return in
	}
	run("ip link set lo up")
	site := other("site0")
	run("ip addr add 192.0.2.10/24 dev site0")
	run("ip route add default via 192.0.2.1")
	run(site + "ip addr add 192.0.2.20/24 dev eth0")
	run(site + "ip route add 169.254.0.0/16 dev eth0") // as zeroconf has it
	pod := other("pod0")
	run("ip addr add 10.1.0.1/32 dev pod0")
	run("ip route add 10.1.0.5/32 dev pod0")
	run(pod + "ip addr add 10.1.0.5/32 dev eth0")
	run(pod + "ip route add 10.1.0.1 dev eth0")
	run(pod + "ip route add default via 10.1.0.1")
	run("nft add table ip t")
	for _, hook := range []string{"prerouting", "output"} {
		run("nft add chain ip t " + hook + " { type nat hook " + hook + " priority -100 ; }")
		run("nft add rule ip t " + hook + " ip daddr 10.96.0.1 tcp dport 443 dnat to " + DefaultListen)
	}

	a, ca := access(t, DefaultListen), testCA(t)
	a.certs = &certs{manager: &fixed{cert: issue(t, ca)}}
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan struct{})
	defer func() { stop(); <-done }()
	hello := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "hello "+r.RemoteAddr) })
	stored := func(_ cache.Identity, gvr schema.GroupVersionResource, _, _ string) (runtime.Object, error) {
		if gvr.Resource == "services" {
			return &corev1.Service{Spec: corev1.ServiceSpec{ClusterIPs: []string{"10.96.0.1"}}}, nil
		}
		return &corev1.Node{}, nil // the CNI has addresses of its own
	}
	go func() {
		defer close(done)
		a.Run(ctx, stored, nil, hello, func(ctx context.Context, ln net.Listener, srv *http.Server) error {
			context.AfterFunc(ctx, func() { srv.Close() })
			return srv.ServeTLS(ln, "", "")
		})
	}()
	caFile := tunneltest.Write(t, t.TempDir(), "ca.crt", pki.EncodeCerts(ca.Cert))
	get := func(in, url string) (string, error) {
		f := strings.Fields(in + "curl -sS -m 5 --cacert " + caFile + " " + url)
		out, err := exec.Command(f[0], f[1:]...).CombinedOutput()
		return string(out), err
	}
	var out string
	var err error
	for range 50 {
		if out, err = get("", "https://10.96.0.1/"); err == nil {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("the host's own network, as hostNetwork pods have it: %v: %s", err, out)
	}
	if out, err = get(pod, "https://10.96.0.1/"); err != nil || !strings.HasPrefix(out, "hello 10.1.0.5:") {
		t.Errorf("a pod: %v: %s", err, out)
	}
	// curl's 35 is an error in the TLS handshake: the packets arrive, and the connection is closed.
	if out, err = get(site, "-k https://"+DefaultListen+"/"); err == nil || err.(*exec.ExitError).ExitCode() != 35 {
		t.Errorf("a neighbour in the site's network: %v: %s", err, out)
	}
	run("ip link del " + linkName)
	if err := a.link.ensure(ctx, a.listen.Addr()); err != nil {
		t.Fatal(err)
	}
	if out, err = get(pod, "https://10.96.0.1/"); err != nil {
		t.Errorf("after the address was taken away and put back: %v: %s", err, out)
	}
}
