package apf

import (
	"testing"

	flowcontrolv1 "k8s.io/api/flowcontrol/v1"

	"github.com/2youio/2k8s-edge/internal/apitest"
)

func TestFlowSchemaManifest(t *testing.T) {
	var pl *flowcontrolv1.PriorityLevelConfiguration
	var fs *flowcontrolv1.FlowSchema
	for _, obj := range apitest.Decode(t, "2k8s-edge-flowschema.yaml") {
		switch o := obj.(type) {
		case *flowcontrolv1.PriorityLevelConfiguration:
			pl = o
		case *flowcontrolv1.FlowSchema:
			fs = o
		default:
			t.Fatalf("unexpected %T", obj)
		}
	}
	if pl == nil || fs == nil {
		t.Fatal("want a PriorityLevelConfiguration and a FlowSchema")
	}
	if fs.Spec.PriorityLevelConfiguration.Name != pl.Name || pl.Spec.Type != flowcontrolv1.PriorityLevelEnablementLimited {
		t.Fatalf("FlowSchema points at %q, level %q is %s", fs.Spec.PriorityLevelConfiguration.Name, pl.Name, pl.Spec.Type)
	}
	// Must win over the built-in kube-system-service-accounts (900), not over
	// kube-controller-manager and kube-scheduler (800).
	if p := fs.Spec.MatchingPrecedence; p <= 800 || p >= 900 {
		t.Fatalf("matchingPrecedence %d", p)
	}
	if q := pl.Spec.Limited.LimitResponse.Queuing; q.HandSize*q.QueueLengthLimit < 2000 {
		t.Fatalf("one ServiceAccount queues only %d requests", q.HandSize*q.QueueLengthLimit)
	}
	want := map[string]bool{"kube-proxy-edge": true, "coredns-edge": true, "cni-edge": true, "calico-node-edge": true}
	for _, rule := range fs.Spec.Rules {
		for _, s := range rule.Subjects {
			if s.Kind != flowcontrolv1.SubjectKindServiceAccount || s.ServiceAccount.Namespace != "kube-system" {
				t.Fatalf("subject %+v", s)
			}
			delete(want, s.ServiceAccount.Name)
		}
	}
	if len(want) != 0 {
		t.Fatalf("ServiceAccounts not matched: %v", want)
	}
}
