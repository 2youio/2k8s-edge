package kubeedge

import (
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

	"github.com/2youio/2k8s-edge/internal/controller/convert"
)

const (
	token = "abcdef.0123456789abcdef"
	work  = "var/lib/2k8s-edge-convert"
	pem   = "-----BEGIN CERTIFICATE-----\n"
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
	mkdir -p $R/host/files/bin && cp $0 $R/host/files/bin/2k8s-kube-api-0.9.0 && printf '#!/bin/sh\necho Kubernetes v1.34.2\n' >$R/host/files/bin/kubelet-v1.34.2 && chmod 755 $R/host/files/bin/* ;;
*--ready-as*) [ ! -e $R/not-ready ] || { echo "the Node is not Ready: no CNI" >&2; exit 1; } ;;
check*) [ ! -e $R/refused ] || { echo "the hub refuses the bootstrap token" >&2; exit 1; } ;;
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
	crashes   bool // then the pod may end without a message
	job       string
	timeout   time.Duration // of the node
}

func newHost(t *testing.T) *host {
	if runtime.GOOS != "linux" {
		t.Skip("convert.sh is for Linux")
	}
	h := &host{t: t, base: t.TempDir(), timeout: 20 * time.Minute}
	h.root, h.bin = filepath.Join(h.base, "root"), filepath.Join(h.base, "bin")
	for name, script := range map[string]string{"systemctl": systemctl, "crash": crash, "nsenter": "#!/bin/sh\nshift 4\nexec \"$@\"\n",
		"crictl": "#!/bin/sh\necho crictl >>$CONVERT_TEST_ROOT/calls\n", "sync": "#!/bin/sh\ncrash\n", "ip": ip, "ctr": ctr} {
		h.write("bin/"+name, script)
	}
	h.write("image/2k8s-kube-api", kubeAPI)
	for _, f := range []string{"convert.sh", "../node/join.sh", "../node/kubelet-config.yaml", "../node/kubelet.service", "../node/2k8s-kube-api.service", "../node/2k8s-kube-api-failed.service"} {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		h.write("image/"+filepath.Base(f), string(b))
	}
	for name, content := range map[string]string{
		"inputs/token": token, "inputs/hub-ca.crt": pem + "hub", "inputs/cluster-ca.crt": pem + "cluster", "inputs/sums": "sums",
		"etc/kubeedge/edgecore.service": "[Service]\n", "etc/kubeedge/certs/server.crt": "cert", "usr/local/bin/edgecore": "edgecore",
		"etc/kubeedge/config/edgecore.yaml": "database:\n  dataSource: /var/lib/kubeedge/db/edge.db\n", "var/lib/kubeedge/db/edge.db": "pods",
		"usr/bin/containerd": containerd, "state/driver": "cgroupfs", "state/edgecore-driver": "cgroupfs", "state/enabled-containerd.service": "",
		"var/lib/kubelet/cpu_manager_state": "edgecore.service", "var/lib/kubelet/pods/a/etc-hosts": "", "dev/termination-log": "",
		"state/fragment": "/etc/kubeedge/edgecore.service", "state/args": "", "state/active-edgecore.service": "", "state/enabled-edgecore.service": "",
	} {
		h.write("root/"+name, content)
	}
	if err := errors.Join(os.MkdirAll(h.path(work), 0o755), os.Symlink(h.path(work), h.path("host"))); err != nil {
		t.Fatal(err)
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

func (h *host) read(name string) string { b, _ := os.ReadFile(h.path(name)); return string(b) }

func (h *host) exists(name string) bool { _, err := os.Lstat(h.path(name)); return err == nil }

func (h *host) remove(name string) {
	h.t.Helper()
	if err := os.RemoveAll(h.path(name)); err != nil {
		h.t.Fatal(err)
	}
}

// run runs the Job's pod, and returns the termination message.
func (h *host) run(mode string) string {
	h.t.Helper()
	h.job = fmt.Sprintf("%s-%d", mode, time.Now().UnixNano())
	return h.runAgain(mode)
}

// runAgain is what a kubelet does that does not know of the pod's container.
func (h *host) runAgain(mode string) string {
	h.t.Helper()
	h.write("root/dev/termination-log", "")
	h.remove("calls")
	cmd := exec.Command("sh", filepath.Join(h.base, "image/convert.sh"), mode)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} // for the crash
	cmd.Env = append(os.Environ(), "PATH="+h.bin+":"+os.Getenv("PATH"), "CONVERT_TEST_ROOT="+h.root, "JOIN_TEST_ROOT="+h.root, "CONVERT_TEST_STEADY=0",
		"DEADLINE="+strconv.FormatInt(time.Now().Add(h.timeout).Unix(), 10), "SWITCH="+h.job, "NODE_NAME=edge-1", "HUB_URL=wss://hub.example:443/tunnel",
		"NODE_LABELS=topology.2you.io/site=berlin", "NODE_TAINTS=node-role.kubernetes.io/edge:NoSchedule", "KUBELET_VERSION=v1.34.2", "KUBE_API_VERSION=0.9.0",
		"RELEASES_URL=https://mirror.example")
	out, err := cmd.CombinedOutput()
	h.out = string(out)
	if strings.Contains(h.out+h.read("calls")+h.read(work+"/log"), token) {
		h.t.Fatalf("the token is in the output or in an argument:\n%s", h.out)
	}
	if strings.Contains(h.read("calls"), "both run") {
		h.t.Fatalf("both sides ran at a time:\n%s", h.read("calls"))
	}
	msg := h.read("dev/termination-log")
	if (err == nil) != (msg == "") && !h.crashes {
		h.t.Fatalf("%v, but the message is %q:\n%s", err, msg, h.out)
	}
	return msg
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
	if h.exists(work+"/files") || h.exists(work+"/reason") || h.exists(work+"/unsettled") {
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

var sideAfter = map[string]string{"convert": "2k8s-edge", "revert": "edgecore"}

func TestConvertAndRevert(t *testing.T) {
	h := newHost(t)
	h.must("convert")
	h.settled("2k8s-edge")
	if env := h.read("opt/2k8s-edge/etc/node.env"); !strings.Contains(env, "NODE_NAME=edge-1\n") || !strings.Contains(env, "site=berlin\n") || !strings.Contains(env, "RELEASES_URL=https://mirror.example\n") {
		t.Errorf("node.env:\n%s", env)
	}
	// As if KubeEdge's files had been cleaned up.
	h.remove("etc/kubeedge")
	h.remove("usr/local/bin/edgecore")
	h.must("revert")
	h.settled("edgecore")
	if h.read("usr/local/bin/edgecore") != "edgecore" || h.read("etc/kubeedge/certs/server.crt") != "cert" {
		t.Error("edgecore's files are not back")
	}
	if h.read("var/lib/kubeedge/db/edge.db") == "pods" {
		t.Error("edgecore starts with the pods of before the conversion")
	}
	h.must("convert")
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
			h.must("convert")
			h.settled("2k8s-edge")
			got := h.read(config)
			if strings.Contains(got, "= false") || !strings.HasPrefix(got, head) {
				t.Errorf("config:\n%s", got)
			}
			if name == "runtimes" && (strings.Count(got, "SystemdCgroup = true") != 2 || !strings.Contains(got, "/usr/sbin/runc") || !strings.Contains(got, "certs.d")) {
				t.Errorf("config:\n%s", got)
			}
			h.must("revert")
			h.settled("edgecore")
			if h.read(config) != before || h.exists(config) != (before != "") {
				t.Errorf("not the config of before:\n%s", h.read(config))
			}
			h.must("convert")
			// A change since then outlives the way back.
			h.write("root/"+config, h.read(config)+"[debug]\n")
			h.write("root/not-ready", "")
			h.run("revert")
			h.remove("not-ready")
			h.settled("2k8s-edge")
			h.must("revert")
			h.settled("edgecore")
			if got := h.read(config); !strings.Contains(got, "[debug]\n") || strings.Contains(got, "= true") {
				t.Errorf("config:\n%s", got)
			}
		})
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
	h.must("convert")
	if strings.Contains(h.read("calls"), "restart containerd") {
		t.Error("containerd was restarted for nothing")
	}
	h.settled("2k8s-edge")
	h.must("revert")
	h.settled("edgecore")
}

func TestCgroupDriverRefused(t *testing.T) {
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
			if msg := h.run("convert"); !strings.Contains(msg, want) || strings.Contains(h.read("calls"), "systemctl stop") || h.read("etc/containerd/config.toml") != runtimes {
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
	if msg := strings.TrimSpace(h.run("convert")); msg != "failed: the switch did not start: Unit is masked." {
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
		{"no-release", "convert", "download: HTTP 404", true},
		{"refused", "convert", "this host cannot join: the hub refuses the bootstrap token", true},
		{"not-ready", "convert", notReady, false},
		{"not-ready state/broken-kubelet.service", "convert", notReady, false},
		{"not-ready", "revert", notReady, false},
	} {
		t.Run(c.mode+" "+c.files, func(t *testing.T) {
			t.Parallel()
			h := newHost(t)
			side := "edgecore"
			if c.mode == "revert" {
				h.must("convert")
				side = "2k8s-edge"
			}
			for _, f := range strings.Fields(c.files) {
				h.write("root/"+f, "")
			}
			if msg := h.run(c.mode); !strings.HasPrefix(msg, "failed: ") || !strings.Contains(msg, c.want) {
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
	for file, want := range map[string]string{"inputs/sums": "edge-artifacts", "inputs/hub-ca.crt": "2k8s-hub-ca", "inputs/cluster-ca.crt": "kube-root-ca.crt",
		"var/lib/kubeedge/db/edge.db": "no database /var/lib/kubeedge/db/edge.db"} {
		t.Run(want, func(t *testing.T) {
			t.Parallel()
			h := newHost(t)
			h.remove(file)
			if msg := h.run("convert"); !strings.Contains(msg, want) || strings.Contains(h.read("calls"), "systemctl stop") {
				t.Errorf("%q", msg)
			}
		})
	}
}

// TestSwitchAtWork: a switch waits for that of another Job.
func TestSwitchAtWork(t *testing.T) {
	h := newHost(t)
	h.must("convert")
	h.write("root/state/switch", "deactivating")
	h.write("root/"+work+"/files/join.sh", "")
	other := h.job
	h.timeout = 7*time.Minute + 3*time.Second // 5 are kept for the way back, and 2 are needed
	if msg := h.run("revert"); msg != "failed: the switch of the Job "+other+" is still at work on this host\n" || !h.exists(work+"/files/join.sh") {
		t.Errorf("%q", msg)
	}
	h.timeout = 20 * time.Minute
	defer h.endsSoon("")()
	h.must("revert")
	if !strings.Contains(h.out, "waits for the switch of the Job "+other) {
		t.Error(h.out)
	}
	h.settled("edgecore")
}

// endsSoon ends the switch at work in a second, with a result. What it returns waits for that.
func (h *host) endsSoon(result string) func() {
	done := make(chan struct{})
	go func() {
		defer close(done)
		time.Sleep(time.Second)
		if result != "" {
			_ = os.WriteFile(h.path(work+"/result"), []byte(result+"\n"), 0o600)
		}
		_ = os.WriteFile(h.path("state/switch"), []byte("inactive"), 0o600)
	}()
	return func() { <-done }
}

// TestPodStartedAgain: an edgecore that has just started kills the pod, and then starts it once more.
func TestPodStartedAgain(t *testing.T) {
	for _, mode := range []string{"convert", "revert"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			h := newHost(t)
			if mode == "revert" {
				h.must("convert")
			}
			h.must(mode)
			h.timeout = time.Minute // less than a switch needs
			if msg := h.runAgain(mode); msg != "" || strings.Contains(h.read("calls"), "systemctl start") {
				t.Errorf("after the end: %q\n%s", msg, h.read("calls"))
			}
			for result, want := range map[string]string{"ok": "", "no network": "failed: no network\n"} {
				h.remove(work + "/result")
				h.write("root/state/switch", "active")
				wait := h.endsSoon(result)
				if msg := h.runAgain(mode); msg != want || strings.Contains(h.read("calls"), "systemctl start") {
					t.Errorf("while it is at work: %q\n%s", msg, h.read("calls"))
				}
				wait()
			}
			h.settled(sideAfter[mode])
		})
	}
}

// TestPodStartedAgainTooEarly: the pod was killed before it could start the switch.
func TestPodStartedAgainTooEarly(t *testing.T) {
	h := newHost(t)
	h.write("root/state/no-start", "")
	h.run("convert")
	h.remove("state/no-start")
	if msg := h.runAgain("convert"); msg != "" {
		t.Fatal(msg)
	}
	h.settled("2k8s-edge")
}

// TestSharedDaemonSets: what KubeEdge's nodes have already stays when a conversion goes back.
func TestSharedDaemonSets(t *testing.T) {
	h := newHost(t)
	h.write("root/etc/cni/net.d/10-2k8s-edge.conflist", "")
	h.write("root/state/link-dummy-edge-dns", "")
	h.write("root/not-ready", "")
	if msg := h.run("convert"); msg == "" || h.side() != "edgecore" {
		t.Fatalf("%q", msg)
	}
	if !h.exists("etc/cni/net.d/10-2k8s-edge.conflist") || !h.exists("state/link-dummy-edge-dns") {
		t.Error("the node has lost its network or its DNS")
	}
}

func TestSwitchedButUnsteady(t *testing.T) {
	h := newHost(t)
	h.write("root/state/broken-kubelet.service", "")
	if msg := h.run("convert"); msg != "failed: "+convert.HostSwitched+"; kubelet or 2k8s-kube-api does not keep running\n" {
		t.Errorf("%q", msg)
	}
}

func TestRevertOfAnotherNode(t *testing.T) {
	h := newHost(t)
	h.must("convert")
	h.remove(work + "/saved")
	if msg := h.run("revert"); !strings.Contains(msg, "was not converted") || strings.Contains(h.read("calls"), "systemctl stop") {
		t.Errorf("%q\n%s", msg, h.read("calls"))
	}
	h.side()
}

// atEachCommand runs a test for each command that a switch runs, with the machine or only the
// switch stopped there.
func atEachCommand(t *testing.T, systemctl string, test func(t *testing.T, h *host, mode string)) {
	for _, mode := range []string{"convert", "revert"} {
		start := func(t *testing.T, n int) *host {
			h := newHost(t)
			if mode == "revert" {
				h.must("convert")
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
		if h.exists(work+"/unsettled") || h.exists("etc/2k8s-kube-api/bootstrap-token") {
			t.Error("the first start after a power cut has not cleaned up")
		}
		switch side := h.side(); {
		case h.exists(work+"/converted") != (side == "2k8s-edge"):
			t.Fatalf("runs %s", side)
		case (side == "edgecore") == (mode == "convert"):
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
			h.side() // it ended the pod
			return
		}
		side := h.side()
		h.settled(side)
		if h.exists(work+"/converted") != (side == "2k8s-edge") {
			t.Fatalf("runs %s", side)
		}
	})
}
