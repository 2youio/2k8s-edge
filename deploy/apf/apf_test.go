package apf

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"os"
	"testing"

	flowcontrolv1 "k8s.io/api/flowcontrol/v1"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/kubernetes/scheme"
)

func TestFlowSchemaManifest(t *testing.T) {
	data, err := os.ReadFile("2k8s-edge-flowschema.yaml")
	if err != nil {
		t.Fatal(err)
	}
	r := utilyaml.NewYAMLReader(bufio.NewReader(bytes.NewReader(data)))
	var pl *flowcontrolv1.PriorityLevelConfiguration
	var fs *flowcontrolv1.FlowSchema
	for {
		doc, err := r.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		obj, _, err := scheme.Codecs.UniversalDeserializer().Decode(doc, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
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
	want := map[string]bool{"kube-proxy-edge": true, "coredns-edge": true, "calico-node-edge": true}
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
