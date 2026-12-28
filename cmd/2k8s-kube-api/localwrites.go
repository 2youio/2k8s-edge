package main

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/controller/nodes"
	"github.com/2youio/2k8s-edge/internal/kubeapi/cache"
)

const (
	reportEvery = 10 * time.Second
	// waitsLong is how long a local write may wait for its delivery, with the tunnel up, before that is reported.
	waitsLong = 5 * time.Minute
	// namedAtMost bounds the objects that the condition names.
	namedAtMost = 5
)

// reportLocalWrites keeps the condition EdgeLocalWritesDelivered of the Node, until ctx ends.
func reportLocalWrites(ctx context.Context, c *cache.Cache, client kubernetes.Interface, cert certLoader) {
	node, err := awaitNode(ctx, "the report of local writes", cert)
	if err != nil {
		return // ctx ended
	}
	r := localWritesReport{cache: c, client: client, node: node}
	var logged string
	wait.UntilWithContext(ctx, func(ctx context.Context) {
		msg := ""
		if err := r.once(ctx); err != nil {
			msg = err.Error()
		}
		if msg != logged && msg != "" && ctx.Err() == nil {
			slog.Warn("local writes: the Node's condition is not written", "err", msg)
		}
		logged = msg
	}, reportEvery)
}

type localWritesReport struct {
	cache interface { // a *cache.Cache
		storedObjects
		LocalWrites(before time.Time) ([]cache.SetAside, []cache.Undelivered)
		ClearLocalWrites(upTo uint64) error
	}
	client kubernetes.Interface
	node   string
	well   bool // the Node says that there is nothing to do, or nothing at all
}

func (r *localWritesReport) once(ctx context.Context) error {
	now := time.Now()
	aside, waiting := r.cache.LocalWrites(now.Add(-waitsLong))
	if r.well && len(aside)+len(waiting) == 0 {
		return nil
	}
	n, err := storedNode(r.cache, r.node)
	if err != nil {
		return nil // not read yet
	}
	if upTo, err := strconv.ParseUint(n.Annotations[edgev1.AnnotationLocalWritesCleared], 10, 64); err == nil {
		if err := r.cache.ClearLocalWrites(upTo); err != nil {
			return err
		}
		aside, _ = r.cache.LocalWrites(now)
	}
	want := conditionOf(aside, waiting, r.node)
	well := want.Status == corev1.ConditionTrue
	r.well = well && nodes.Condition(n, want.Type) == nil
	if n = n.DeepCopy(); r.well || !nodes.SetCondition(n, want, metav1.NewTime(now)) {
		r.well = well
		return nil
	}
	patch := nodes.Encode(map[string]any{"status": map[string]any{"conditions": []any{nodes.Condition(n, want.Type)}}})
	_, err = r.client.CoreV1().Nodes().Patch(ctx, r.node, types.StrategicMergePatchType, []byte(patch), metav1.PatchOptions{}, "status")
	return err
}

func conditionOf(aside []cache.SetAside, waiting []cache.Undelivered, node string) corev1.NodeCondition {
	want := corev1.NodeCondition{Type: edgev1.ConditionEdgeLocalWritesDelivered, Status: corev1.ConditionFalse}
	var says []string
	for i, a := range aside {
		if a.All() {
			want.Reason = edgev1.ReasonRecordsLost
			says = append(says, fmt.Sprintf("%s: writes are refused offline until this is cleared; restart the node's pods that depend on them", a.Why))
			continue
		}
		if i >= namedAtMost {
			continue
		}
		s := fmt.Sprintf("%s was not delivered: %s", describe(a.Resource, a.Namespace, a.Name), short(a.Why))
		if a.IfLost != "" {
			s += ": " + a.IfLost
		}
		says = append(says, s)
	}
	if len(aside) > namedAtMost {
		says = append(says, fmt.Sprintf("%d in all", len(aside)))
	}
	if len(aside) > 0 {
		if want.Reason == "" {
			want.Reason = edgev1.ReasonSetAside
		}
		says = append(says, fmt.Sprintf("when that is done: kubectl annotate --overwrite node %s %s=%d", node, edgev1.AnnotationLocalWritesCleared, aside[len(aside)-1].ID))
	}
	for _, w := range waiting[:min(len(waiting), namedAtMost)] {
		says = append(says, fmt.Sprintf("%s waits since %s: %s", describe(w.Resource, w.Namespace, w.Name), w.Since.UTC().Format(time.RFC3339), short(w.Why)))
	}
	if len(waiting) > namedAtMost {
		says = append(says, fmt.Sprintf("%d wait in all", len(waiting)))
	}
	switch {
	case len(says) == 0:
		want.Status, want.Reason, want.Message = corev1.ConditionTrue, edgev1.ReasonDelivered, "nothing is set aside or waits long"
		return want
	case want.Reason == "":
		want.Reason = edgev1.ReasonWaitsForWrite
	}
	want.Message = strings.Join(says, "; ")
	return want
}

// short cuts an apiserver's message, which can be long.
func short(s string) string { return strings.ToValidUTF8(s[:min(len(s), 300)], "") }

func describe(resource, namespace, name string) string {
	if namespace != "" {
		name = namespace + "/" + name
	}
	return resource + " " + name
}

// localWritesMetrics counts what the core does not have, and what it will not get.
func localWritesMetrics(c *cache.Cache) prometheus.Collector {
	undelivered := prometheus.NewDesc("edge_kube_api_local_writes_undelivered",
		"Objects written on the node during an outage that the core does not have yet.", []string{"resource"}, nil)
	aside := prometheus.NewDesc("edge_kube_api_local_writes_set_aside",
		"Objects written on the node that cannot be delivered, until an administrator has cleared them; without a resource: the loss of all.", []string{"resource"}, nil)
	return prometheus.CollectorFunc(func(ch chan<- prometheus.Metric) {
		u, a := c.CountLocalWrites()
		for desc, counts := range map[*prometheus.Desc]map[string]int{undelivered: u, aside: a} {
			for resource, n := range counts {
				ch <- prometheus.MustNewConstMetric(desc, prometheus.GaugeValue, float64(n), resource)
			}
		}
	})
}
