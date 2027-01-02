package main

import (
	"cmp"
	"fmt"
	"maps"
	"regexp"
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
		`\[Provider:|\[Driver: (?:pd\.csi\.storage\.gke\.io|azure-disk|azure-file|cinder)\]|vsphere`},
	{"for Windows", features("Windows")},
	{"run one at a time, or break nodes", serialTests},
	{"flaky, says Kubernetes", `\[Flaky\]`},
}

// sigProfile has the tests of a SIG but for what the rules leave out.
func sigProfile(sig string, limit time.Duration, rules []rule, images []image) profile {
	rules = slices.Concat(commonRules, rules)
	skip := make([]string, len(rules))
	for i, r := range rules {
		skip[i] = r.Tests
	}
	return profile{focus: `\[sig-` + sig + `\]`, skip: strings.Join(skip, "|"), rules: rules, procs: 8, limit: limit, minNodes: 2, images: images}
}

func features(names ...string) string { return `\[Feature:(?:` + strings.Join(names, "|") + `)\]` }

var (
	appsRules = []rule{
		{"with images that are no longer there, or a script of Kubernetes' CI", features("StatefulSet", "StatefulUpgrade")},
	}
	networkRules = []rule{
		{"for a CNI that enforces NetworkPolicy", features("NetworkPolicy")},
		{"for IPv6", features("IPv6DualStack", "Networking-IPv6")},
		{"for a load balancer or an Ingress controller", features("LoadBalancer", "Ingress")},
		{"for SCTP, a kernel module of the nodes", features("SCTPConnectivity")},
		{"change how kube-proxy is run", features("KubeProxy.*")},
		{"measure speed", features("Networking-Performance", "PerformanceDNS")},
	}
	nodeRules = []rule{
		{"for devices and a driver of them", `\[DRA\]|` + features("DynamicResourceAllocation", "GPUDevicePlugin")},
		{"for settings of the kubelet that are off by default", features("NodeLogQuery", "KubeletCredentialProviders")},
		{"for a program that is not there", features("NodeProblemDetector", "Example")},
		{"for a kube-controller-manager that deletes ended pods early", features("PodGarbageCollector")},
	}
	storageRules = []rule{
		{"for the snapshot controller", features("VolumeSnapshotDataSource", "volumegroupsnapshot")},
		{"for SELinux", features("SELinux.*")},
		{"for iSCSI or NFS, kernel modules of the nodes", `\[Driver: (?:iscsi|nfs3?)\]|\bNFS\b`},
		{"for programs or plugins that the nodes lack", features("VolumeSourceXFS", "Flexvolumes", "VolumeAttributesClass")},
		{"slow: some minutes for each of many combinations", `\[Slow\]`},
	}
)

// leftOut counts, by reason, the tests of a SIG that the rules left out of a run.
func leftOut(r *run) map[string]int {
	focus := regexp.MustCompile(r.Focus)
	var match []*regexp.Regexp
	for _, rule := range r.Rules {
		match = append(match, regexp.MustCompile(rule.Tests))
	}
	count := map[string]int{}
	for name := range r.results {
		if !focus.MatchString(name) {
			continue
		}
		if i := slices.IndexFunc(match, func(m *regexp.Regexp) bool { return m.MatchString(name) }); i >= 0 {
			count[r.Rules[i].Reason]++
		}
	}
	return count
}

// counted lists reasons, the most frequent first.
func counted(reasons map[string]int) []string {
	keys := slices.SortedFunc(maps.Keys(reasons), func(a, b string) int {
		return cmp.Or(cmp.Compare(reasons[b], reasons[a]), cmp.Compare(a, b))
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
