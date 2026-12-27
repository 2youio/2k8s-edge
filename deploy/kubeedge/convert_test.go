package kubeedge

import (
	"cmp"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/2youio/2k8s-edge/internal/agent"
)

const (
	token = "abcdef.0123456789abcdef"
	work  = "var/lib/2k8s-edge-convert"
	pem   = "-----BEGIN CERTIFICATE-----\n"

	// The node agent's, for another containerd.
	dropin        = "etc/systemd/system/" + agent.ContainerdDropin
	dropinOfAgent = "# host: /usr/bin/containerd --config /etc/containerd/config.toml\n[Service]\n"
)

// systemctl keeps the state of units in files, and goes by their guards as systemd does. It
// notes when both sides run, and with a number in "crash" the machine stops at that command.
const systemctl = `#!/bin/sh
R=$CONVERT_TEST_ROOT s=$R/state
echo "systemctl $*" >>$R/calls
crash
may_start() {
	any= one=
	for f in $R/etc/systemd/system/$1.d/*.conf; do
		[ -e "$f" ] || continue
		while IFS= read -r l; do
			c=${l#ConditionPathExists=}
			[ "$c" != "$l" ] || continue
			t=; case $c in '|'*) t=1 c=${c#|} any=1 ;; esac
			case $c in '!'*) [ ! -e "$R${c#!}" ] ;; *) [ -e "$R$c" ] ;; esac && r=1 || r=
			if [ -n "$t" ]; then [ -z "$r" ] || one=1; elif [ -z "$r" ]; then return 1; fi
		done <"$f"
	done
	[ -z "$any" ] || [ -n "$one" ]
}
start() {
	[ $1 != containerd.service ] || { driver >$s/driver; : >$s/active-$1; return; }
	case $1 in edgecore.service) f=$(cat $s/fragment) ;; *) f=/etc/systemd/system/$1 ;; esac
	[ -e "$R$f" ] || [ -e "$R/etc/systemd/system/$1" ] || exit 5
	may_start $1 || return 0
	for f in $R/etc/systemd/system/$1.d/*.conf; do
		[ ! -e "$f" ] || eval "$(sed -n 's/^ExecStartPre=-//p' "$f")"
	done
	[ ! -e $s/broken-$1 ] || return 0
	case $1 in edgecore.service) [ "$(cat $s/driver)" = "$(cat $s/edgecore-driver)" ] || return 0 ;;
	kubelet.service) [ "$(cat $s/driver)" = systemd ] || return 0 ;;
	esac
	case $1 in edgecore.service | kubelet.service) # each refuses the state of the other
		f=$R/var/lib/kubelet/cpu_manager_state
		[ ! -e $f ] || [ "$(cat $f)" = $1 ] || return 0
		echo $1 >$f ;;
	esac
	: >$s/active-$1
	case $1 in
	edgecore.service) [ -e $R/var/lib/kubeedge/db/edge.db ] || echo new >$R/var/lib/kubeedge/db/edge.db ;;
	2k8s-kube-api.service) mkdir -p $R/var/lib/2k8s-kube-api/pki && echo ca >$R/var/lib/2k8s-kube-api/pki/local-ca.crt ;;
	kubelet.service) mkdir -p $R/var/lib/kubelet/pki $R/etc/cni/net.d && echo x >$R/etc/cni/net.d/10-2k8s-edge.conflist && : >$s/link-dummy-edge-dns && echo cert >$R/var/lib/kubelet/pki/kubelet-client-current.pem ;;
	esac
	if [ -e $s/active-edgecore.service ] && { [ -e $s/active-kubelet.service ] || [ -e $s/active-2k8s-kube-api.service ]; }; then
		echo "both run" >>$R/calls
	fi
}
driver() {
	$R/usr/bin/containerd --config $R/etc/containerd/config.toml config dump | grep -q 'SystemdCgroup = false' && echo cgroupfs || echo systemd
}
cmd=$1; shift
case $* in *--wait*) echo "Failed to connect to bus: No such file or directory" >&2; exit 1 ;; esac # there is no D-Bus
units=; for a in "$@"; do case $a in -*) ;; *) units="$units $a" ;; esac; done
case $cmd in
is-active) [ -e "$s/active-${units# }" ] ;;
stop) for u in $units; do rm -f "${s:?}/active-$u"; done ;;
enable) for u in $units; do : >$s/enabled-$u; done ;;
disable) for u in $units; do rm -f "${s:?}/enabled-$u"; done ;;
restart | start)
	case $units in *2k8s-edge-convert.service)
		[ ! -e $s/no-start ] || { echo "Unit is masked." >&2; exit 1; }
		f=$R/run/systemd/system/2k8s-edge-convert.service
		$(sed -n 's/^ExecStart=//p' $f); r=$?
		SERVICE_RESULT=exit-code $(sed -n 's/^ExecStopPost=//p' $f)
		exit $r ;;
	esac
	for u in $units; do start $u; done ;;
show)
	case $* in *containerd.service*)
		[ ! -e $R/usr/bin/containerd ] || echo "ExecStart={ path=/usr/bin/containerd ; argv[]=/usr/bin/containerd ; ignore_errors=no ; pid=1 }"
		exit 0 ;;
	esac
	[ -e "$R$(cat $s/fragment)" ] && f=$(cat $s/fragment) || f=
	[ -n "$f" ] || [ ! -e $R/etc/systemd/system/edgecore.service ] || f=/etc/systemd/system/edgecore.service
	case $* in
	*ActiveState*) echo "ActiveState=$(cat $s/switch 2>/dev/null || echo inactive)" ;;
	*FragmentPath*) echo "FragmentPath=$f" ;;
	*ExecStart*) echo "ExecStart={ path=/usr/local/bin/edgecore ; argv[]=/usr/local/bin/edgecore $(cat $s/args) ; ignore_errors=no ; pid=1 }" ;;
	esac ;;
esac
`

// crash is a power cut at the n-th command: nothing of the script goes on.
const crash = `#!/bin/sh
f=$CONVERT_TEST_ROOT/crash
[ -e $f ] || exit 0
n=$(($(cat $f) - 1))
echo $n >$f
[ $n -gt 0 ] || { rm -f $f; kill -9 0; }
`

const kubeAPI = `#!/bin/sh
R=$CONVERT_TEST_ROOT
echo "2k8s-kube-api $*" >>$R/calls
crash
case "$*" in
version) echo 0.9.0 ;;
fetch*) [ ! -e $R/no-release ] || { echo "HTTP 404" >&2; exit 1; }
	for a in "$@"; do case $a in --dir=*) d=${a#--dir=}/bin ;; esac; done
	[ -e $d/2k8s-kube-api-0.9.0 ] || exit 1
	[ ! -e $d/kubelet-v1.34.2 ] || { echo "kubelet was there" >>$R/calls; exit 0; }
	echo downloads >>$R/calls
	cp $R/../kubelet $d/kubelet-v1.34.2 ;;
*--ready-as*) [ ! -e $R/not-ready ] || { echo "the Node is not Ready: no CNI" >&2; exit 1; } ;;
*" --for-kubelet=v1.34.2") [ ! -e $R/too-old ] || { echo "containerd is too old for the kubelet v1.34.2" >&2; exit 1; }
	[ ! -e $R/refused ] || { echo "the hub refuses the bootstrap token" >&2; exit 1; } ;;
esac
`

// ip keeps the DNS's link in a file; the kubelet's start makes it.
const ip = `#!/bin/sh
l=$CONVERT_TEST_ROOT/state/link-$3
case $2 in show) [ -e "$l" ] ;; delete) rm "$l" ;; esac
`

// containerd prints what it makes of a config: its defaults, unless that has runtimes.
const containerd = `#!/bin/sh
[ ! -e "$2.broken" ] || { echo "bad TOML" >&2; exit 1; }
imports=$(dirname $2)/import.toml
if [ -e $imports ]; then cat $imports
elif grep -q '\.runtimes\.' "$2"; then cat "$2"
else cat <<END
version = 3
[plugins.'io.containerd.cri.v1.runtime'.containerd]
  default_runtime_name = 'runc'
  [plugins.'io.containerd.cri.v1.runtime'.containerd.runtimes]
    [plugins.'io.containerd.cri.v1.runtime'.containerd.runtimes.runc]
      runtime_type = 'io.containerd.runc.v2'
      [plugins.'io.containerd.cri.v1.runtime'.containerd.runtimes.runc.options]
        SystemdCgroup = false
END
fi
`

// ctr knows the containers of moby from a file.
const ctr = `#!/bin/sh
case $* in
namespaces*) echo k8s.io; echo moby ;;
"-n moby containers list -q") cat $CONVERT_TEST_ROOT/moby 2>/dev/null || : ;;
*) exit 1 ;;
esac
`

type host struct {
	t         *testing.T
	base      string
	root, bin string
	out       string
	crashes   bool // then the script may end without a result
	id        string
	code      int
	state     string
	timeout   time.Duration // of the switch
}

func newHost(t *testing.T) *host {
	if runtime.GOOS != "linux" {
		t.Skip("convert.sh is for Linux")
	}
	h := &host{t: t, base: t.TempDir(), timeout: 20 * time.Minute}
	h.root, h.bin = filepath.Join(h.base, "root"), filepath.Join(h.base, "bin")
	for name, script := range map[string]string{"systemctl": systemctl, "crash": crash,
		"crictl": "#!/bin/sh\necho crictl >>$CONVERT_TEST_ROOT/calls\n", "sync": "#!/bin/sh\ncrash\n", "ip": ip, "ctr": ctr,
		"openssl": "#!/bin/sh\nfor f; do :; done\n! grep -q ended $f\n"} {
		h.write("bin/"+name, script)
	}
	h.write("kubelet", kubelet)
	h.write("values/2k8s-kube-api", kubeAPI)
	h.write("values/hub-ca.crt", pem+"hub")
	h.write("values/cluster-ca.crt", pem+"cluster")
	h.write("values/offline-writes.yaml", "enabled: []")
	h.write("values/SHA256SUMS", fmt.Sprintf("%x  2k8s-kube-api-0.9.0-linux-amd64\n%x  kubelet-v1.34.2-linux-amd64\n", sha256.Sum256([]byte(kubeAPI)), sha256.Sum256([]byte(kubelet))))
	h.write("values/values", values)
	for _, f := range []string{"convert.sh", "../node/join.sh", "../node/kubelet-config.yaml", "../node/kubelet.service", "../node/2k8s-kube-api.service", "../node/2k8s-kube-api-failed.service"} {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		h.write("scripts/"+filepath.Base(f), string(b))
	}
	for name, content := range map[string]string{
		"etc/kubeedge/edgecore.service": "[Service]\n", "etc/kubeedge/certs/server.crt": "cert", "usr/local/bin/edgecore": "edgecore",
		"etc/kubeedge/config/edgecore.yaml": edgecoreConfig, "var/lib/kubeedge/db/edge.db": "pods",
		"usr/bin/containerd": containerd, "state/driver": "cgroupfs", "state/edgecore-driver": "cgroupfs", "state/enabled-containerd.service": "",
		"var/lib/kubelet/cpu_manager_state": "edgecore.service", "var/lib/kubelet/pods/a/etc-hosts": "",
		"state/fragment": "/etc/kubeedge/edgecore.service", "state/args": "", "state/active-edgecore.service": "", "state/enabled-edgecore.service": "",
	} {
		h.write("root/"+name, content)
	}
	return h
}

func (h *host) path(name string) string { return filepath.Join(h.root, name) }

func (h *host) write(name, content string) {
	h.t.Helper()
	p := filepath.Join(h.base, name)
	// A process that another test forks meanwhile has the file open until its exec: "text file busy".
	syscall.ForkLock.RLock()
	defer syscall.ForkLock.RUnlock()
	if err := errors.Join(os.MkdirAll(filepath.Dir(p), 0o755), os.WriteFile(p, []byte(content), 0o755)); err != nil {
		h.t.Fatal(err)
	}
}

const edgecoreConfig = "database:\n  dataSource: /var/lib/kubeedge/db/edge.db\nmodules:\n  edged:\n    hostnameOverride: edge-1\n"

func (h *host) read(name string) string { b, _ := os.ReadFile(h.path(name)); return string(b) }

func (h *host) exists(name string) bool { _, err := os.Lstat(h.path(name)); return err == nil }

func (h *host) remove(name string) {
	h.t.Helper()
	if err := os.RemoveAll(h.path(name)); err != nil {
		h.t.Fatal(err)
	}
}

// run starts a switch with a new id, and returns why it failed.
func (h *host) run(to string) string {
	h.t.Helper()
	h.id = fmt.Sprintf("%s/%d", to, time.Now().UnixNano())
	return h.runAgain(to)
}

// runAgain starts it with the id of before. The stand-in for systemctl returns when the switch has ended.
func (h *host) runAgain(to string) string {
	h.t.Helper()
	h.remove("calls")
	return h.call("start", to, "-f", filepath.Join(h.base, "values/values"), "--id", h.id, "--until", strconv.FormatInt(time.Now().Add(h.timeout).Unix(), 10))
}

func (h *host) check(to string) string {
	h.t.Helper()
	h.remove("calls")
	return h.call("check", to, "-f", filepath.Join(h.base, "values/values"))
}

// call runs the script, and returns its reason if the exit code is not 0.
func (h *host) call(args ...string) string {
	h.t.Helper()
	cmd := exec.Command("sh", append([]string{filepath.Join(h.base, "scripts/convert.sh")}, args...)...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} // for the crash
	cmd.Env = append(os.Environ(), "PATH="+h.bin+":"+os.Getenv("PATH"), "CONVERT_TEST_ROOT="+h.root, "JOIN_TEST_ROOT="+h.root, "CONVERT_TEST_STEADY=0")
	cmd.Stdin = strings.NewReader(token + "\n")
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	_ = cmd.Run()
	h.code = cmd.ProcessState.ExitCode()
	h.out = stdout.String() + stderr.String()
	if strings.Contains(h.out+h.read("calls")+h.read(work+"/log"), token) {
		h.t.Fatalf("the token is in the output or in an argument:\n%s", h.out)
	}
	if strings.Contains(h.read("calls"), "both run") {
		h.t.Fatalf("both sides ran at a time:\n%s", h.read("calls"))
	}
	if h.crashes {
		return "crashed"
	}
	got := map[string]string{}
	for l := range strings.Lines(stdout.String()) {
		k, v, _ := strings.Cut(strings.TrimSuffix(l, "\n"), "=")
		got[k] = v
	}
	h.state = got["state"]
	states := map[string]int{"checked": 0, "done": 0, "none": 2, "refused": 2, "failed": 3, "running": 4}
	if want, ok := states[h.state]; !ok || want != h.code && (h.state != "failed" || h.code != 1) {
		h.t.Fatalf("exit code %d with\n%s", h.code, h.out)
	}
	if h.code > 0 {
		return cmp.Or(got["reason"], h.state+" "+got["phase"])
	}
	return ""
}

func (h *host) must(mode string) {
	h.t.Helper()
	if msg := h.run(mode); msg != "" {
		h.t.Fatalf("%s: %s\n%s\n%s", mode, msg, h.out, h.read("calls"))
	}
}

func (h *host) active(unit string) bool { return h.exists("state/active-" + unit + ".service") }

// side returns which of the two the host runs, and fails if that is both, neither or half.
func (h *host) side() string {
	h.t.Helper()
	old, kubelet, api := h.active("edgecore"), h.active("kubelet"), h.active("2k8s-kube-api")
	if old == kubelet || kubelet != api {
		h.t.Fatalf("edgecore runs: %t, kubelet: %t, 2k8s-kube-api: %t\n%s\n%s", old, kubelet, api, h.out, h.read("calls"))
	}
	if old {
		return "edgecore"
	}
	return "2k8s-edge"
}

// settled checks that a host has what one side needs and nothing that would wake the other.
func (h *host) settled(side string) {
	h.t.Helper()
	if got := h.side(); got != side {
		h.t.Fatalf("runs %s, not %s:\n%s", got, side, h.out)
	}
	if h.exists(work+"/files") || h.exists("run/2k8s-edge-convert.token") || h.exists(work+"/reason") || h.exists(work+"/unsettled") {
		h.t.Error("the token or the reason is left")
	}
	h.reboot()
	if got := h.side(); got != side {
		h.t.Fatalf("runs %s after a reboot, not %s", got, side)
	}
	if side == "edgecore" {
		for _, f := range []string{"opt/2k8s-edge", "etc/2k8s-kube-api", "etc/systemd/system/kubelet.service", "etc/systemd/system/edgecore.service.d",
			"etc/systemd/system/kubelet.service.d", "var/lib/kubelet/pki/kubelet-client-current.pem", "state/enabled-kubelet.service", "etc/cni/net.d/10-2k8s-edge.conflist", "state/link-dummy-edge-dns"} {
			if h.exists(f) {
				h.t.Errorf("%s is left", f)
			}
		}
	} else if h.exists("etc/systemd/system/kubelet.service.d") || h.exists("state/enabled-edgecore.service") {
		h.t.Error("the kubelet still has a guard, or edgecore would start")
	}
	if h.exists("etc/containerd/config.toml.2k8s-edge") || side == "edgecore" && h.exists(work+"/containerd") {
		h.t.Error("the other config of containerd is left")
	}
	if !h.exists("var/lib/kubelet/pods/a/etc-hosts") || strings.Contains(h.read("calls"), "crictl") {
		h.t.Error("the pods were touched")
	}
}

// reboot empties /run and starts what is enabled, as far as the guards let it.
func (h *host) reboot() {
	h.t.Helper()
	h.remove("run")
	files, _ := filepath.Glob(h.path("state/active-*"))
	for _, f := range files {
		h.remove(strings.TrimPrefix(f, h.root+"/"))
	}
	enabled, _ := filepath.Glob(h.path("state/enabled-*"))
	slices.Sort(enabled) // containerd first
	for _, f := range enabled {
		cmd := exec.Command(filepath.Join(h.bin, "systemctl"), "start", strings.TrimPrefix(filepath.Base(f), "enabled-"))
		cmd.Env = append(os.Environ(), "PATH="+h.bin+":"+os.Getenv("PATH"), "CONVERT_TEST_ROOT="+h.root)
		if out, err := cmd.CombinedOutput(); err != nil {
			h.t.Fatalf("%s: %v %s", f, err, out)
		}
	}
}

var sideAfter = map[string]string{"2k8s-edge": "2k8s-edge", "kubeedge": "edgecore"}

const kubelet = "#!/bin/sh\necho Kubernetes v1.34.2\n"

const values = `# as for join.sh
NODE_NAME=edge-1
HUB_URL=wss://hub.example:443/tunnel
HUB_CA=hub-ca.crt
CLUSTER_CA=cluster-ca.crt
KUBE_API=2k8s-kube-api
SUMS=SHA256SUMS
KUBELET_VERSION=v1.34.2
NODE_LABELS=topology.2you.io/site=berlin
RELEASES_URL=https://mirror.example
OFFLINE_WRITES=offline-writes.yaml
`

func TestConvertAndRevert(t *testing.T) {
	h := newHost(t)
	h.must("2k8s-edge")
	h.settled("2k8s-edge")
	if env := h.read("opt/2k8s-edge/etc/node.env"); !strings.Contains(env, "NODE_NAME=edge-1\n") || !strings.Contains(env, "site=berlin\n") || !strings.Contains(env, "RELEASES_URL=https://mirror.example\n") {
		t.Errorf("node.env:\n%s", env)
	}
	if got := h.read("opt/2k8s-edge/etc/offline-writes.yaml"); got != "enabled: []" {
		t.Errorf("offline-writes.yaml: %q", got)
	}
	// As if KubeEdge's files had been cleaned up.
	h.remove("etc/kubeedge")
	h.remove("usr/local/bin/edgecore")
	h.must("kubeedge")
	h.settled("edgecore")
	if h.read("usr/local/bin/edgecore") != "edgecore" || h.read("etc/kubeedge/certs/server.crt") != "cert" {
		t.Error("edgecore's files are not back")
	}
	if h.read("var/lib/kubeedge/db/edge.db") == "pods" {
		t.Error("edgecore starts with the pods of before the conversion")
	}
	h.must("2k8s-edge")
	h.settled("2k8s-edge")
}

const runtimes = `# ours
version = 2
[plugins."io.containerd.grpc.v1.cri".registry]
  config_path = "/etc/containerd/certs.d"
[plugins."io.containerd.grpc.v1.cri".containerd.runtimes.runc] # the default
  runtime_type = "io.containerd.runc.v2"
  [plugins."io.containerd.grpc.v1.cri".containerd.runtimes.runc.options]
    BinaryName = "/usr/sbin/runc"
    SystemdCgroup = false
[plugins."io.containerd.grpc.v1.cri".containerd.runtimes.nvidia]
  runtime_type = "io.containerd.runc.v2"
[plugins."io.containerd.grpc.v1.cri".containerd.runtimes.kata]
  runtime_type = "io.containerd.kata.v2"
[proxy_plugins]
`

func TestCgroupDriver(t *testing.T) {
	const config = "etc/containerd/config.toml"
	for name, before := range map[string]string{"no config": "", "comments": "# nothing\n", "runtimes": runtimes} {
		t.Run(name, func(t *testing.T) {
			head, _, _ := strings.Cut(before, "[")
			h := newHost(t)
			if before != "" {
				h.write("root/"+config, before)
			}
			h.must("2k8s-edge")
			h.settled("2k8s-edge")
			got := h.read(config)
			if strings.Contains(got, "= false") || !strings.HasPrefix(got, head) {
				t.Errorf("config:\n%s", got)
			}
			if name == "runtimes" && (strings.Count(got, "SystemdCgroup = true") != 2 || !strings.Contains(got, "/usr/sbin/runc") || !strings.Contains(got, "certs.d")) {
				t.Errorf("config:\n%s", got)
			}
			h.must("kubeedge")
			h.settled("edgecore")
			if h.read(config) != before || h.exists(config) != (before != "") {
				t.Errorf("not the config of before:\n%s", h.read(config))
			}
			h.must("2k8s-edge")
			// A change since then outlives the way back.
			h.write("root/"+config, h.read(config)+"[debug]\n")
			h.write("root/not-ready", "")
			h.run("kubeedge")
			h.remove("not-ready")
			h.settled("2k8s-edge")
			h.must("kubeedge")
			h.settled("edgecore")
			if got := h.read(config); !strings.Contains(got, "[debug]\n") || strings.Contains(got, "= true") {
				t.Errorf("config:\n%s", got)
			}
		})
	}
}

// TestRevertGivesContainerdBack: edgecore gets the host's own, and 2k8s-edge the node agent's if the way back fails.
func TestRevertGivesContainerdBack(t *testing.T) {
	for _, driver := range []string{"systemd", "cgroupfs"} { // with cgroupfs the config changes too
		h := newHost(t)
		if driver == "systemd" {
			h.write("root/etc/containerd/config.toml", strings.Replace(runtimes, "SystemdCgroup = false", "SystemdCgroup = true", 1))
		}
		h.write("root/state/edgecore-driver", driver)
		h.must("2k8s-edge")
		h.write("root/"+dropin, dropinOfAgent)
		h.write("root/not-ready", "")
		h.run("kubeedge")
		h.settled("2k8s-edge")
		if h.read(dropin) != dropinOfAgent || h.exists(work+"/containerd/dropin") || !strings.Contains(h.read("calls"), "restart containerd") {
			t.Errorf("%s, a failed revert:\n%s", driver, h.read("calls"))
		}
		h.remove("not-ready")
		h.must("kubeedge")
		calls := h.read("calls")
		if back, start := strings.Index(calls, "restart containerd"), strings.Index(calls, "start edgecore"); back < 0 || back > start || strings.Count(calls, "restart containerd") != 1 {
			t.Errorf("%s:\n%s", driver, calls)
		}
		h.settled("edgecore")
		if h.exists(filepath.Dir(dropin)) {
			t.Error("the drop-in is left")
		}
	}
}

func TestCgroupDriverIsRight(t *testing.T) {
	h := newHost(t)
	h.write("root/etc/containerd/config.toml", `version = 2
[plugins."io.containerd.grpc.v1.cri".containerd.runtimes.runc]
  runtime_type = "io.containerd.runc.v2"
  [plugins."io.containerd.grpc.v1.cri".containerd.runtimes.runc.options]
    SystemdCgroup = true
`)
	h.write("root/state/driver", "systemd")
	h.write("root/state/edgecore-driver", "systemd")
	h.write("root/moby", "a")
	h.must("2k8s-edge")
	if strings.Contains(h.read("calls"), "restart containerd") {
		t.Error("containerd was restarted for nothing")
	}
	h.settled("2k8s-edge")
	h.must("kubeedge")
	h.settled("edgecore")
}

func TestCgroupDriverRefused(t *testing.T) {
	t.Parallel()
	for want, prepare := range map[string]func(*host){
		"containers of others, in the namespace moby": func(h *host) { h.write("root/moby", "a") },
		"cannot give containerd the cgroup driver systemd in /etc/containerd/config.toml": func(h *host) {
			h.write("root/etc/containerd/import.toml", runtimes)
		},
		"cannot tell the cgroup driver of containerd: bad TOML": func(h *host) { h.write("root/etc/containerd/config.toml.broken", "") },
		"no containerd.service":                                 func(h *host) { h.remove("usr/bin/containerd") },
	} {
		t.Run(want, func(t *testing.T) {
			h := newHost(t)
			h.write("root/etc/containerd/config.toml", runtimes)
			prepare(h)
			if msg := h.run("2k8s-edge"); !strings.Contains(msg, want) || strings.Contains(h.read("calls"), "systemctl stop") || h.read("etc/containerd/config.toml") != runtimes {
				t.Errorf("%q", msg)
			}
			if h.side() != "edgecore" || h.exists("etc/containerd/config.toml.2k8s-edge") {
				t.Error("something was changed")
			}
		})
	}
}

func TestSwitchDoesNotStart(t *testing.T) {
	h := newHost(t)
	h.write("root/state/no-start", "")
	if msg := strings.TrimSpace(h.run("2k8s-edge")); msg != "the switch did not start: Unit is masked." {
		t.Errorf("%q", msg)
	}
	if h.side() != "edgecore" || h.exists(work+"/files") {
		t.Error("something is left")
	}
}

func TestFailuresGoBack(t *testing.T) {
	const notReady = "the node does not become Ready: the Node is not Ready: no CNI"
	for _, c := range []struct {
		files, mode, want string
		untouched         bool
	}{
		{"no-release", "2k8s-edge", "download: HTTP 404", true},
		{"refused", "2k8s-edge", "this host cannot join: the hub refuses the bootstrap token", true},
		{"too-old", "2k8s-edge", "this host cannot join: containerd is too old for the kubelet v1.34.2", true},
		{"not-ready", "2k8s-edge", notReady, false},
		{"not-ready state/broken-kubelet.service", "2k8s-edge", notReady, false},
		{"not-ready", "kubeedge", notReady, false},
	} {
		t.Run(c.mode+" "+c.files, func(t *testing.T) {
			t.Parallel()
			h := newHost(t)
			side := "edgecore"
			if c.mode == "kubeedge" {
				h.must("2k8s-edge")
				side = "2k8s-edge"
			}
			for _, f := range strings.Fields(c.files) {
				h.write("root/"+f, "")
			}
			if msg := h.run(c.mode); !strings.HasPrefix(msg, c.want) || (h.code == 2) != c.untouched {
				t.Errorf("%q", msg)
			}
			if c.untouched && strings.Contains(h.read("calls"), "systemctl stop") {
				t.Error("edgecore was stopped for nothing")
			}
			for _, f := range strings.Fields(c.files) {
				h.remove(f)
			}
			h.settled(side)
			h.must(c.mode)
		})
	}
}

func TestMissingFiles(t *testing.T) {
	for file, want := range map[string]string{"../values/SHA256SUMS": "SUMS: cannot read", "../values/hub-ca.crt": "HUB_CA: cannot read", "../values/values": "cannot read",
		"../scripts/kubelet.service": "there is no kubelet.service in", "var/lib/kubeedge/db/edge.db": "no database /var/lib/kubeedge/db/edge.db"} {
		t.Run(want, func(t *testing.T) {
			t.Parallel()
			h := newHost(t)
			h.remove(file)
			if msg := h.run("2k8s-edge"); !strings.Contains(msg, want) || strings.Contains(h.read("calls"), "systemctl stop") {
				t.Errorf("%q", msg)
			}
		})
	}
}

// TestSwitchAtWork: another switch is refused, and the same one is only looked at.
func TestSwitchAtWork(t *testing.T) {
	t.Parallel()
	h := newHost(t)
	for _, state := range []string{"", "inactive"} { // "" without systemd, as in a container
		h.write("root/state/switch", state)
		if msg := h.call("status"); h.state != "none" {
			t.Errorf("%q: %s", state, msg)
		}
	}
	h.must("2k8s-edge")
	h.write("root/state/switch", "deactivating")
	h.write("root/run/2k8s-edge-convert/phase", "ready\n")
	h.write("root/"+work+"/files/join.sh", "")
	first := h.id
	for want, call := range map[string]func() string{
		"running ready": func() string { return h.runAgain("2k8s-edge") },
		"the switch " + first + " is at work on this host": func() string { return h.run("kubeedge") },
	} {
		h.id = first
		if msg := call(); msg != want || !h.exists(work+"/files/join.sh") || strings.Contains(h.read("calls"), "systemctl start") {
			t.Errorf("%q, want %q", msg, want)
		}
	}
	if msg := h.call("status", "--wait", "1"); msg != "running ready" {
		t.Error(msg)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		time.Sleep(time.Second)
		_ = os.WriteFile(h.path("state/switch"), []byte("inactive"), 0o600)
	}()
	if msg := h.call("status", "--wait", "20"); msg != "" || !strings.Contains(h.out, "id="+first+"\n") {
		t.Error(msg, h.out)
	}
	<-done
	h.must("kubeedge")
	h.settled("edgecore")
}

// TestSameID: a switch is made once for an id, whatever became of it, but one that never began is made.
func TestSameID(t *testing.T) {
	t.Parallel()
	h := newHost(t)
	h.write("root/state/no-start", "")
	h.run("2k8s-edge")
	h.remove("state/no-start")
	h.write("root/not-ready", "")
	for i := range 2 {
		if msg := h.runAgain("2k8s-edge"); h.code != 3 || !strings.Contains(msg, "no CNI") || (i == 0) != strings.Contains(h.read("calls"), "systemctl stop") {
			t.Errorf("%d: %d %q\n%s", i, h.code, msg, h.read("calls"))
		}
	}
	h.remove("not-ready")
	h.must("2k8s-edge")
	h.remove("calls")
	if msg := h.run("2k8s-edge"); msg != "" || strings.Contains(h.read("calls"), "systemctl stop") {
		t.Errorf("there already: %q\n%s", msg, h.read("calls"))
	}
	h.settled("2k8s-edge")
}

// TestCheck changes nothing, and what it has downloaded is not downloaded again.
func TestCheck(t *testing.T) {
	t.Parallel()
	h := newHost(t)
	h.write("root/etc/containerd/config.toml", runtimes)
	for i := range 2 {
		if msg := h.check("2k8s-edge"); msg != "" || h.state != "checked" || strings.Contains(h.read("calls"), "downloads") != (i == 0) {
			t.Fatalf("%q\n%s", msg, h.read("calls"))
		}
		if calls := h.read("calls"); strings.Contains(calls, "systemctl stop") || strings.Contains(calls, "start") {
			t.Errorf("calls:\n%s", calls)
		}
	}
	if h.exists(work+"/check") || h.exists(work+"/files") || h.exists("run/2k8s-edge-convert.token") || h.exists(work+"/last") || h.read("etc/containerd/config.toml") != runtimes {
		t.Error("something is left, or was changed")
	}
	h.write("root/moby", "a")
	if msg := h.check("2k8s-edge"); h.code != 2 || !strings.Contains(msg, "in the namespace moby") {
		t.Errorf("%d %q", h.code, msg)
	}
	h.remove("moby")
	if msg := h.check("kubeedge"); msg != "" || h.state != "done" {
		t.Errorf("runs KubeEdge: %q", msg)
	}
	h.must("2k8s-edge")
	cert := work + "/saved/files/etc/kubeedge/certs/server.crt"
	h.write("root/"+cert, "ended")
	if msg := h.check("kubeedge"); h.code != 2 || !strings.Contains(msg, "certificate has ended") {
		t.Errorf("%q", msg)
	}
	h.write("root/"+cert, "cert")
	if msg := h.check("kubeedge"); msg != "" || h.exists(work+"/check") {
		t.Errorf("%q", msg)
	}
}

func TestRefusedValues(t *testing.T) {
	for want, change := range map[string][2]string{
		"unknown key 'NODE'":              {"NODE_NAME=", "NODE="},
		"HUB_URL has a character":         {"wss://", "wss://$(x)"},
		"NODE_NAME is required":           {"NODE_NAME=edge-1\n", ""},
		"this host is the node edge-1":    {"NODE_NAME=edge-1", "NODE_NAME=edge-2"},
		"KUBELET or KUBELET_VERSION":      {"KUBELET_VERSION=v1.34.2\n", ""},
		"is not KEY=value":                {"HUB_URL=", "HUB_URL "},
		"is no 2k8s-kube-api of SUMS":     {"KUBE_API=2k8s-kube-api", "KUBE_API=hub-ca.crt"},
		"is no kubelet of SUMS":           {"KUBELET_VERSION=v1.34.2", "KUBELET=2k8s-kube-api"},
		"token is read from stdin":        {"NODE_NAME=", "TOKEN_FILE=/x\nNODE_NAME="},
		"of version v1.34.2, not v1.34.3": {"KUBELET_VERSION=v1.34.2", "KUBELET=../kubelet\nKUBELET_VERSION=v1.34.3"},
	} {
		t.Run(want, func(t *testing.T) {
			t.Parallel()
			h := newHost(t)
			h.write("values/values", strings.Replace(values, change[0], change[1], 1))
			if msg := h.run("2k8s-edge"); h.code != 2 || !strings.Contains(msg, want) || strings.Contains(h.read("calls"), "stop") || h.exists(work+"/files") {
				t.Errorf("%d %q", h.code, msg)
			}
		})
	}
	h := newHost(t)
	h.timeout = 6 * time.Minute
	if msg := h.run("2k8s-edge"); h.code != 2 || !strings.Contains(msg, "too little time") {
		t.Errorf("%d %q", h.code, msg)
	}
}

// TestHostName: without a name in its config, edgecore has that of the host.
func TestHostName(t *testing.T) {
	h := newHost(t)
	h.write("root/etc/kubeedge/config/edgecore.yaml", strings.ReplaceAll(edgecoreConfig, "edge-1", `""`))
	name, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	if got := h.check("2k8s-edge"); !strings.Contains(got, "this host is the node "+strings.ToLower(name)) {
		t.Error(got)
	}
}

// TestKubeletGiven needs no download.
func TestKubeletGiven(t *testing.T) {
	t.Parallel()
	h := newHost(t)
	h.write("values/values", strings.Replace(values, "KUBELET_VERSION=v1.34.2", "KUBELET=../kubelet", 1))
	h.must("2k8s-edge")
	if strings.Contains(h.read("calls"), " fetch ") {
		t.Error("it was downloaded")
	}
	h.settled("2k8s-edge")
}

// TestSharedDaemonSets: what KubeEdge's nodes have already stays when a conversion goes back.
func TestSharedDaemonSets(t *testing.T) {
	t.Parallel()
	h := newHost(t)
	h.write("root/etc/cni/net.d/10-2k8s-edge.conflist", "")
	h.write("root/state/link-dummy-edge-dns", "")
	h.write("root/not-ready", "")
	if msg := h.run("2k8s-edge"); msg == "" || h.side() != "edgecore" {
		t.Fatalf("%q", msg)
	}
	if !h.exists("etc/cni/net.d/10-2k8s-edge.conflist") || !h.exists("state/link-dummy-edge-dns") {
		t.Error("the node has lost its network or its DNS")
	}
}

func TestSwitchedButUnsteady(t *testing.T) {
	h := newHost(t)
	h.write("root/state/broken-kubelet.service", "")
	if msg := h.run("2k8s-edge"); h.code != 1 || msg != "the host was switched; kubelet or 2k8s-kube-api does not keep running" {
		t.Errorf("%q", msg)
	}
}

func TestRevertOfAnotherNode(t *testing.T) {
	h := newHost(t)
	h.must("2k8s-edge")
	h.remove(work + "/saved")
	if msg := h.run("kubeedge"); !strings.Contains(msg, "was not converted") || strings.Contains(h.read("calls"), "systemctl stop") {
		t.Errorf("%q\n%s", msg, h.read("calls"))
	}
	h.side()
}

// atEachCommand runs a test for each command that a switch runs, with the machine or only the
// switch stopped there.
func atEachCommand(t *testing.T, systemctl string, test func(t *testing.T, h *host, mode string)) {
	for _, mode := range []string{"2k8s-edge", "kubeedge"} {
		start := func(t *testing.T, n int) *host {
			h := newHost(t)
			if mode == "kubeedge" {
				h.must("2k8s-edge")
				h.write("root/"+dropin, dropinOfAgent)
			}
			h.write("bin/systemctl", systemctl)
			h.write("root/crash", strconv.Itoa(n))
			return h
		}
		h := start(t, 1000)
		h.must(mode)
		left, err := strconv.Atoi(strings.TrimSpace(h.read("crash") + h.read("all-done")))
		if err != nil || left > 985 {
			t.Fatalf("%s: %d commands left of 1000, %v", mode, left, err)
		}
		for n := 1; n <= 1000-left; n++ {
			t.Run(fmt.Sprintf("%s-%d", mode, n), func(t *testing.T) {
				t.Parallel()
				h := start(t, n)
				h.crashes = true
				h.run(mode)
				h.crashes = false
				if h.exists("crash") { // it would stop what comes next
					t.Fatalf("the switch ended before its command %d:\n%s\n%s", n, h.out, h.read(work+"/log"))
				}
				test(t, h, mode)
			})
		}
	}
}

// TestPowerCuts: after the next boot exactly one side runs, and the switch can be done again.
func TestPowerCuts(t *testing.T) {
	atEachCommand(t, systemctl, func(t *testing.T, h *host, mode string) {
		h.reboot()
		if mode == "kubeedge" && h.exists(dropin) != (h.side() == "2k8s-edge") {
			t.Errorf("runs %s, the node agent's containerd: %t", h.side(), h.exists(dropin))
		}
		if h.exists(work+"/unsettled") || h.exists("etc/2k8s-kube-api/bootstrap-token") {
			t.Error("the first start after a power cut has not cleaned up")
		}
		switch side := h.side(); {
		case h.exists(work+"/converted") != (side == "2k8s-edge"):
			t.Fatalf("runs %s", side)
		case (side == "edgecore") == (mode == "2k8s-edge"):
			h.must(mode)
			h.settled(sideAfter[mode])
		}
	})
}

// TestEndedSwitch ends only the switch, as RuntimeMaxSec does; settle still runs.
func TestEndedSwitch(t *testing.T) {
	ends := strings.Replace(systemctl, "$(sed -n 's/^ExecStart=//p' $f); r=$?",
		"setsid --wait $(sed -n 's/^ExecStart=//p' $f); r=$?; [ ! -e $R/crash ] || mv $R/crash $R/all-done", 1)
	atEachCommand(t, ends, func(t *testing.T, h *host, mode string) {
		if !h.exists(work + "/result") {
			h.side() // it ended before the switch began
			return
		}
		side := h.side()
		h.settled(side)
		if mode == "kubeedge" && h.exists(dropin) != (side == "2k8s-edge") {
			t.Errorf("runs %s, the node agent's containerd: %t", side, h.exists(dropin))
		}
		if h.exists(work+"/converted") != (side == "2k8s-edge") {
			t.Fatalf("runs %s", side)
		}
	})
}
