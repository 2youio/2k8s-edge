package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/controller-runtime/pkg/client"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/controller/nodes"
)

// step is one thing that was done to an app, and how it took it.
type step struct {
	Name  string `json:"name"`
	Error string `json:"error,omitempty"`
	// Seconds until the app served again, Gap the longest time without an answer.
	Seconds float64 `json:"seconds"`
	Gap     float64 `json:"gap,omitempty"`
	// Unreached are nodes whose clients had no answer, as all pods that serve have restarted on other nodes.
	Unreached []string `json:"unreached,omitempty"`
	from      time.Time
	to        time.Time
}

// container is one of crictl's list.
type container struct {
	ID       string `json:"id"`
	State    string `json:"state"`
	Metadata struct {
		Name string `json:"name"`
	} `json:"metadata"`
	Labels map[string]string `json:"labels"`
}

func (k container) pod() string { return k.Labels["io.kubernetes.pod.uid"] }

// containers lists the running containers of a node.
func (l *link) containers(ctx context.Context, node string) ([]container, error) {
	out, err := l.crictl(ctx, node, "ps", "-o", "json")
	if err != nil {
		return nil, err
	}
	var list struct {
		Containers []container `json:"containers"`
	}
	if err := json.Unmarshal([]byte(out), &list); err != nil {
		return nil, fmt.Errorf("crictl ps on %s: %w", node, err)
	}
	return slices.DeleteFunc(list.Containers, func(k container) bool { return k.State != "CONTAINER_RUNNING" }), nil
}

// trial is an app in an outage.
type trial struct {
	*cluster
	link    *link
	app     *app
	nodes   []string
	value   string       // what smoke wrote
	serving []corev1.Pod // that must work offline
	clients []corev1.Pod
	all     []corev1.Pod // of the app before the outage
	// restarted hosts gave their pods new addresses, which other nodes learn from the core only.
	restarted map[string]bool
	change    func(when ...string) error // runs the app's script
	steps     []*step
	notes     []string
}

// atOnce calls f for all nodes at once.
func atOnce[T any](names []string, f func(node string) (T, error)) (map[string]T, error) {
	var mu sync.Mutex
	var all sync.WaitGroup
	out, errs := map[string]T{}, make([]error, len(names))
	for i, n := range names {
		all.Go(func() {
			v, err := f(n)
			mu.Lock()
			defer mu.Unlock()
			out[n], errs[i] = v, err
		})
	}
	all.Wait()
	return out, errors.Join(errs...)
}

// offline runs a command in the client on a node, whose containers are in list.
func (t *trial) offline(ctx context.Context, node string, list []container, command ...string) (string, error) {
	for _, p := range t.clients {
		if p.Spec.NodeName != node {
			continue
		}
		if i := slices.IndexFunc(list, func(k container) bool { return k.pod() == string(p.UID) && k.Metadata.Name == askName }); i >= 0 {
			return t.link.crictl(ctx, node, append([]string{"exec", list[i].ID}, command...)...)
		}
	}
	return "", fmt.Errorf("the client on %s does not run", node)
}

// serves reports whether all that must work offline runs, answers and has the data. old are containers that
// must be gone.
func (t *trial) serves(ctx context.Context, old map[string]bool) error {
	running := map[string]bool{}
	lists, err := t.containers(ctx, t.nodes)
	if err != nil {
		return err
	}
	for n, list := range lists {
		for _, k := range list {
			if old[k.ID] {
				return fmt.Errorf("the container %s of before still runs on %s", k.Metadata.Name, n)
			}
			running[k.pod()+"/"+k.Metadata.Name] = true
		}
	}
	for _, p := range t.serving {
		for _, k := range p.Spec.Containers {
			if !running[string(p.UID)+"/"+k.Name] {
				return fmt.Errorf("the container %s of %s does not run", k.Name, p.Name)
			}
		}
	}
	asked := slices.DeleteFunc(slices.Clone(t.nodes), func(n string) bool { return !t.reaches(n) })
	if _, err = atOnce(asked, func(n string) (string, error) { return t.offline(ctx, n, lists[n], smokeCommand("check", t.value)...) }); err != nil {
		return fmt.Errorf("the app does not answer with its data: %w", err)
	}
	return nil
}

func (t *trial) containers(ctx context.Context, names []string) (map[string][]container, error) {
	return atOnce(names, func(n string) ([]container, error) { return t.link.containers(ctx, n) })
}

// reaches reports whether a node can know the address of a pod that serves: see README.md of 2k8s-edge.
func (t *trial) reaches(node string) bool {
	return slices.ContainsFunc(t.serving, func(p corev1.Pod) bool { return p.Spec.NodeName == node || !t.restarted[p.Spec.NodeName] })
}

// do does something to the app, if act is not nil, and waits until done, if any, has no error for a while. It reports whether that came in time.
func (t *trial) do(ctx context.Context, name string, limit time.Duration, act func() error, done func(context.Context) error) bool {
	t.Log.Printf("outage: %s", name)
	s := &step{Name: "outage: " + name, from: time.Now()}
	t.steps = append(t.steps, s)
	defer func() {
		s.to = time.Now()
		if s.Error != "" {
			t.Log.Printf("outage: %s: FAILED: %s", name, s.Error)
		}
	}()
	if act != nil {
		if err := act(); err != nil {
			s.Error = err.Error()
			return false
		}
	}
	if done == nil {
		s.Seconds = time.Since(s.from).Seconds()
		return true
	}
	var last error      // also if it answered again, but not for long enough
	var since time.Time // of the first of the good looks
	err := t.Within(ctx, limit, name, func() (bool, error) {
		began := time.Now()
		if err := done(ctx); err != nil {
			last, since = err, time.Time{}
			return false, nil
		}
		if since.IsZero() {
			since = began
		}
		return time.Since(since) >= t.steady, nil
	})
	if err != nil {
		s.Error = errors.Join(err, last).Error()
		return false
	}
	s.Seconds = since.Sub(s.from).Seconds()
	for _, n := range t.nodes {
		if t.reaches(n) {
			continue
		}
		list, err := t.link.containers(ctx, n)
		if err == nil {
			_, err = t.offline(ctx, n, list, smokeCommand("ping")...)
		}
		if err != nil {
			s.Unreached = append(s.Unreached, n)
		}
	}
	return true
}

// before fails if the app could not start offline for a reason that is known already: its images.
func (t *trial) before(ctx context.Context) error {
	var errs []error
	checked := map[string]bool{}
	for _, p := range slices.Concat(t.serving, t.clients) {
		for _, k := range slices.Concat(p.Spec.InitContainers, p.Spec.Containers) {
			if k.ImagePullPolicy == corev1.PullAlways {
				errs = append(errs, fmt.Errorf("%s of %s has imagePullPolicy Always, and would not start again offline", k.Name, p.Name))
			}
			if key := p.Spec.NodeName + " " + k.Image; !checked[key] {
				checked[key] = true
				if _, err := t.link.crictl(ctx, p.Spec.NodeName, "inspecti", "-q", k.Image); err != nil {
					errs = append(errs, fmt.Errorf("the image %s is not on %s: %w", k.Image, p.Spec.NodeName, err))
				}
			}
		}
	}
	return errors.Join(errs...)
}

// run takes the app through an outage. Steps that fail are in t.steps; the error is one of the runner.
func (t *trial) run(ctx context.Context) error {
	if err := t.find(ctx); err != nil {
		return err
	}
	serves := func(ctx context.Context) error { return t.serves(ctx, nil) }
	if !t.do(ctx, "images are on the nodes", t.offlineLimit, func() error { return t.before(ctx) }, serves) {
		return nil
	}
	defer t.gaps(context.WithoutCancel(ctx))
	if t.app.Outage.Brief {
		if err := t.briefly(ctx); err != nil {
			return err
		}
	}
	cut := time.Now()
	var uncut error
	t.do(ctx, "the link breaks", t.offlineLimit, func() error { uncut = t.link.do(ctx, "cut"); return uncut }, serves)
	if uncut != nil {
		return uncut
	}
	// On the core, as an admin would.
	if err := t.Kube.CoreV1().ConfigMaps(t.app.Namespace).Delete(ctx, deletedName, metav1.DeleteOptions{}); err != nil {
		return err
	}
	for _, name := range t.app.Outage.Serves {
		t.kill(ctx, name)
	}
	for i, n := range t.nodes {
		t.do(ctx, fmt.Sprintf("the services of host %d restart", i+1), t.offlineLimit, func() error { return t.link.do(ctx, "restart-services", n) }, serves)
	}
	for i, n := range t.nodes {
		t.killSystem(ctx, fmt.Sprintf("the network's pods on host %d die", i+1), n)
	}
	for i, n := range t.nodes {
		t.restartHosts(ctx, fmt.Sprintf("host %d restarts", i+1), n)
	}
	if t.app.Outage.AllHosts && len(t.nodes) > 1 {
		t.restartHosts(ctx, "all hosts restart at once", t.nodes...)
	}
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	t.reconnect(ctx, cut)
	return context.Cause(ctx)
}

// briefly cuts the link and restores it, without a restart of anything.
func (t *trial) briefly(ctx context.Context) error {
	var failed error
	t.do(ctx, "a brief one: the app notices", t.offlineLimit, func() error { failed = t.link.do(ctx, "cut"); return failed }, func(ctx context.Context) error {
		if err := t.serves(ctx, nil); err != nil {
			return err
		}
		lists, err := t.containers(ctx, t.nodes)
		if err == nil {
			_, err = atOnce(t.nodes, func(n string) (string, error) { return t.offline(ctx, n, lists[n], smokeCommand("offline")...) })
		}
		return err
	})
	if failed != nil {
		return failed
	}
	t.do(ctx, "a brief one: the core changes meanwhile", 0, func() error { return t.change("meanwhile") }, nil)
	if !t.do(ctx, "a brief one: the link is back", t.onlineLimit, func() error { failed = t.link.do(ctx, "restore"); return failed }, func(ctx context.Context) error {
		// Without a restart the kubelet may take five minutes to write again.
		if err := t.nodesBack(ctx, time.Time{}); err != nil {
			return err
		}
		return t.serves(ctx, nil)
	}) {
		return failed
	}
	t.do(ctx, "a brief one: the app has the changes", 0, func() error { return t.change("after") }, nil)
	return context.Cause(ctx)
}

// find lists the pods before the outage.
func (t *trial) find(ctx context.Context) (err error) {
	if t.serving, err = t.podsOf(ctx, t.app, t.app.Outage.Serves); err != nil {
		return err
	}
	if t.all, err = t.pods(ctx, t.app.Namespace, labels.Everything()); err != nil {
		return err
	}
	for _, p := range t.all {
		if strings.HasPrefix(p.Name, clientName+"-") {
			t.clients = append(t.clients, p)
		}
	}
	return nil
}

// kill kills the first container of a pod of the workload.
func (t *trial) kill(ctx context.Context, name string) {
	pods, err := t.podsOf(ctx, t.app, []string{name}) // the core still has them
	old := map[string]bool{}
	t.do(ctx, "a container of "+name+" dies", t.offlineLimit, func() error {
		if err != nil {
			return err
		}
		list, err := t.link.containers(ctx, pods[0].Spec.NodeName)
		if err != nil {
			return err
		}
		for _, k := range list {
			if k.pod() == string(pods[0].UID) && k.Metadata.Name == pods[0].Spec.Containers[0].Name {
				old[k.ID] = true
				_, err = t.link.crictl(ctx, pods[0].Spec.NodeName, "stop", "--timeout", "0", k.ID)
				return err
			}
		}
		return fmt.Errorf("%s does not run", pods[0].Name)
	}, func(ctx context.Context) error { return t.serves(ctx, old) })
}

// killSystem kills what gives the node's pods their network: its pods of kube-system.
func (t *trial) killSystem(ctx context.Context, name, node string) {
	old := map[string]bool{}
	list, err := t.link.containers(ctx, node)
	for _, k := range list {
		if k.Labels["io.kubernetes.pod.namespace"] == metav1.NamespaceSystem {
			old[k.ID] = true
		}
	}
	if err == nil && len(old) == 0 {
		t.notes = append(t.notes, "no pods of kube-system run on "+node+", so the outage has no step in which they die")
		return
	}
	t.do(ctx, name, t.offlineLimit, func() error {
		if err != nil {
			return err
		}
		_, err := t.link.crictl(ctx, node, append([]string{"stop", "--timeout", "0"}, slices.Sorted(maps.Keys(old))...)...)
		return err
	}, func(ctx context.Context) error { return t.serves(ctx, old) })
}

func (t *trial) restartHosts(ctx context.Context, name string, hosts ...string) {
	old := map[string]bool{}
	t.do(ctx, name, t.offlineLimit, func() error {
		lists, err := t.containers(ctx, hosts)
		if err != nil {
			return err
		}
		for n, list := range lists {
			t.restarted[n] = true
			for _, k := range list {
				old[k.ID] = true
			}
		}
		_, err = atOnce(hosts, func(n string) (bool, error) { return true, t.link.do(ctx, "restart-host", n) })
		return err
	}, func(ctx context.Context) error { return t.serves(ctx, old) })
}

// reconnect restores the link: all pods are those of before, nothing deleted comes back, controllers work.
func (t *trial) reconnect(ctx context.Context, cut time.Time) {
	t.restarted = nil
	recovers := slices.Concat(t.app.Outage.Serves, t.app.Outage.Recovers)
	if !t.do(ctx, "the link is back", t.onlineLimit, func() error { return t.link.do(ctx, "restore") }, func(ctx context.Context) error {
		if err := t.nodesBack(ctx, cut); err != nil {
			return err
		}
		if err := t.unready(ctx, t.app, recovers, false, nil); err != nil {
			return err
		}
		return t.serves(ctx, nil)
	}) {
		return
	}
	t.do(ctx, "no pod was replaced", 0, func() error { return t.sameUIDs(ctx) }, nil)
	t.do(ctx, "what the core deleted is gone", t.onlineLimit, nil, func(ctx context.Context) error {
		for _, p := range t.clients {
			code, err := t.inPod(ctx, p.Namespace, p.Name, apiName, "sh", "/scripts/api.sh", deletedName)
			if err != nil {
				return err
			}
			if code != "404" {
				return fmt.Errorf("the API on %s answers %s for a ConfigMap that was deleted", p.Spec.NodeName, code)
			}
		}
		return nil
	})
	t.do(ctx, "a change of the core arrives", 0, func() error { return t.change() }, nil)
}

// nodesBack fails until each node has a tunnel and its kubelet has written since the cut.
func (t *trial) nodesBack(ctx context.Context, cut time.Time) error {
	for _, name := range t.nodes {
		n, err := t.Kube.CoreV1().Nodes().Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		tunnel, ready := nodes.Condition(n, edgev1.ConditionEdgeConnected), nodes.Condition(n, corev1.NodeReady)
		if tunnel == nil || tunnel.Status != corev1.ConditionTrue || !nodes.IsReady(n) || !ready.LastHeartbeatTime.After(cut) {
			return fmt.Errorf("the node %s is not back", name)
		}
	}
	return nil
}

func (t *trial) sameUIDs(ctx context.Context) error {
	var errs []error
	for _, p := range t.all {
		if o := metav1.GetControllerOf(&p); o != nil && o.Kind == "Job" {
			continue // it may have ended
		}
		now, err := t.Kube.CoreV1().Pods(p.Namespace).Get(ctx, p.Name, metav1.GetOptions{})
		if client.IgnoreNotFound(err) != nil {
			return err
		}
		if err != nil || now.UID != p.UID {
			errs = append(errs, fmt.Errorf("the pod %s was replaced", p.Name))
		}
	}
	return errors.Join(errs...)
}

// gaps reads from the clients when the app answered, for the report.
func (t *trial) gaps(ctx context.Context) {
	files, err := atOnce(t.nodes, func(n string) (string, error) {
		list, err := t.link.containers(ctx, n)
		if err != nil {
			return "", err
		}
		return t.offline(ctx, n, list, "cat", "/state/answers")
	})
	if err != nil {
		t.Log.Printf("no gaps of some clients: %v", err)
	}
	var all []time.Time
	for _, f := range files {
		all = append(all, answers(f)...)
	}
	slices.SortFunc(all, time.Time.Compare)
	for _, s := range t.steps {
		s.Gap = gap(all, s.from, s.to).Seconds()
	}
}
