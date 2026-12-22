package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/rand"
)

const metaFile = "run.json"

// meta describes a run; it is kept beside its results.
type meta struct {
	ID         string   `json:"id"`
	Cluster    string   `json:"cluster"` // UID of kube-system
	Kubernetes string   `json:"kubernetes"`
	Image      string   `json:"image"`
	Target     kind     `json:"target"`
	Site       string   `json:"site,omitempty"`
	Nodes      []string `json:"nodes"`
	Profile    string   `json:"profile"`
	Focus      string   `json:"focus"`
	Skip       string   `json:"skip,omitempty"`
	SiteLocal  bool     `json:"siteLocal"`
	// AutonomySeconds, nil without a limit, and CoreReachesPods are the conditions of exceptions.
	AutonomySeconds *int64    `json:"autonomySeconds,omitempty"`
	CoreReachesPods string    `json:"coreReachesPods,omitempty"`
	Started         time.Time `json:"started"`
	Ended           time.Time `json:"ended"`
	// Stopped says why the suite did not come to its own end, "" if it did.
	Stopped    string         `json:"stopped,omitempty"`
	PodsByNode map[string]int `json:"podsByNode,omitempty"`
	Elsewhere  []string       `json:"elsewhere,omitempty"`
	Moved      []string       `json:"moved,omitempty"`
	Unlisted   []string       `json:"unlistedImages,omitempty"`
	Notes      []string       `json:"notes,omitempty"`
}

func (m *meta) save(dir string) error {
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, metaFile), append(data, '\n'), 0o644)
}

func newID() string {
	return time.Now().UTC().Format("20060102-150405") + "-" + rand.String(4)
}

var (
	errInterrupted = errors.New("interrupted")
	errUnchanged   = errors.New("nothing was changed")
)

// run does a whole run and returns the directory of its results, "" if it changed nothing.
func (c *cluster) run(o options, signals <-chan os.Signal) (dir string, err error) {
	// The first signal stops the tests in good order, the second at once. The clean-up goes on.
	ctx, stop := context.WithCancelCause(context.Background())
	defer stop(nil)
	hurry, stopNow := context.WithCancelCause(context.Background())
	defer stopNow(nil)
	go func() {
		for _, cancel := range []context.CancelCauseFunc{stop, stopNow} {
			select {
			case <-signals:
				c.log.Print("stopping the tests; once more to not wait for them")
				cancel(errInterrupted)
			case <-hurry.Done():
				return
			}
		}
	}()

	m, p, err := c.prepare(ctx, o)
	if err != nil {
		return "", err
	}
	dir = filepath.Join(o.results, m.ID)
	if err = os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	if err = m.save(dir); err != nil {
		return "", err
	}
	c.log.Printf("run %s: %s on the %s nodes %s; results in %s", m.ID, m.Profile, m.Target, strings.Join(m.Nodes, ", "), dir)
	c.log.Printf("the nodes will pull up to:\n%s", o.profile.imageList())
	for _, n := range m.Notes {
		c.log.Print(n)
	}

	defer func() {
		var uerr error
		if !errors.Is(err, errUnchanged) {
			c.log.Print("putting the cluster back")
			undoCtx, cancel := context.WithTimeout(context.Background(), undoTimeout)
			defer cancel()
			if m.Moved, uerr = c.undo(undoCtx, m.ID); uerr != nil {
				uerr = fmt.Errorf("the cluster is not put back: %w\n  try again: conformance clean-up %s -run %s", uerr, c.flags, m.ID)
			}
		}
		m.Ended = time.Now().UTC()
		if err != nil && ctx.Err() != nil {
			m.Stopped, err = errInterrupted.Error(), nil // the report says it
		} else if err != nil {
			m.Stopped = err.Error()
		}
		err = errors.Join(err, uerr, m.save(dir))
	}()
	return dir, c.test(ctx, hurry, o, p, m, dir)
}

// prepare checks everything that can be checked before the first change.
func (c *cluster) prepare(ctx context.Context, o options) (*meta, *plan, error) {
	version, err := c.version()
	if err != nil {
		return nil, nil, err
	}
	if err = c.free(ctx); err != nil {
		return nil, nil, err
	}
	nodes, err := c.nodeList(ctx)
	if err != nil {
		return nil, nil, err
	}
	p, err := choose(nodes, o)
	if err != nil {
		return nil, nil, err
	}
	system, err := c.kube.CoreV1().Namespaces().Get(ctx, metav1.NamespaceSystem, metav1.GetOptions{})
	if err != nil {
		return nil, nil, err
	}
	at, err := c.atRisk(ctx, p)
	if err != nil {
		return nil, nil, err
	}
	m := &meta{ID: newID(), Cluster: string(system.UID), Kubernetes: version, Image: o.suiteImage, Target: o.target,
		Site: p.site, Nodes: p.targetNames(), Profile: o.profile.name, Focus: o.profile.focus, Skip: o.profile.skip,
		SiteLocal: p.siteLocal, AutonomySeconds: p.autonomySeconds, CoreReachesPods: o.coreReachesPods, Started: time.Now().UTC(), Notes: append(p.notes, at...)}
	if m.Image == "" {
		m.Image = suiteRepository + ":" + version
	}
	return m, p, nil
}

// atRisk warns of platform pods that the changed taints or a waiting suite may hit.
func (c *cluster) atRisk(ctx context.Context, p *plan) ([]string, error) {
	l, err := c.kube.CoreV1().Pods("").List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	taint := []corev1.Taint{runTaint("")}
	tainted := map[string]bool{}
	for _, n := range p.others {
		tainted[n.Name] = true
	}
	var restarts, waits []string
	for _, pod := range l.Items {
		owner := metav1.GetControllerOf(&pod)
		daemon := owner != nil && (owner.Kind == "DaemonSet" || owner.Kind == "Node")
		done := pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed
		if tainted[pod.Spec.NodeName] && !daemon && !done && !tolerates(&pod.Spec, taint) {
			restarts = append(restarts, pod.Namespace+"/"+pod.Name)
		}
		if pod.Namespace == metav1.NamespaceSystem && !done && !podReady(&pod) {
			waits = append(waits, pod.Name)
		}
	}
	var notes []string
	if len(restarts) > 0 {
		notes = append(notes, fmt.Sprintf("%d pods of the platform would start on a target node, if at all, should they restart during the run: %s",
			len(restarts), strings.Join(restarts, ", ")))
	}
	if len(waits) > 0 {
		notes = append(notes, "pods in kube-system are not ready, and the suite gives up if they stay so for 10 minutes: "+strings.Join(waits, ", "))
	}
	return notes, nil
}

func podReady(p *corev1.Pod) bool {
	return slices.ContainsFunc(p.Status.Conditions, func(c corev1.PodCondition) bool {
		return c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue
	})
}

// test changes the cluster, runs the suite and saves its results. The caller undoes the changes.
func (c *cluster) test(ctx, hurry context.Context, o options, p *plan, m *meta, dir string) error {
	ns, err := c.setUp(ctx, m.ID, o.profile.limit)
	if err != nil {
		return err
	}
	if err = c.pauseAll(ctx, o.pause, m.ID); err != nil {
		return err
	}
	if err = c.place(ctx, p, m.ID, ns.CreationTimestamp, o); err != nil {
		return err
	}
	watching, done := context.WithCancel(context.Background())
	defer done()
	seen, err := c.observe(watching)
	if err != nil {
		return err
	}
	if _, err = c.kube.CoreV1().Pods(ns.Name).Create(ctx, suiteManifest(m.ID, p, o, m.Image), metav1.CreateOptions{}); err != nil {
		return err
	}
	noted := map[string]bool{}
	err = c.watchSuite(ctx, ns.Name, func() error {
		notes, err := c.keepClosed(ctx, seen, m)
		for _, n := range notes {
			if !noted[n] {
				noted[n] = true
				m.Notes = append(m.Notes, n)
				c.log.Print(n)
			}
		}
		return err
	})
	if errors.Is(err, errInterrupted) || errors.Is(err, errClosed) {
		c.interrupt(hurry, ns.Name)
	}
	var images []string
	m.PodsByNode, m.Elsewhere, images = seen.seen(m.Nodes)
	m.Unlisted = o.profile.unexpected(images)
	saving, cancel := context.WithTimeout(hurry, margin/2)
	defer cancel()
	serr := c.saveResults(saving, ns.Name, dir)
	if err == nil {
		return serr
	}
	if serr != nil {
		c.log.Print(serr)
	}
	return err
}

// keepClosed keeps the tests off nodes that joined or lost their taint meanwhile. It fails if
// something has closed target nodes again.
func (c *cluster) keepClosed(ctx context.Context, seen *observer, m *meta) ([]string, error) {
	list, err := seen.nodes.List(labels.Everything())
	if err != nil {
		return nil, err
	}
	var notes []string
	var targets []corev1.Node
	for _, n := range list {
		if slices.Contains(m.Nodes, n.Name) {
			targets = append(targets, *n)
			continue
		}
		// Tests make nodes of their own, cordoned ones.
		if hasTaint(n, runTaint(m.ID)) || n.Spec.Unschedulable {
			continue
		}
		if err := c.closeNode(ctx, n, m.ID); err != nil {
			notes = append(notes, err.Error())
			continue
		}
		notes = append(notes, "node "+n.Name+" was open to the tests for a while")
	}
	return notes, returned(targets, m.ID)
}
