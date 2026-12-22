package main

import (
	"fmt"
	"regexp"
	"strings"
	"time"
)

// profile is a choice of tests. focus and skip are regular expressions on a test's full name.
type profile struct {
	name        string
	focus, skip string
	procs       int
	limit       time.Duration
	minNodes    int
	disruptive  bool
	images      []image
}

var profiles = map[string]profile{
	"quick": {focus: anyOf(quickTests), procs: 4, limit: 20 * time.Minute, minNodes: 1,
		images: []image{agnhost, busybox, httpd, httpdNew, nginx, pause}},
	"conformance": {focus: `\[Conformance\]`, skip: serialTests, procs: 8, limit: 3 * time.Hour, minNodes: 2,
		images: []image{agnhost, busybox, httpd, httpdNew, nginx, pause, nautilus, jessie, sampleAPIServer, etcd, nonewprivs}},
	"serial": {focus: `(?:` + serialTests + `).*\[Conformance\]|\[Conformance\].*(?:` + serialTests + `)`, // 1.37 has the tags the other way round
		procs: 1, limit: 3 * time.Hour, minNodes: 2, disruptive: true,
		images: []image{agnhost, busybox, httpd, nginx, pause}},
}

func profileOf(name string) (profile, error) {
	p, ok := profiles[name]
	if !ok {
		return p, fmt.Errorf("unknown profile %q", name)
	}
	p.name = name
	return p, nil
}

const serialTests = `\[Serial\]|\[Disruptive\]`

// selector returns a function that reports whether a test is chosen.
func selector(focus, skip string) (func(test string) bool, error) {
	f, err := regexp.Compile(focus)
	if err != nil {
		return nil, err
	}
	s, err := regexp.Compile(skip)
	if err != nil {
		return nil, err
	}
	return func(test string) bool { return f.MatchString(test) && (skip == "" || !s.MatchString(test)) }, nil
}

var tag = regexp.MustCompile(`\[[^\]]*\]`)

// untagged is a test's name with no tag but the first, its SIG: the others come, go and move from
// one Kubernetes version to the next.
func untagged(test string) string {
	sig, name, _ := strings.Cut(test, " ")
	return strings.Join(append([]string{sig}, strings.Fields(tag.ReplaceAllString(name, " "))...), " ")
}

// anyOf matches the conformance tests with these names, whatever their other tags.
func anyOf(names []string) string {
	quoted := make([]string, len(names))
	for i, n := range names {
		quoted[i] = strings.ReplaceAll(regexp.QuoteMeta(untagged(n)), " ", ` (?:\[[^\]]*\] )*`)
	}
	return `(?:` + strings.Join(quoted, "|") + `)(?: \[[^\]]*\])* \[Conformance\]`
}

// quickTests cover each thing an edge node does for a pod once. Many of them KubeEdge skips. The tags are
// those of Kubernetes 1.34, and do not count.
var quickTests = []string{
	`[sig-api-machinery] AdmissionWebhook [Privileged:ClusterAdmin] should be able to deny pod and configmap creation [Conformance]`,
	`[sig-apps] Deployment RollingUpdateDeployment should delete old pods and create new ones [Conformance]`,
	`[sig-apps] Job should run a job to completion when tasks sometimes fail and are locally restarted [Conformance]`,
	`[sig-apps] StatefulSet Basic StatefulSet functionality [StatefulSetBasic] should perform rolling updates and roll backs of template modifications [Conformance]`,
	`[sig-auth] ServiceAccounts should mount an API token into pods [Conformance]`,
	`[sig-auth] ServiceAccounts should mount projected service account token [Conformance]`,
	`[sig-network] DNS should support configurable pod DNS nameservers [Conformance]`,
	`[sig-network] Networking Granular Checks: Pods should function for intra-pod communication: http [NodeConformance] [Conformance]`,
	`[sig-network] Networking Granular Checks: Pods should function for node-pod communication: http [LinuxOnly] [NodeConformance] [Conformance]`,
	`[sig-network] Proxy version v1 should proxy through a service and a pod [Conformance]`,
	`[sig-network] Services should be able to create a functioning NodePort service [Conformance]`,
	`[sig-network] Services should have session affinity work for service with type clusterIP [LinuxOnly] [Conformance]`,
	`[sig-network] Services should serve a basic endpoint from pods [Conformance]`,
	`[sig-node] Container Lifecycle Hook when create a pod with lifecycle hook should execute poststart exec hook properly [NodeConformance] [Conformance]`,
	`[sig-node] Container Lifecycle Hook when create a pod with lifecycle hook should execute prestop exec hook properly [NodeConformance] [Conformance]`,
	`[sig-node] Downward API should provide pod name, namespace and IP address as env vars [NodeConformance] [Conformance]`,
	`[sig-node] InitContainer [NodeConformance] should invoke init containers on a RestartAlways pod [Conformance]`,
	`[sig-node] Pods should be submitted and removed [NodeConformance] [Conformance]`,
	`[sig-node] Pods should contain environment variables for services [NodeConformance] [Conformance]`,
	`[sig-node] Pods should support remote command execution over websockets [NodeConformance] [Conformance]`,
	`[sig-node] Pods should support retrieving logs from the container over websockets [NodeConformance] [Conformance]`,
	`[sig-node] Probing container should be restarted with a /healthz http liveness probe [NodeConformance] [Conformance]`,
	`[sig-node] Probing container should be restarted with a exec "cat /tmp/health" liveness probe [NodeConformance] [Conformance]`,
	`[sig-node] Sysctls [LinuxOnly] [NodeConformance] should support sysctls [MinimumKubeletVersion:1.21] [Environment:NotInUserNS] [Conformance]`,
	`[sig-storage] ConfigMap updates should be reflected in volume [NodeConformance] [Conformance]`,
	`[sig-storage] EmptyDir volumes should support (root,0644,default) [LinuxOnly] [NodeConformance] [Conformance]`,
	`[sig-storage] Secrets should be consumable from pods in volume [NodeConformance] [Conformance]`,
}

// image is a test image and the size of its amd64 layers, compressed. The tags are those of
// v1.34.13; another patch release may have others.
type image struct {
	name string
	mb   float64
}

const (
	suiteRepository   = "registry.k8s.io/conformance"
	testImages        = "registry.k8s.io/e2e-test-images/"
	defaultToolsImage = testImages + "busybox:1.37.0-1"
	suiteMB           = 92
)

var (
	agnhost         = image{testImages + "agnhost:2.56", 55.9}
	busybox         = image{defaultToolsImage, 2.1}
	httpd           = image{testImages + "httpd:2.4.38-4", 40.8}
	httpdNew        = image{testImages + "httpd:2.4.39-4", 41.9}
	nginx           = image{testImages + "nginx:1.14-4", 7}
	pause           = image{"registry.k8s.io/pause:3.10.1", 0.3}
	nautilus        = image{testImages + "nautilus:1.7", 49.6}
	jessie          = image{testImages + "jessie-dnsutils:1.7", 112}
	sampleAPIServer = image{testImages + "sample-apiserver:1.29.2", 39.7}
	etcd            = image{"registry.k8s.io/etcd:3.6.4-0", 74.3}
	nonewprivs      = image{testImages + "nonewprivs:1.3", 3.3}
)

func (p profile) imageList() string {
	var b strings.Builder
	total := 0.0
	for _, i := range p.images {
		fmt.Fprintf(&b, "%6.1f MB  %s\n", i.mb, i.name)
		total += i.mb
	}
	fmt.Fprintf(&b, "%6.0f MB  in all, for each node under test (amd64, compressed; tags of v1.34.13)\n", total)
	fmt.Fprintf(&b, "%6d MB  %s, once, on a core node\n", suiteMB, suiteRepository)
	return b.String()
}

// unexpected returns the images the list for the profile does not have, whatever their tag.
func (p profile) unexpected(used []string) []string {
	repo := func(s string) string {
		if i := strings.LastIndex(s, ":"); i > strings.LastIndex(s, "/") {
			return s[:i]
		}
		return s
	}
	known := map[string]bool{}
	for _, i := range p.images {
		known[repo(i.name)] = true
	}
	var out []string
	for _, u := range used {
		if !known[repo(u)] {
			out = append(out, u)
		}
	}
	return out
}
