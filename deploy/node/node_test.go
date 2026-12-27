package node

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/agent"
	"github.com/2youio/2k8s-edge/internal/kubeapi/serving"
)

const token = "abcdef.0123456789abcdef"

// host is a root directory with commands that only note their arguments, and what an
// installer gives join.sh.
type host struct {
	t          *testing.T
	root, bin  string
	values     map[string]string
	env        []string
	lastOutput string
}

func newHost(t *testing.T) *host {
	if runtime.GOOS != "linux" {
		t.Skip("join.sh is for Linux")
	}
	dir := t.TempDir()
	h := &host{t: t, root: filepath.Join(dir, "root"), bin: filepath.Join(dir, "bin")}
	h.env = append(os.Environ(), "JOIN_TEST_ROOT="+h.root, "PATH="+h.bin+":"+os.Getenv("PATH"), "JOIN_TIMEOUT=2", "JOIN_TEST_MOUNTS="+filepath.Join(dir, "mounts"))
	h.write("mounts", "")
	h.command("bin/systemctl", `case "$*" in
"is-active --quiet systemd-resolved.service") exit 0 ;;
is-active*) exit 3 ;;
"restart 2k8s-kube-api.service") mkdir -p "$JOIN_TEST_ROOT/var/lib/2k8s-kube-api/pki" && echo ca >"$JOIN_TEST_ROOT/var/lib/2k8s-kube-api/pki/local-ca.crt" ;;
"restart containerd.service") [ ! -e "$JOIN_TEST_ROOT/no-containerd" ] ;;
"restart kubelet.service") [ -e "$JOIN_TEST_ROOT/no-cert" ] || { mkdir -p "$JOIN_TEST_ROOT/var/lib/kubelet/pki" && echo cert >"$JOIN_TEST_ROOT/var/lib/kubelet/pki/kubelet-client-current.pem"; } ;;
esac`)
	h.command("bin/umount", `[ ! -e "$JOIN_TEST_ROOT/busy" ]`)
	h.command("bin/crictl", "")
	h.command("in/kubelet", "echo Kubernetes v1.34.2")
	h.command("in/2k8s-kube-api", `case $1 in
version) echo 0.9.0 ;;
check-offline-writes) ! grep -q bad "$2" ;;
check)
	case "$*" in *--wait-for-node*) [ -e "$JOIN_TEST_ROOT/var/lib/kubelet/pki/kubelet-client-current.pem" ]; exit ;; esac
	[ ! -e "$JOIN_TEST_ROOT/refused" ] || { echo "the hub refuses the bootstrap token: it has expired" >&2; exit 1; } ;;
esac`)
	pem := "-----BEGIN CERTIFICATE-----\n"
	h.values = map[string]string{
		"NODE_NAME": "edge-1", "HUB_URL": "wss://hub.example:443/tunnel", "KUBELET": h.path("in/kubelet"), "KUBE_API": h.path("in/2k8s-kube-api"),
		"HUB_CA": h.write("in/hub-ca", pem+"hub"), "CLUSTER_CA": h.write("in/cluster-ca", pem+"cluster"), "TOKEN_FILE": h.write("in/token", token),
	}
	return h
}

func (h *host) path(name string) string { return filepath.Join(filepath.Dir(h.root), name) }

func (h *host) write(name, content string) string {
	h.t.Helper()
	p := h.path(name)
	if err := errors.Join(os.MkdirAll(filepath.Dir(p), 0o755), os.WriteFile(p, []byte(content), 0o755)); err != nil {
		h.t.Fatal(err)
	}
	return p
}

// command makes a script that notes its call in the log first.
func (h *host) command(name, script string) {
	h.write(name, fmt.Sprintf("#!/bin/sh\necho \"%s $*\" >>%s\n%s\n", filepath.Base(name), h.path("log"), script))
}

// run runs join.sh, with its trace on, and returns whether it succeeded.
func (h *host) run(stdin string, args ...string) bool {
	h.t.Helper()
	os.Remove(h.path("log"))
	cmd := exec.Command("sh", append([]string{"-x", "join.sh"}, args...)...)
	cmd.Env, cmd.Stdin = h.env, strings.NewReader(stdin)
	out, err := cmd.CombinedOutput()
	h.lastOutput = string(out)
	if strings.Contains(h.lastOutput+h.log(), token) {
		h.t.Fatalf("the token is in the output or in an argument:\n%s%s", out, h.log())
	}
	return err == nil
}

func (h *host) args() (args []string) {
	for k, v := range h.values {
		args = append(args, k+"="+v)
	}
	return args
}

func (h *host) join(args ...string) bool {
	h.t.Helper()
	return h.run("", append(h.args(), args...)...)
}

func (h *host) mustJoin(args ...string) {
	h.t.Helper()
	if !h.join(args...) {
		h.t.Fatal(h.lastOutput)
	}
}

func (h *host) log() string { b, _ := os.ReadFile(h.path("log")); return string(b) }

// read returns a file below the root, or "" if there is none.
func (h *host) read(name string) string {
	b, _ := os.ReadFile(filepath.Join(h.root, name))
	return string(b)
}

func (h *host) exists(name string) bool {
	_, err := os.Lstat(filepath.Join(h.root, name))
	return err == nil
}

func (h *host) link(name string) string {
	to, _ := os.Readlink(filepath.Join(h.root, "opt/2k8s-edge", name))
	return to
}

func TestJoinAFreshHost(t *testing.T) {
	h := newHost(t)
	h.mustJoin("NODE_LABELS=a.example/site=berlin", "POD_SIGNER=example.com/serving", "RELEASES_URL=https://mirror.example/x", "OFFLINE_WRITES="+h.write("in/offline-writes", "enabled: []"), "HTTPS_PROXY=http://proxy.example:3128")

	for link, want := range map[string]string{"bin/kubelet": "kubelet-v1.34.2", "bin/2k8s-kube-api": "2k8s-kube-api-0.9.0", "etc/kubelet-config": "kubelet-config-first"} {
		if got := h.link(link); got != want {
			t.Errorf("%s -> %q, want %q", link, got, want)
		}
	}
	if h.read("opt/2k8s-edge/etc/kubelet-config/config.yaml") == "" || !strings.HasSuffix(h.read("etc/2k8s-kube-api/hub-ca.crt"), "hub") ||
		!strings.HasSuffix(h.read("etc/2k8s-kube-api/cluster-ca.crt"), "cluster") || !strings.HasSuffix(h.read("etc/2k8s-kube-api/client-ca.crt"), "cluster") {
		t.Error("a file is missing")
	}
	want := `NODE_NAME=edge-1
NODE_LABELS=capability.2you.io/edge-agent=2k8s-edge,a.example/site=berlin
NODE_TAINTS=edge.2you.io/pod-cidr-pending:NoSchedule,node-role.kubernetes.io/edge:NoSchedule
RESOLV_CONF=/run/systemd/resolve/resolv.conf
HUB_URL=wss://hub.example:443/tunnel
POD_SIGNER=example.com/serving
RELEASES_URL=https://mirror.example/x
HTTPS_PROXY=http://proxy.example:3128
NO_PROXY=
`
	if got := h.read("opt/2k8s-edge/etc/node.env"); got != want {
		t.Errorf("node.env:\n%s", got)
	}
	if got := h.read("opt/2k8s-edge/etc/offline-writes.yaml"); got != "enabled: []" {
		t.Errorf("offline-writes.yaml: %q", got)
	}
	// In this order, and the check before all of it.
	last := -1
	for _, call := range []string{"2k8s-kube-api check", "systemctl daemon-reload", "systemctl enable --quiet kubelet.service 2k8s-kube-api.service",
		"systemctl restart 2k8s-kube-api.service", "systemctl restart kubelet.service"} {
		i := strings.Index(h.log(), call)
		if i <= last {
			t.Fatalf("%q is missing or too early:\n%s", call, h.log())
		}
		last = i
	}
	for _, f := range []string{"bootstrap-token", "bootstrap-kubeconfig"} {
		if h.exists("etc/2k8s-kube-api/" + f) {
			t.Errorf("%s is left", f)
		}
	}
	if st, err := os.Stat(filepath.Join(h.root, "etc/2k8s-kube-api")); err != nil || st.Mode().Perm() != 0o700 {
		t.Errorf("mode %v, %v", st, err)
	}
}

func TestJoinFromFileAndStdin(t *testing.T) {
	h := newHost(t)
	h.values["TOKEN_FILE"] = "-"
	h.values["CLIENT_CA"] = h.write("in/client-ca", "-----BEGIN CERTIFICATE-----\nclients")
	file := "# a node\n\n"
	for k, v := range h.values {
		file += k + "=" + v + "\n"
	}
	if !h.run(token+"\n", "-f", h.write("in/values", strings.TrimSuffix(file, "\n")), "NODE_NAME=edge-2") {
		t.Fatal(h.lastOutput)
	}
	if !strings.HasSuffix(h.read("etc/2k8s-kube-api/client-ca.crt"), "clients") || !strings.HasSuffix(h.read("etc/2k8s-kube-api/cluster-ca.crt"), "cluster") {
		t.Error("the clients' CA is not taken")
	}
	if !strings.Contains(h.read("opt/2k8s-edge/etc/node.env"), "NODE_NAME=edge-2\n") {
		t.Error("the later value does not win")
	}
}

func TestExpiredTokenStartsNothing(t *testing.T) {
	h := newHost(t)
	h.write("root/refused", "")
	if h.join() || !strings.Contains(h.lastOutput, "it has expired") {
		t.Fatalf("joined, or no reason given:\n%s", h.lastOutput)
	}
	if strings.Contains(h.log(), "start") || h.exists("etc/2k8s-kube-api/bootstrap-token") || h.exists("etc/systemd/system/kubelet.service") {
		t.Fatalf("something was started, or is left:\n%s", h.log())
	}
}

func TestNoCertificate(t *testing.T) {
	h := newHost(t)
	h.write("root/no-cert", "")
	if h.join() || !strings.Contains(h.lastOutput, "does not come up") {
		t.Fatal(h.lastOutput)
	}
	if !strings.Contains(h.read("etc/2k8s-kube-api/bootstrap-kubeconfig"), "tokenFile: /etc/2k8s-kube-api/bootstrap-token") ||
		h.read("etc/2k8s-kube-api/bootstrap-token") != token+"\n" {
		t.Error("the kubelet cannot go on trying")
	}
	if st, _ := os.Stat(filepath.Join(h.root, "etc/2k8s-kube-api/bootstrap-token")); st.Mode().Perm() != 0o600 {
		t.Errorf("mode of the token: %s", st.Mode())
	}
	// The units find what they name; the kubelet makes the last two.
	for _, unit := range []string{"kubelet.service", "2k8s-kube-api.service"} {
		for _, m := range regexp.MustCompile(`=(/[\w./-]+)`).FindAllStringSubmatch(h.read("etc/systemd/system/"+unit), -1) {
			if p := m[1][1:]; !h.exists(p) && p != "var/lib/kubelet/kubeconfig" && p != "var/lib/kubelet/pki" {
				t.Errorf("%s: no /%s", unit, p)
			}
		}
	}
	// The next run may bring other versions: the agent has installed none yet.
	if err := os.Remove(filepath.Join(h.root, "no-cert")); err != nil {
		t.Fatal(err)
	}
	h.command("in/kubelet", "echo Kubernetes v1.34.3")
	h.mustJoin()
	if got := h.link("bin/kubelet"); got != "kubelet-v1.34.3" {
		t.Errorf("kubelet -> %s", got)
	}
}

func TestJoinAgainKeepsWhatTheAgentInstalled(t *testing.T) {
	h := newHost(t)
	h.mustJoin()
	h.write("root/opt/2k8s-edge/bin/kubelet-v1.35.0", "")
	h.write("root/opt/2k8s-edge/etc/kubelet-config-abc/config.yaml", "")
	for link, to := range map[string]string{"bin/kubelet": "kubelet-v1.35.0", "etc/kubelet-config": "kubelet-config-abc"} {
		p := filepath.Join(h.root, "opt/2k8s-edge", link)
		if err := errors.Join(os.Remove(p), os.Symlink(to, p)); err != nil {
			t.Fatal(err)
		}
	}
	delete(h.values, "TOKEN_FILE")
	h.values["HUB_URL"] = "wss://[2001:db8::1]:443/tunnel"
	h.mustJoin()
	if h.link("bin/kubelet") != "kubelet-v1.35.0" || h.link("etc/kubelet-config") != "kubelet-config-abc" {
		t.Errorf("-> %s, %s", h.link("bin/kubelet"), h.link("etc/kubelet-config"))
	}
	if !strings.Contains(h.read("opt/2k8s-edge/etc/node.env"), "HUB_URL=wss://[2001:db8::1]:443/tunnel\n") {
		t.Error("new values are not taken")
	}

	h.values["NODE_NAME"] = "edge-2"
	if h.join() || !strings.Contains(h.lastOutput, "reset it first") {
		t.Fatalf("took another name:\n%s", h.lastOutput)
	}
}

func TestRefusesBadValues(t *testing.T) {
	for _, c := range []struct{ value, want string }{
		{"NODE_NAME=", "NODE_NAME is required"},
		{"NODE_NAME=a.b", "one lower-case DNS label"},
		{"NODE_NAME=Edge", "one lower-case DNS label"},
		{"NODE_NAME=kubernetes", "another server's name"},
		{"HUB_URL=https://hub.example", "wss://"},
		{"HUB_URL=wss://a b", "not allowed"},
		{"NODE_LABELS=a=$(id)", "not allowed"},
		{"NODE_LABELS=a=b\nHUB_URL=c", "not allowed"},
		{"HUB_CA=/none", "HUB_CA"},
		{"CLUSTER_CA=/dev/null", "CLUSTER_CA"},
		{"CLIENT_CA=/dev/null", "CLIENT_CA"},
		{"KUBELET=/bin/false", "does not run"},
		{"KUBE_API=/bin/true", "does not tell its version"},
		{"KUBELET_CONFIG=/none", "cannot read"},
		{"OFFLINE_WRITES=/none", "cannot read"},
		{"TOKEN_FILE=", "TOKEN_FILE is required"},
		{"TOKEN_FILE=/none", "cannot read"},
		{"TOKEN_FILE=/dev/null", "no bootstrap token"},
		{"TOKEN=x", "unknown key"},
		{"-x", "not KEY=value"},
		{"-f", "needs a file"},
	} {
		h := newHost(t)
		if h.join(c.value) || !strings.Contains(h.lastOutput, c.want) {
			t.Errorf("%q: want %q in\n%s", c.value, c.want, h.lastOutput)
		}
		if strings.Contains(h.log(), "start") {
			t.Errorf("%q: started something", c.value)
		}
	}
}

func TestReset(t *testing.T) {
	h := newHost(t)
	h.mustJoin()
	h.write("root/etc/other", "")
	dir := filepath.Join(h.root, "var/lib/kubelet")
	h.write("mounts", fmt.Sprintf("tmpfs / tmpfs rw 0 0\ntmpfs %[1]s/pods/a tmpfs rw 0 0\ntmpfs %[1]s/pods/a/b\\040c tmpfs rw 0 0\ntmpfs %[1]s-other tmpfs rw 0 0\n", dir))
	h.write("root/busy", "")
	if h.run("", "reset") || !h.exists("var/lib/kubelet/pki") || !h.exists("opt/2k8s-edge/bin") {
		t.Fatalf("deleted below a mount that is busy:\n%s", h.lastOutput)
	}
	if err := os.Remove(filepath.Join(h.root, "busy")); err != nil {
		t.Fatal(err)
	}
	if !h.run("", "reset") {
		t.Fatal(h.lastOutput)
	}
	var umounts []string
	for l := range strings.Lines(h.log()) {
		if to, ok := strings.CutPrefix(l, "umount "); ok {
			umounts = append(umounts, strings.TrimSpace(to))
		}
	}
	if want := []string{dir + "/pods/a/b c", dir + "/pods/a"}; !slices.Equal(umounts, want) {
		t.Errorf("unmounted %q, want %q", umounts, want)
	}
	for _, f := range []string{"var/lib/kubelet", "var/lib/2k8s-kube-api", "etc/2k8s-kube-api", "opt/2k8s-edge",
		"etc/systemd/system/kubelet.service", "etc/systemd/system/2k8s-kube-api.service", "etc/systemd/system/2k8s-kube-api-failed.service"} {
		if h.exists(f) {
			t.Errorf("%s is left", f)
		}
	}
	if !h.exists("etc/other") {
		t.Error("deleted what is not its own")
	}
	for _, call := range []string{"systemctl stop kubelet.service", "systemctl stop 2k8s-kube-api.service", "systemctl disable", "crictl"} {
		if !strings.Contains(h.log(), call) {
			t.Errorf("no %q:\n%s", call, h.log())
		}
	}
	if !h.run("", "reset") {
		t.Errorf("a second time:\n%s", h.lastOutput)
	}
	h.mustJoin()
}

// TestResetForAnotherKubelet: the pods, with their mounts, go on under it.
func TestResetForAnotherKubelet(t *testing.T) {
	h := newHost(t)
	h.mustJoin()
	h.write("root/var/lib/kubelet/pods/a/file", "")
	h.write("mounts", "tmpfs "+filepath.Join(h.root, "var/lib/kubelet")+"/pods/a tmpfs rw 0 0\n")
	if h.run("", "reset", "--bogus") {
		t.Fatal("an unknown option is taken")
	}
	before := len(h.log())
	if !h.run("", "reset", "--keep-pods") {
		t.Fatal(h.lastOutput)
	}
	if log := h.log()[before:]; strings.Contains(log, "umount") || strings.Contains(log, "crictl") {
		t.Errorf("the pods were touched:\n%s", log)
	}
	if !h.exists("var/lib/kubelet/pods/a/file") {
		t.Error("a pod's file is gone")
	}
	for _, f := range []string{"var/lib/kubelet/kubeconfig", "var/lib/kubelet/pki/kubelet-client-current.pem", "var/lib/2k8s-kube-api", "etc/2k8s-kube-api", "opt/2k8s-edge",
		"etc/systemd/system/kubelet.service"} {
		if h.exists(f) {
			t.Errorf("%s is left", f)
		}
	}
	h.mustJoin()
}

// TestResetGivesContainerdBack: before the node agent's is deleted.
func TestResetGivesContainerdBack(t *testing.T) {
	const dropin = "etc/systemd/system/" + agent.ContainerdDropin
	for _, args := range [][]string{{"reset"}, {"reset", "--keep-pods"}} {
		h := newHost(t)
		h.mustJoin()
		h.write("root/"+dropin, "[Service]\n")
		h.write("root/no-containerd", "")
		if h.run("", args...) || h.exists(dropin) || !h.exists("opt/2k8s-edge/bin") || !strings.Contains(h.lastOutput, "nothing was deleted") {
			t.Errorf("%v with a containerd that does not start:\n%s", args, h.lastOutput)
		}
		if err := os.Remove(filepath.Join(h.root, "no-containerd")); err != nil {
			t.Fatal(err)
		}
		h.write("root/"+dropin, "[Service]\n")
		if !h.run("", args...) || h.exists(dropin) || h.exists("opt/2k8s-edge") {
			t.Errorf("%v:\n%s", args, h.lastOutput)
		}
		log := h.log()
		restart := strings.LastIndex(log, "systemctl restart containerd.service")
		if stop := strings.LastIndex(log, "systemctl stop kubelet.service"); restart < stop || !strings.HasSuffix(strings.TrimSpace(log[:restart]), "systemctl daemon-reload") {
			t.Errorf("%v:\n%s", args, log)
		}
	}
}

// TestResetKeepsASymlink: the kubelet's directory is often on a volume of its own.
func TestResetKeepsASymlink(t *testing.T) {
	h := newHost(t)
	volume := filepath.Dir(h.write("volume/lost", ""))
	link := filepath.Join(h.root, "var/lib/kubelet")
	if err := errors.Join(os.MkdirAll(filepath.Dir(link), 0o755), os.Symlink(volume, link)); err != nil {
		t.Fatal(err)
	}
	h.mustJoin()
	h.write("mounts", "tmpfs "+volume+"/pods/a tmpfs rw 0 0\n")
	if !h.run("", "reset") || !strings.Contains(h.log(), "umount "+volume+"/pods/a") {
		t.Fatal(h.lastOutput)
	}
	if l, err := os.ReadDir(link); err != nil || len(l) > 0 {
		t.Errorf("left %v, %v", l, err)
	}
	h.mustJoin()
	if err := os.Rename(volume, volume+"-away"); err != nil {
		t.Fatal(err)
	}
	if h.run("", "reset") || !strings.Contains(h.lastOutput, "is its volume mounted") {
		t.Errorf("reset without the volume:\n%s", h.lastOutput)
	}
}

func TestResetRefusesOddLinks(t *testing.T) {
	for _, to := range []string{"/", "vol ume"} {
		h := newHost(t)
		if to != "/" {
			to = filepath.Dir(h.write(to+"/kept", ""))
		}
		link := filepath.Join(h.root, "var/lib/kubelet")
		if err := errors.Join(os.MkdirAll(filepath.Dir(link), 0o755), os.Symlink(to, link)); err != nil {
			t.Fatal(err)
		}
		// Were it taken all the same, these commands would do no harm.
		h.command("bin/rm", "")
		if h.run("", "reset") || !strings.Contains(h.lastOutput, "does not reset") || h.log() != "" {
			t.Errorf("%q: %s%s", to, h.lastOutput, h.log())
		}
	}
}

// TestResetWithAMountPoint has an rm that empties a directory, and cannot delete it.
func TestResetWithAMountPoint(t *testing.T) {
	h := newHost(t)
	h.mustJoin()
	h.write("bin/rm", `#!/bin/sh
for last; do :; done
case $last in
*/var/lib/kubelet) [ -e "$JOIN_TEST_ROOT/stuck" ] || /bin/rm -rf "${last:?}"/*; exit 1 ;;
esac
exec /bin/rm "$@"
`)
	h.write("root/stuck", "")
	if h.run("", "reset") || !strings.Contains(h.lastOutput, "cannot empty") {
		t.Fatalf("what is left is not said:\n%s", h.lastOutput)
	}
	if err := os.Remove(filepath.Join(h.root, "stuck")); err != nil {
		t.Fatal(err)
	}
	if !h.run("", "reset") || h.exists("etc/systemd/system/kubelet.service") {
		t.Fatal(h.lastOutput)
	}
	h.mustJoin()
}

// TestUnits checks what the units need of join.sh and of each other.
func TestUnits(t *testing.T) {
	read := func(name string) string {
		b, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	script := read("join.sh")
	for _, unit := range []string{"kubelet.service", "2k8s-kube-api.service"} {
		for _, m := range regexp.MustCompile(`\$\{(\w+)\}`).FindAllStringSubmatch(read(unit), -1) {
			if !strings.Contains(script, "\n"+m[1]+"=") {
				t.Errorf("%s uses %s, which is not in node.env", unit, m[1])
			}
		}
	}
	for _, unit := range strings.Fields(regexp.MustCompile(`(?m)^units='(.*)'$`).FindStringSubmatch(script)[1]) {
		if _, err := Files.ReadFile(unit); err != nil {
			t.Errorf("the node agent does not get it: %v", err)
		}
	}
	for _, m := range regexp.MustCompile(`(?m)^OnFailure=(.*)$`).FindAllStringSubmatch(read("2k8s-kube-api.service"), -1) {
		read(m[1])
	}
	var c struct {
		Kind               string
		ServerTLSBootstrap bool
		RotateCertificates bool
		Authentication     struct{ X509 struct{ ClientCAFile string } }
	}
	if err := yaml.Unmarshal([]byte(read("kubelet-config.yaml")), &c); err != nil {
		t.Fatal(err)
	}
	if c.Kind != "KubeletConfiguration" || !c.ServerTLSBootstrap || !c.RotateCertificates || c.Authentication.X509.ClientCAFile != "/etc/2k8s-kube-api/client-ca.crt" {
		t.Errorf("%+v", c)
	}
}

// TestNames checks the names and paths that these files share with the Go code.
func TestNames(t *testing.T) {
	for file, want := range map[string][]string{
		"join.sh": {"NODE_LABELS=" + edgev1.LabelEdgeAgent + "=" + edgev1.EdgeAgent2k8sEdge + "$", "NODE_TAINTS=" + edgev1.TaintPodCIDRPending + ":NoSchedule$",
			"NODE_TAINTS='" + edgev1.LabelEdgeRole + ":NoSchedule'", agent.RollbackTimer + ".timer", "/pki/" + serving.LocalCAFile},
		"kubelet.service":              {"$" + agent.ArgsVariable + "\n"},
		"2k8s-kube-api-failed.service": {" " + agent.RollbackCommand + " --" + agent.DirFlag + "="},
		"bootstrap-rbac.yaml":          {"name: " + edgev1.BootstrapGroup + "\n", "name: " + edgev1.NodesGroup + "\n"},
	} {
		b, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, w := range want {
			if !strings.Contains(string(b), w) {
				t.Errorf("%s has no %q", file, w)
			}
		}
	}
	socket := regexp.MustCompile(`unix://[\w./-]+`)
	script, _ := os.ReadFile("join.sh")
	config, _ := os.ReadFile("kubelet-config.yaml")
	if a, b := socket.Find(script), socket.Find(config); len(a) == 0 || string(a) != string(b) {
		t.Errorf("containerd at %q and %q", a, b)
	}
}

// TestResetFromTheHost runs the join.sh that the node agent has put into what a reset deletes.
func TestResetFromTheHost(t *testing.T) {
	h := newHost(t)
	h.mustJoin()
	b, err := Files.ReadFile("join.sh")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", h.write("root/opt/2k8s-edge/share-x/join.sh", string(b)), "reset")
	cmd.Env = h.env
	if out, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(out), "this host is reset") {
		t.Fatalf("%v %s", err, out)
	}
	if h.exists("opt/2k8s-edge") || h.exists("etc/systemd/system/kubelet.service") {
		t.Error("something is left")
	}
}

// TestAgentKnowsTheTree has the node agent read what join.sh has installed.
func TestAgentKnowsTheTree(t *testing.T) {
	h := newHost(t)
	h.mustJoin()
	a := agent.Agent{Version: "0.9.0", Dir: filepath.Join(h.root, "opt/2k8s-edge")}
	got, err := a.Running()
	if want := (edgev1.Versions{Kubelet: "v1.34.2", KubeAPI: "0.9.0"}); err != nil || got != want {
		t.Errorf("%+v, %v", got, err)
	}
}

// TestJoinAgainEndsAChange: what the node agent has not finished must not undo the join later.
func TestJoinAgainEndsAChange(t *testing.T) {
	h := newHost(t)
	h.mustJoin()
	if strings.Contains(h.log(), "rollback") {
		t.Errorf("on a fresh host:\n%s", h.log())
	}
	h.mustJoin("RELEASES_URL=https://mirror.example")
	if back, start := strings.Index(h.log(), "2k8s-kube-api rollback"), strings.Index(h.log(), "restart 2k8s-kube-api.service"); back < 0 || back > start {
		t.Errorf("not before the start:\n%s", h.log())
	}
	if h.run("", append(h.args(), "RELEASES_URL=http://mirror.example")...) || !strings.Contains(h.lastOutput, "must start with https://") {
		t.Errorf("a mirror without TLS: %s", h.lastOutput)
	}
	for _, url := range []string{"https://x/%zz", "https:///x", "https://x:port/", "https://x%41/"} {
		if h.run("", append(h.args(), "RELEASES_URL="+url)...) || !strings.Contains(h.lastOutput, "not a URL") {
			t.Errorf("%s: %s", url, h.lastOutput)
		}
	}
	h.mustJoin("RELEASES_URL=https://[2001:db8::1]:8443/a%20b/c")
}

func TestJoinWithBadOfflineWrites(t *testing.T) {
	h := newHost(t)
	if h.join("OFFLINE_WRITES="+h.write("in/offline-writes", "bad")) || !strings.Contains(h.lastOutput, "is not valid") || h.exists("opt") {
		t.Errorf("%s", h.lastOutput)
	}
}

// TestRejoinKeepsOfflineWrites: a join with the values in node.env, as for another hub address, has no file.
func TestRejoinKeepsOfflineWrites(t *testing.T) {
	h := newHost(t)
	given := h.write("in/offline-writes", "enabled: []")
	h.mustJoin("OFFLINE_WRITES=" + given)
	if err := os.Remove(given); err != nil { // convert.sh's is temporary
		t.Fatal(err)
	}
	const file = "opt/2k8s-edge/etc/offline-writes.yaml"
	h.mustJoin("-f", filepath.Join(h.root, "opt/2k8s-edge/etc/node.env"), "HUB_URL=wss://hub.example:10443/tunnel")
	if got := h.read(file); got != "enabled: []" {
		t.Errorf("%q", got)
	}
	h.mustJoin("OFFLINE_WRITES=" + filepath.Join(h.root, file)) // onto itself
	if got := h.read(file); got != "enabled: []" {
		t.Errorf("onto itself: %q", got)
	}
}
