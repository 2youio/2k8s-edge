package main

import (
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/kubeapi/cache"
)

func TestLocalWritesCondition(t *testing.T) {
	var many []cache.SetAside
	for i := range uint64(9) {
		many = append(many, cache.SetAside{ID: 100 + i, Resource: "widgets.example.com", Name: "w", Why: "it is gone on the core", IfLost: "restart it"})
	}
	waits := []cache.Undelivered{{Resource: "widgets.example.com", Namespace: "ns", Name: "w2", Why: strings.Repeat("no", 1000), Since: time.Unix(0, 0)}}
	for name, tc := range map[string]struct {
		aside   []cache.SetAside
		waiting []cache.Undelivered
		reason  string
		has     []string
	}{
		"nothing": {nil, nil, edgev1.ReasonDelivered, nil},
		"aside":   {many[:1], waits, edgev1.ReasonSetAside, []string{"widgets.example.com w was not delivered: it is gone on the core: restart it", "annotate --overwrite node n1 edge.2you.io/local-writes-cleared=100", "ns/w2 waits since 1970"}},
		"many":    {many, nil, edgev1.ReasonSetAside, []string{"9 in all", "cleared=108"}},
		"lost":    {append(many[:8:8], cache.SetAside{ID: 200, All: true, Why: "lost"}), nil, edgev1.ReasonRecordsLost, []string{"lost: writes are refused", "cleared=200"}},
		"waiting": {nil, waits, edgev1.ReasonWaitsForWrite, []string{"ns/w2 waits"}},
	} {
		c := conditionOf(tc.aside, tc.waiting, "n1")
		if c.Reason != tc.reason || (c.Status == corev1.ConditionTrue) != (tc.has == nil) || len(c.Message) > 2000 {
			t.Errorf("%s: %+v", name, c)
		}
		for _, h := range tc.has {
			if !strings.Contains(c.Message, h) {
				t.Errorf("%s: no %q in %s", name, h, c.Message)
			}
		}
	}
}
