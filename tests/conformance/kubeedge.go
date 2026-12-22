package main

import (
	_ "embed"
	"regexp"
	"slices"
	"strings"
)

// suiteTSV is each conformance test of Kubernetes 1.34 with the file it is in, from
// test/conformance/testdata/conformance.yaml of v1.34.13.
//
//go:embed suite-v1.34.tsv
var suiteTSV string

// kubeEdgeSkips are the entries of build/conformance/kubernetes/edge_skip_case.yaml in kubeedge
// master at 116fd32b0, one of them twice. Its runner joins them into ginkgo's --skip, so each is
// an open regular expression.
var kubeEdgeSkips = []string{
	"runs ReplicaSets to verify preemption running path",
	"should rollback without unnecessary restarts",
	"should be sent by kubelets and the scheduler about pods scheduling and running",
	"should contain environment variables for services",
	"should perform rolling updates and roll backs of template modifications with PVCs",
	"should perform rolling updates and roll backs of template modifications",
	"should support CSR API operations",
	"should function for intra-pod communication",
	"should function for node-pod communication",
	"Burst scaling should run to completion even with unhealthy pods",
	"should perform rolling updates and roll backs of template modifications",
	"should mount an API token into pods",
	"Scaling should happen in predictable order and halt if any stateful pod is unhealthy",
	"optional updates should be reflected in volume",
	"should serve a basic image on each replica with a public image",
	"ServiceAccountIssuerDiscovery should support OIDC discovery of service account issuer",
	"should be consumable in multiple volumes in a pod",
	"should call prestop when killing a pod",
	"should support sysctls",
	"Should recreate evicted statefulset",
	"should execute poststart exec hook properly",
	"should execute prestop exec hook properly",
	"should not cause race condition when used for configmaps",
}

// kubeEdgePackages are the test packages its runner builds in; it knows no tests of the others.
var kubeEdgePackages = []string{"apps", "auth", "common", "node", "scheduling", "storage"}

var kubeEdgeSkip = regexp.MustCompile(strings.Join(kubeEdgeSkips, "|"))

// suiteFiles is suiteTSV by test name, without its tags.
var suiteFiles = func() map[string]string {
	out := map[string]string{}
	for l := range strings.Lines(suiteTSV) {
		file, name, _ := strings.Cut(strings.TrimSpace(l), "\t")
		out[untagged(name)] = file
	}
	return out
}()

const notListed = "not known"

// kubeEdgeLeavesOut says why KubeEdge's own conformance run does not have a test, "" if it does,
// notListed for a test of another Kubernetes version.
func kubeEdgeLeavesOut(test string) string {
	file, known := suiteFiles[untagged(test)]
	pkg, _, _ := strings.Cut(strings.TrimPrefix(file, "test/e2e/"), "/")
	switch {
	case kubeEdgeSkip.MatchString(test):
		return "skipped"
	case !known:
		return notListed
	case !slices.Contains(kubeEdgePackages, pkg):
		return "not built in"
	case strings.Contains(test, "[Serial]"):
		return "left out by its CI"
	}
	return ""
}
