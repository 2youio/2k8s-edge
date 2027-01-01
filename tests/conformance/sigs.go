package main

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/2youio/2k8s-edge/tests/internal/results"
)

// rule leaves tests out of a profile. A test that several rules match counts for the first.
type rule struct {
	Reason string `json:"reason"`
	// Tests is a regular expression on a test's full name.
	Tests string `json:"tests"`
}

// commonRules are those of all profiles of a SIG.
var commonRules = []rule{
	{"conformance tests, which have profiles of their own", `\[Conformance\]`},
	{"of a feature that is off by default", `\[Alpha\]|\[Feature:OffByDefault\]`},
	{"for a cloud, its storage, or ssh to the nodes",
		`\[Provider:|\[Feature:CloudProvider\]|\[Driver: (?:pd\.csi\.storage\.gke\.io|gcepd|aws|azure-disk|azure-file|cinder|vsphere)\]|vSphere|vsphere`},
	{"for Windows", `\[Feature:Windows\]|\(ntfs\)`},
	{"run one at a time, or break nodes", serialTests},
	{"flaky, says Kubernetes", `\[Flaky\]`},
}

// sigProfile has the tests of a SIG but for what the rules leave out.
func sigProfile(sig string, limit time.Duration, rules []rule, images ...image) profile {
	rules = slices.Concat(commonRules, rules)
	skip := make([]string, len(rules))
	for i, r := range rules {
		skip[i] = r.Tests
	}
	return profile{focus: `\[sig-` + sig + `\]`, skip: strings.Join(skip, "|"), rules: rules, procs: 8, limit: limit, minNodes: 2, images: images}
}

func features(names ...string) string { return `\[Feature:(?:` + strings.Join(names, "|") + `)\]` }

func init() {
	profiles["apps"] = sigProfile("apps", time.Hour, []rule{
		{"with images that are no longer there, or a script of Kubernetes' CI", features("StatefulSet", "StatefulUpgrade")},
	}, agnhost, busybox, httpd, httpdNew, pause, cockroachInit, cockroach)
	profiles["network"] = sigProfile("network", 2*time.Hour, []rule{
		{"for a CNI that enforces NetworkPolicy", features("NetworkPolicy")},
		{"for IPv6", features("IPv6DualStack", "Networking-IPv6")},
		{"for a load balancer or an Ingress controller", features("LoadBalancer", "Ingress")},
		{"for SCTP, a kernel module of the nodes", features("SCTPConnectivity")},
		{"change how kube-proxy is run", features("KubeProxy.*")},
		{"measure speed", features("Networking-Performance", "PerformanceDNS")},
	}, agnhost, busybox, jessie, dnsTesting, conntrackReset, iptables)
	profiles["node"] = sigProfile("node", 2*time.Hour, []rule{
		{"for devices and a driver of them", `\[DRA\]|` + features("DynamicResourceAllocation", "GPUDevicePlugin")},
		{"for settings of the kubelet that are off by default", features("NodeLogQuery", "KubeletCredentialProviders")},
		{"for a program that is not there", features("NodeProblemDetector", "Example")},
		{"for a kube-controller-manager that deletes ended pods early", features("PodGarbageCollector")},
	}, agnhost, busybox, nginx, pause, nonewprivs, nonroot, dnsTesting)
	profiles["storage"] = sigProfile("storage", 3*time.Hour, []rule{
		{"for the snapshot controller", features("VolumeSnapshotDataSource", "volumegroupsnapshot")},
		{"for SELinux", features("SELinux.*")},
		{"for iSCSI or NFS, kernel modules of the nodes", `\[Driver: (?:iscsi|nfs3?)\]|\[NFS\]|\bNFS\b|` + features("Volumes")},
		{"for programs or plugins that the nodes lack", features("VolumeSourceXFS", "Flexvolumes", "VolumeAttributesClass")},
		{"slow: some minutes for each of many combinations", `\[Slow\]`},
	}, append([]image{agnhost, busybox, nginx, pause}, csiHostpath...)...)
}

// leftOut counts the tests of a SIG that each rule left out of a run.
func leftOut(r *run) []string {
	if len(r.Rules) == 0 {
		return nil
	}
	var match []func(string) bool
	for _, rule := range r.Rules {
		m, err := selector(rule.Tests, "")
		if err != nil {
			return []string{err.Error()}
		}
		match = append(match, m)
	}
	focus, err := selector(r.Focus, "")
	if err != nil {
		return []string{err.Error()}
	}
	count := make([]int, len(match))
	for name := range r.results {
		if !focus(name) {
			continue
		}
		if i := slices.IndexFunc(match, func(m func(string) bool) bool { return m(name) }); i >= 0 {
			count[i]++
		}
	}
	var out []string
	for i, n := range count {
		if n > 0 {
			out = append(out, fmt.Sprintf("%d: %s", n, r.Rules[i].Reason))
		}
	}
	return out
}

// bySelf returns why a test did not run, if it decided so itself: ginkgo gives no reason for those it left out.
func bySelf(res results.Result) (string, bool) {
	return strings.CutPrefix(res.Message, "skipped - ")
}

// counted lists reasons, the most frequent first.
func counted(reasons map[string]int) []string {
	keys := slices.SortedFunc(maps.Keys(reasons), func(a, b string) int {
		if d := reasons[b] - reasons[a]; d != 0 {
			return d
		}
		return strings.Compare(a, b)
	})
	for i, k := range keys {
		keys[i] = fmt.Sprintf("%d: %s", reasons[k], k)
	}
	return keys
}

// sigTable has a line for each run of a SIG's profile, for docs/conformance.md.
func sigTable(runs []*run, all []exception) string {
	t := &results.Text{}
	t.Line("| Profile | Kubernetes | Passed | Failed | Failed, excepted | Left out by the test itself |\n|---|---|---|---|---|---|")
	for _, r := range runs {
		v := judge(r, all)
		own := 0
		for _, n := range v.own {
			own += n
		}
		t.Line("| `%s` | %s | %d | %d | %d | %d |", r.Profile, strings.TrimPrefix(r.Kubernetes, "v"), v.passed, len(v.failures)+len(v.unrun), len(v.excused), own)
	}
	return t.String()
}
