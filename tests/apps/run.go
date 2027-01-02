package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	"sigs.k8s.io/controller-runtime/pkg/client"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/controller/nodes"
	"github.com/2youio/2k8s-edge/tests/internal/results"
	"github.com/2youio/2k8s-edge/tests/internal/target"
)

const (
	metaFile = "run.json"
	logFile  = "run.log"

	// annotationApp is on the run's namespace: the app.
	annotationApp = "apps.2you.io/app"
	// installedName is a ConfigMap there, made when the app was installed: the apiserver's clock counts.
	installedName = "installed"
)

// toolsImage has kubectl, helm, curl and jq, for the scripts that talk to the cluster.
const toolsImage = "docker.io/alpine/k8s:1.37.4@sha256:cab28545efcaa712d0493994d01040683f625ee4db65aa43c37d8e666a65a887"

type cluster struct {
	*target.Cluster
	conf *rest.Config
	exec execFunc
	timing
}

// timing is how long the runner waits for an app.
type timing struct {
	ready        time.Duration // for an app to be ready after the install
	finish       time.Duration // for an operator to finish its custom resources
	script       time.Duration // for one script
	offlineLimit time.Duration // for an app to serve again offline
	onlineLimit  time.Duration // for all to work after the reconnect
	steady       time.Duration // how long it must go on to serve
	look         time.Duration // between looks at the taints
}

var defaultTiming = timing{ready: 15 * time.Minute, finish: 2 * time.Minute, script: 15 * time.Minute,
	offlineLimit: 5 * time.Minute, onlineLimit: 10 * time.Minute, steady: 10 * time.Second, look: 10 * time.Second}

// onCoreSuffix is on the ID of the part of a run on core nodes. Its containers have the ID of the run.
const onCoreSuffix = "-core"

// undoTimeout is for a whole clean-up.
const undoTimeout = 30 * time.Minute

func connect(kubeconfig, name string, out io.Writer) (*cluster, error) {
	c, conf, err := target.Connect(kubeconfig, name, "2k8s-edge-apps", log.New(out, "", log.Ltime))
	if err != nil {
		return nil, err
	}
	return &cluster{Cluster: c, conf: conf, exec: podExec(c, conf), timing: defaultTiming}, nil
}

// pass is an app on some nodes.
type pass struct {
	Target target.Kind `json:"target"`
	Nodes  []string    `json:"nodes"`
	Site   string      `json:"site,omitempty"`
	Steps  []*step     `json:"steps,omitempty"` // of smoke and outage
	// Tests are those of the suite, Again those that were run a second time.
	Tests  map[string]results.Result `json:"tests,omitempty"`
	Again  map[string]results.Result `json:"again,omitempty"`
	Broken []string                  `json:"broken,omitempty"` // failures of the suite outside its tests
	// Errors are why a way did not come to its end, by way.
	Errors     map[string]string `json:"errors,omitempty"`
	PodsByNode map[string]int    `json:"podsByNode,omitempty"`
	Elsewhere  []string          `json:"elsewhere,omitempty"`
}

// final is how a test ended, with its second try.
func (p *pass) final(test string) results.Result {
	r := p.Tests[test]
	if again, ok := p.Again[test]; ok && r.Status == results.Failed && again.Status != results.NotRun {
		return again
	}
	return r
}

// failed lists the tests of the suite that failed in all tries, and have no exception.
func (p *pass) failed(a *app) []string {
	var out []string
	for _, name := range slices.Sorted(maps.Keys(p.Tests)) {
		if p.Tests[name].Status == results.Failed && p.final(name).Status != results.Passed && a.excused(name) == nil {
			out = append(out, name)
		}
	}
	return out
}

// run is an app's run, kept beside its results.
type run struct {
	ID         string    `json:"id"`
	App        string    `json:"app"`
	Version    string    `json:"version"`
	Kubernetes string    `json:"kubernetes"`
	Edge       string    `json:"edge,omitempty"` // the version of 2k8s-kube-api on the nodes
	Ways       []string  `json:"ways"`
	Started    time.Time `json:"started"`
	Ended      time.Time `json:"ended"`
	// Lacks is why the app was not installed.
	Lacks   []string `json:"lacks,omitempty"`
	Left    []string `json:"left,omitempty"` // ways that were not run, with the reason
	Stopped string   `json:"stopped,omitempty"`
	Passes  []*pass  `json:"passes,omitempty"` // the second is on core nodes, for what failed
	Notes   []string `json:"notes,omitempty"`

	dir string
	app *app
}

func (r *run) save() error {
	data, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(r.dir, metaFile), append(data, '\n'), 0o644)
}

func loadRun(dir, corpus string) (*run, error) {
	data, err := os.ReadFile(filepath.Join(dir, metaFile))
	if err != nil {
		return nil, err
	}
	r := &run{dir: dir}
	if err = json.Unmarshal(data, r); err != nil {
		return nil, fmt.Errorf("%s: %w", filepath.Join(dir, metaFile), err)
	}
	r.app, err = loadApp(filepath.Join(corpus, r.App))
	return r, err
}

var errInterrupted = errors.New("interrupted")

// runApp does a whole run of an app. The error is one of the runner; what the app did wrong is in the run.
func (c *cluster) runApp(ctx context.Context, a *app, o options) (*run, error) {
	r := &run{ID: target.NewID(true), App: a.Name, Version: a.Version, Started: time.Now().UTC(), app: a,
		Ways: slices.DeleteFunc(a.ways(), func(w string) bool { return len(o.ways) > 0 && !slices.Contains(o.ways, w) })}
	if i := slices.Index(r.Ways, "outage"); i >= 0 && o.link == "" {
		r.Ways = slices.Delete(r.Ways, i, i+1)
		r.Left = append(r.Left, "outage: "+errNoLink.Error())
	}
	if len(r.Ways) == 0 {
		return nil, fmt.Errorf("%s has nothing to run: %s", a.Name, strings.Join(append(r.Left, "of the ways it has "+strings.Join(a.ways(), ", ")), "; "))
	}
	version, err := c.Version()
	if err != nil {
		return nil, err
	}
	r.Kubernetes = version
	if err = c.Free(ctx); err != nil {
		return nil, err
	}
	plan, err := c.plan(ctx, o.target, o, a)
	if err != nil {
		return nil, err
	}
	r.Edge = edgeVersion(plan.Targets)
	r.Notes = plan.Notes
	if s := shortestAutonomy(plan.Targets); s != nil && slices.Contains(r.Ways, "outage") {
		r.Notes = append(r.Notes, fmt.Sprintf("the core evicts pods from a node it has not heard of for %d s, so a longer outage replaces them", *s))
	}
	if r.dir, err = filepath.Abs(filepath.Join(o.results, a.Name+"-"+r.ID)); err != nil {
		return nil, err
	}
	if err = os.MkdirAll(r.dir, 0o755); err != nil {
		return nil, err
	}
	if r.Lacks, err = c.lacks(ctx, a, o, plan.Targets); err != nil || len(r.Lacks) > 0 {
		r.Ended = time.Now().UTC()
		return r, errors.Join(err, r.save())
	}
	logs, err := os.Create(filepath.Join(r.dir, logFile))
	if err != nil {
		return nil, err
	}
	defer logs.Close()
	b, l, err := c.tools(a, o, r.ID, r.dir, logs)
	if err != nil {
		return nil, err
	}
	defer b.close()

	c.Log.Printf("%s %s: %s on %s; results in %s", a.Name, a.Version, strings.Join(r.Ways, ", "), strings.Join(plan.TargetNames(), ", "), r.dir)
	p := &pass{Target: plan.Kind, Nodes: plan.TargetNames(), Site: plan.InSite}
	r.Passes = append(r.Passes, p)
	err = c.onNodes(ctx, a, o, r, p, plan, b, l, nil)
	if failed := p.failed(a); err == nil && ctx.Err() == nil && o.target != target.Core && len(failed) > 0 {
		err = c.onCore(ctx, a, o, r, b, l, failed)
	}
	r.Ended = time.Now().UTC()
	if ctx.Err() != nil {
		r.Stopped = context.Cause(ctx).Error()
	} else if err != nil {
		r.Stopped = err.Error()
	}
	return r, errors.Join(err, r.save())
}

// tools are what a run does things with outside the API: containers on this host, and the link.
func (c *cluster) tools(a *app, o options, id, dir string, out io.Writer) (*box, *link, error) {
	b := &box{command: o.command, results: dir, id: strings.TrimSuffix(id, onCoreSuffix), log: out}
	var err error
	if b.cache, err = cacheDir(o.cache); err != nil {
		return nil, nil, err
	}
	if err = writeScripts(b.scripts()); err != nil {
		return nil, nil, err
	}
	b.kubeconfig, err = writeKubeconfig(c.conf, a.Namespace)
	return b, &link{command: o.command, program: o.link, log: out}, err
}

// onCore repeats tests on core nodes: what fails there too is not the edge's problem.
func (c *cluster) onCore(ctx context.Context, a *app, o options, r *run, b *box, l *link, failed []string) error {
	plan, err := c.plan(ctx, target.Core, o, a)
	if err == nil && len(plan.Targets) == 0 {
		err = errors.New("no core node")
	}
	if err != nil {
		r.Notes = append(r.Notes, fmt.Sprintf("the tests that failed were not tried on core nodes: %v", err))
		return nil
	}
	c.Log.Printf("%s: %d failed tests again, on core nodes", a.Name, len(failed))
	p := &pass{Target: target.Core, Nodes: plan.TargetNames()}
	r.Passes = append(r.Passes, p)
	return c.onNodes(ctx, a, o, r, p, plan, b, l, failed)
}

func (c *cluster) plan(ctx context.Context, kind target.Kind, o options, a *app) (*target.Plan, error) {
	all, err := c.NodeList(ctx)
	if err != nil {
		return nil, err
	}
	s := target.Selection{Kind: kind, Nodes: o.nodes, Site: o.site, Lift: o.lift, SiteLocal: "as-is", Least: 1, What: a.Name}
	if kind != o.target {
		s.Nodes, s.Site = nil, ""
	}
	return target.Choose(all, s)
}

func shortestAutonomy(targets []corev1.Node) *int64 {
	var shortest *int64
	for i := range targets {
		if s := nodes.AutonomySeconds(&targets[i]); s != nil && (shortest == nil || *s < *shortest) {
			shortest = s
		}
	}
	return shortest
}

func edgeVersion(targets []corev1.Node) string {
	versions := map[string]bool{}
	for _, n := range targets {
		var v edgev1.Versions
		if json.Unmarshal([]byte(n.Annotations[edgev1.AnnotationVersion]), &v) == nil && v.KubeAPI != "" {
			versions[v.KubeAPI] = true
		}
	}
	return strings.Join(slices.Sorted(maps.Keys(versions)), ", ")
}

// runNamespace is what a clean-up finds a run by.
func runNamespace(a *app, id string) *corev1.Namespace {
	return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: id, Labels: map[string]string{target.KeyRun: id}, Annotations: map[string]string{annotationApp: a.Name}}}
}

// onNodes installs the app on the nodes of a plan, tests it there and puts the cluster back. only are tests of the
// suite, nil for all ways.
func (c *cluster) onNodes(ctx context.Context, a *app, o options, r *run, p *pass, plan *target.Plan, b *box, l *link, only []string) (err error) {
	id := r.ID
	if only != nil {
		id += onCoreSuffix // a run of its own, with a clean-up of its own
	}
	before, err := c.takeInventory(ctx)
	if err != nil {
		return err
	}
	if slices.Contains(before["namespaces"], a.Namespace) {
		return fmt.Errorf("the namespace %s is there already", a.Namespace)
	}
	ns, err := c.Kube.CoreV1().Namespaces().Create(ctx, runNamespace(a, id), metav1.CreateOptions{})
	if err != nil {
		return err
	}
	defer func() {
		c.Log.Print("putting the cluster back")
		undoing, cancel := context.WithTimeout(context.WithoutCancel(ctx), undoTimeout)
		defer cancel()
		notes, uerr := c.undo(undoing, a, id, b, l)
		r.Notes = append(r.Notes, notes...)
		if uerr != nil {
			uerr = fmt.Errorf("the cluster is not put back: %w\n  try again: apps clean-up %s -run %s", uerr, c.Flags, id)
		}
		err = errors.Join(err, uerr)
	}()
	if err = c.keepInventory(ctx, id, before); err != nil {
		return err
	}
	if err = c.PauseAll(ctx, o.pause, id); err != nil {
		return err
	}
	if err = c.Place(ctx, plan, id, ns.CreationTimestamp); err != nil {
		return err
	}
	watching, done := context.WithCancel(context.WithoutCancel(ctx))
	defer done()
	seen, err := c.Observe(watching, func(ns *corev1.Namespace) bool { return a.owns(ns.Name) })
	if err != nil {
		return err
	}
	defer func() { p.PodsByNode, p.Elsewhere, _ = seen.Seen(p.Nodes) }()
	outer := ctx
	ctx, end := context.WithCancelCause(ctx)
	kept := make(chan []string)
	go func() { kept <- c.keepClosed(ctx, end, seen, id, p.Nodes) }()
	defer func() {
		end(nil)
		r.Notes = append(r.Notes, <-kept...)
	}()

	p.Errors = map[string]string{}
	c.Log.Printf("installing %s", a.Name)
	if err := c.deploy(ctx, a, b, l, id, p.Nodes); err != nil {
		p.Errors["install"] = err.Error()
		c.keepState(ctx, a, b, "install", only != nil, before)
		return endedBy(outer, ctx)
	}
	for _, way := range r.Ways {
		if only != nil && way != "suite" {
			continue
		}
		c.Log.Printf("%s: %s", a.Name, way)
		var err error
		done := len(p.Steps)
		switch way {
		case "smoke":
			err = c.smoke(ctx, a, id, p)
		case "outage":
			err = c.outage(ctx, a, r, p, b, l)
		case "suite":
			err = c.suite(ctx, a, p, b, only)
		}
		if ctx.Err() != nil {
			return endedBy(outer, ctx)
		}
		if err != nil {
			p.Errors[way] = err.Error()
			c.Log.Printf("%s: %s: %v", a.Name, way, err)
		}
		if err != nil || slices.ContainsFunc(p.Steps[done:], func(s *step) bool { return s.Error != "" }) {
			c.keepState(ctx, a, b, way, only != nil, before)
		}
	}
	return nil
}

// keepState is for whoever looks for the reason of a failure: the app is removed after it.
func (c *cluster) keepState(ctx context.Context, a *app, b *box, way string, onCore bool, before inventory) {
	if onCore {
		way += onCoreSuffix
	}
	made, err := c.namespaces(ctx, a, before)
	if err != nil {
		c.Log.Printf("the namespaces of %s: %v", a.Name, err)
	}
	all := append(a.uses(), made...)
	slices.Sort(all)
	if err := b.run(ctx, script{app: a, image: toolsImage, path: "/runner/state.sh", args: append([]string{way}, slices.Compact(all)...), limit: c.script}); err != nil {
		c.Log.Printf("the state of %s is not kept: %v", a.Name, err)
	}
}

// endedBy is why ctx ended, nil if outer did: the caller sees that too.
func endedBy(outer, ctx context.Context) error {
	if outer.Err() != nil {
		return nil
	}
	return context.Cause(ctx)
}

// keepClosed looks after the nodes until ctx ends, and ends it if something closes those under test.
func (c *cluster) keepClosed(ctx context.Context, end context.CancelCauseFunc, seen *target.Observer, id string, targets []string) []string {
	noted := map[string]bool{}
	_ = target.Every(ctx, c.look, func() (bool, error) {
		notes, err := c.KeepClosed(ctx, seen, id, targets)
		if ctx.Err() != nil {
			return true, nil
		}
		for _, n := range notes {
			noted[n] = true
		}
		if err != nil {
			end(err)
		}
		return false, nil
	})
	return slices.Sorted(maps.Keys(noted))
}

func (s install) env() map[string]string {
	values, manifest := s.Values, s.Manifest
	if values != "" {
		values = mounted(values)
	}
	if manifest != "" && !isURL(manifest) {
		manifest = mounted(manifest)
	}
	return map[string]string{"STEP_CHART": s.Chart, "STEP_REPO": s.Repo, "STEP_VERSION": s.Version, "STEP_VALUES": values,
		"STEP_RELEASE": s.Release, "STEP_MANIFEST": manifest, "STEP_SHA256": s.SHA256}
}

func (b *box) step(ctx context.Context, a *app, s install, what string, limit time.Duration) error {
	run := script{app: a, image: toolsImage, path: "/runner/install.sh", args: []string{what}, env: s.env(), limit: limit}
	if s.Script != "" {
		run.path = mounted(s.Script)
	}
	return b.run(ctx, run)
}

// deploy brings the app's images to the nodes and installs it.
func (c *cluster) deploy(ctx context.Context, a *app, b *box, l *link, id string, nodes []string) error {
	for _, name := range a.nodeImages() {
		if err := b.load(ctx, l, a, name, nodes); err != nil {
			return err
		}
	}
	return c.install(ctx, a, b, id)
}

func (c *cluster) install(ctx context.Context, a *app, b *box, id string) error {
	_, err := c.Kube.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: a.Namespace,
		Labels: map[string]string{"pod-security.kubernetes.io/enforce": "privileged"}}}, metav1.CreateOptions{})
	if err != nil {
		return err
	}
	for _, s := range a.Install {
		if err := b.step(ctx, a, s, "install", c.script); err != nil {
			return err
		}
	}
	if err := c.waitReady(ctx, a, a.Ready, true, nil); err != nil {
		return err
	}
	_, err = c.Kube.CoreV1().ConfigMaps(id).Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: installedName}}, metav1.CreateOptions{})
	return err
}

// smoke writes data, restarts the app's pods and reads the data.
func (c *cluster) smoke(ctx context.Context, a *app, id string, p *pass) error {
	if err := c.startClients(ctx, a, id, p.Nodes); err != nil {
		return err
	}
	value := valueOf(id)
	try := func(name string, f func() error) bool {
		s := &step{Name: "smoke: " + name}
		p.Steps = append(p.Steps, s)
		began := time.Now()
		if err := f(); err != nil {
			s.Error = err.Error()
		}
		s.Seconds = time.Since(began).Seconds()
		return s.Error == ""
	}
	check := func() error {
		for _, n := range p.Nodes {
			if _, err := c.ask(ctx, a, n, "check", value); err != nil {
				return err
			}
		}
		return nil
	}
	if !try("data is written", func() error {
		if _, err := c.ask(ctx, a, p.Nodes[0], "write", value); err != nil {
			return err
		}
		return check()
	}) {
		return nil
	}
	names := a.Ready
	if a.Outage != nil {
		names = a.Outage.Serves
	}
	try("the data is there after a restart of the pods", func() error { return c.restartPods(ctx, a, names, check) })
	return nil
}

// valueOf is what a run writes as data.
func valueOf(id string) string { return "value-" + id }

// restartPods deletes the pods of the workloads and waits until the app works again.
func (c *cluster) restartPods(ctx context.Context, a *app, names []string, check func() error) error {
	pods, err := c.podsOf(ctx, a, names)
	if err != nil {
		return err
	}
	old := map[types.UID]bool{}
	for _, p := range pods {
		old[p.UID] = true
		if err := client.IgnoreNotFound(c.Kube.CoreV1().Pods(p.Namespace).Delete(ctx, p.Name, metav1.DeleteOptions{})); err != nil {
			return err
		}
	}
	if err := c.Within(ctx, c.Gone, "stop the pods", func() (bool, error) {
		for _, p := range pods {
			now, err := c.Kube.CoreV1().Pods(p.Namespace).Get(ctx, p.Name, metav1.GetOptions{})
			if client.IgnoreNotFound(err) != nil {
				return false, err
			}
			if err == nil && now.UID == p.UID {
				return false, nil
			}
		}
		return true, nil
	}); err != nil {
		return err
	}
	if err := c.waitReady(ctx, a, names, false, old); err != nil {
		return err
	}
	return c.Until(ctx, c.offlineLimit, "read the data", check)
}

func (c *cluster) outage(ctx context.Context, a *app, r *run, p *pass, b *box, l *link) error {
	if p.Errors["smoke"] == "" && len(p.Steps) == 0 {
		if err := c.smoke(ctx, a, r.ID, p); err != nil {
			return err
		}
	}
	if p.Errors["smoke"] != "" || slices.ContainsFunc(p.Steps, func(s *step) bool { return s.Error != "" }) {
		return errors.New("not started, as the app does not work online")
	}
	t := &trial{cluster: c, link: l, app: a, nodes: p.Nodes, value: valueOf(r.ID), restarted: map[string]bool{}}
	t.change = func(when ...string) error {
		return b.run(ctx, script{app: a, image: toolsImage, path: mounted(a.Outage.Change), args: when, limit: c.onlineLimit})
	}
	err := t.run(ctx)
	p.Steps = append(p.Steps, t.steps...)
	r.Notes = append(r.Notes, t.notes...)
	return errors.Join(err, l.do(context.WithoutCancel(ctx), "restore"))
}

// maxAgain is how many failed tests are tried again on the same nodes. More have a common reason.
const maxAgain = 20

// suite runs the project's tests. Some that failed without an exception are run once more, but not on core nodes.
func (c *cluster) suite(ctx context.Context, a *app, p *pass, b *box, only []string) error {
	image, err := b.image(ctx, a, a.Suite.Image)
	if err != nil {
		return err
	}
	try := func(name string, only []string) (map[string]results.Result, []string, error) {
		dir := filepath.Join(b.results, name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, nil, err
		}
		var skips []string
		for _, s := range a.Suite.Skip {
			skips = append(skips, s.Tests)
		}
		env := map[string]string{"SKIP": strings.Join(skips, "|"), "RESULTS": "/results/" + name, "NODES": strings.Join(p.Nodes, " ")}
		if only != nil {
			if err := os.WriteFile(filepath.Join(dir, "only.txt"), []byte(strings.Join(only, "\n")+"\n"), 0o644); err != nil {
				return nil, nil, err
			}
			env["ONLY"] = "/results/" + name + "/only.txt"
		}
		run := script{app: a, image: image, path: mounted(a.Suite.Run), env: env, limit: a.Suite.Limit.Duration}
		if a.Suite.Pod {
			env["RUN"], env["IMAGE"] = run.path, image
			run.path, run.image = "/runner/suite-pod.sh", toolsImage
		}
		rerr := b.run(ctx, run)
		tests, broken, err := readSuite(dir)
		if ctx.Err() != nil {
			return tests, broken, context.Cause(ctx)
		}
		if err != nil {
			return nil, broken, errors.Join(rerr, err)
		}
		// Failed tests make the script fail, and are results. Without them its error is one of its own.
		if rerr != nil && len(broken) == 0 && !slices.ContainsFunc(slices.Collect(maps.Values(tests)), func(r results.Result) bool { return r.Status == results.Failed }) {
			return tests, broken, rerr
		}
		return tests, broken, nil
	}
	name := "suite"
	if p.Target == target.Core {
		name = "suite-core"
	}
	if p.Tests, p.Broken, err = try(name, only); err != nil {
		return err
	}
	if failed := p.failed(a); len(failed) > 0 && len(failed) <= maxAgain && p.Target != target.Core {
		c.Log.Printf("%s: %d tests failed, once more", a.Name, len(failed))
		p.Again, _, err = try(name+"-again", failed)
	}
	return err
}

// readSuite reads the JUnit files that a suite has left.
func readSuite(dir string) (map[string]results.Result, []string, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*.xml"))
	if err != nil {
		return nil, nil, err
	}
	tests := map[string]results.Result{}
	var broken []string
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			return nil, nil, err
		}
		more, bad, err := results.Tests(data)
		broken = append(broken, bad...)
		if err != nil && !errors.Is(err, results.ErrNoTests) {
			return nil, broken, fmt.Errorf("%s: %w", f, err)
		}
		for name, r := range more {
			results.Add(tests, name, r)
		}
	}
	if len(tests) == 0 {
		return nil, broken, errors.New("the suite left no results")
	}
	return tests, broken, nil
}

// undo takes back all a run did, and goes on after an error. The run's namespace goes last: a later clean-up finds the run by it.
func (c *cluster) undo(ctx context.Context, a *app, id string, b *box, l *link) (notes []string, err error) {
	errs := []error{b.stop(ctx)} // may hold nils
	if l.program != "" {
		errs = append(errs, l.do(ctx, "restore"))
	}
	own := []string{id}
	// Without an inventory the run was killed before it changed anything.
	before, err := c.readInventory(ctx, id)
	if client.IgnoreNotFound(err) != nil {
		errs = append(errs, err)
	} else if err == nil {
		namespaces, nerr := c.namespaces(ctx, a, before)
		own = append(own, namespaces...)
		var installed metav1.Time
		if m, err := c.Kube.CoreV1().ConfigMaps(id).Get(ctx, installedName, metav1.GetOptions{}); err == nil {
			installed = m.CreationTimestamp
		}
		left, serr := c.sweep(ctx, a, before, installed.Time, func() error {
			var errs []error
			for _, s := range slices.Backward(a.Install) {
				errs = append(errs, b.step(ctx, a, s, "uninstall", c.script))
			}
			return errors.Join(errs...)
		})
		errs = append(errs, nerr, serr)
		for _, o := range left {
			notes = append(notes, o+" was made during the run and is left: delete it if the app or a test made it")
		}
	}
	moved, err := c.Restore(ctx, id, own)
	errs = append(errs, err)
	for _, m := range moved {
		notes = append(notes, "a pod of the platform had moved to a node under test, and was deleted there: "+m)
	}
	if err = errors.Join(errs...); err != nil {
		return notes, err
	}
	if err = client.IgnoreNotFound(c.Kube.CoreV1().Namespaces().Delete(ctx, id, metav1.DeleteOptions{})); err != nil {
		return notes, err
	}
	return notes, c.WaitGone(ctx, []string{id})
}

// writeKubeconfig writes one with the rights of conf and a default namespace to a directory of its own, for the scripts.
func writeKubeconfig(conf *rest.Config, namespace string) (string, error) {
	conf = rest.CopyConfig(conf)
	if err := rest.LoadTLSFiles(conf); err != nil {
		return "", err
	}
	if conf.ExecProvider != nil || conf.AuthProvider != nil {
		return "", errors.New("the kubeconfig gets its token from a program, which the containers do not have: use one with a token or a certificate")
	}
	token := conf.BearerToken
	if token == "" && conf.BearerTokenFile != "" {
		data, err := os.ReadFile(conf.BearerTokenFile)
		if err != nil {
			return "", err
		}
		token = strings.TrimSpace(string(data))
	}
	k := clientcmdapi.NewConfig()
	k.Clusters["test"] = &clientcmdapi.Cluster{Server: conf.Host, CertificateAuthorityData: conf.CAData, InsecureSkipTLSVerify: conf.Insecure, TLSServerName: conf.ServerName}
	k.AuthInfos["test"] = &clientcmdapi.AuthInfo{Token: token, ClientCertificateData: conf.CertData, ClientKeyData: conf.KeyData, Username: conf.Username, Password: conf.Password}
	k.Contexts["test"] = &clientcmdapi.Context{Cluster: "test", AuthInfo: "test", Namespace: namespace}
	k.CurrentContext = "test"
	dir, err := os.MkdirTemp("", "apps-") // 0700
	if err != nil {
		return "", err
	}
	file := filepath.Join(dir, "config")
	return file, clientcmd.WriteToFile(*k, file)
}

func cacheDir(dir string) (string, error) {
	if dir == "" {
		base, err := os.UserCacheDir()
		if err != nil {
			return "", err
		}
		dir = filepath.Join(base, "2k8s-edge-apps")
	}
	dir, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	return dir, os.MkdirAll(dir, 0o755)
}
