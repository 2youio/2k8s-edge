// Command apps runs other projects' apps, with their own tests, on the edge nodes of a test cluster, online and
// through an outage. See README.md.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/2youio/2k8s-edge/tests/internal/target"
)

const usage = `usage: apps <command> [flags]

  run       run apps of the corpus, all without names: run [flags] [APP...]
  clean-up  undo what a killed run left on a cluster
  list      list the apps of the corpus
  report    print the report of a run again: report [flags] DIR
  table     list the results of runs, for docs/apps.md: table [flags] DIR...
`

// Exit codes: an app failed, or the runner did.
const (
	exitFailed = 1
	exitError  = 2
)

const defaultCorpus = "tests/apps/corpus"

func main() {
	signals := make(chan os.Signal, 4)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	signal.Ignore(syscall.SIGPIPE) // "| tee" dies of the same Ctrl-C, and the clean-up must still run
	os.Exit(program(os.Args[1:], signals, os.Stdout, os.Stderr))
}

func program(args []string, signals <-chan os.Signal, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return exitError
	}
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	go func() {
		select {
		case <-signals:
			fmt.Fprintln(stderr, "stopping; the cluster is put back first")
			cancel(errInterrupted)
		case <-ctx.Done():
		}
	}()
	ok, err := false, error(nil)
	switch args[0] {
	case "run":
		ok, err = runCommand(ctx, args[1:], stdout, stderr)
	case "clean-up":
		ok, err = true, cleanUpCommand(ctx, args[1:], stderr)
	case "list":
		ok, err = true, listCommand(args[1:], stdout, stderr)
	case "report":
		ok, err = reportCommand(args[1:], stdout, stderr)
	case "table":
		ok, err = true, tableCommand(args[1:], stdout, stderr)
	default:
		err = fmt.Errorf("unknown command %q\n%s", args[0], usage)
	}
	switch {
	case errors.Is(err, flag.ErrHelp):
		return 0
	case err != nil:
		fmt.Fprintln(stderr, "error:", err)
		return exitError
	case !ok:
		return exitFailed
	}
	return 0
}

// list is a flag that takes comma-separated values and may be repeated.
type list []string

func (l *list) String() string { return strings.Join(*l, ",") }

func (l *list) Set(s string) error {
	*l = append(*l, strings.Split(s, ",")...)
	return nil
}

type options struct {
	kubeconfig, context, confirm string
	target                       target.Kind
	nodes, lift, pause           list
	site                         string
	ways, has                    list
	link, cache                  string
	corpus, results              string
	machine                      string
	apps                         []string
	command                      commander
}

func newFlags(name string, stderr io.Writer) *flag.FlagSet {
	f := flag.NewFlagSet(name, flag.ContinueOnError)
	f.SetOutput(stderr)
	return f
}

// shared are the flags of both run and clean-up.
func (o *options) shared(f *flag.FlagSet) {
	f.StringVar(&o.kubeconfig, "kubeconfig", "", "kubeconfig file; default as kubectl's")
	f.StringVar(&o.context, "context", "", "context of the cluster to test, required")
	f.StringVar(&o.corpus, "corpus", defaultCorpus, "directory of the apps")
	f.StringVar(&o.link, "link", "", "program that cuts the link and restarts hosts, such as tests/cluster/link.sh; without it no outage is tested")
	f.StringVar(&o.cache, "cache", "", "directory that the scripts keep downloads in; default in the user's cache")
}

func parseRun(argv []string, stderr io.Writer) (options, error) {
	o := options{command: command}
	f := newFlags("run", stderr)
	o.shared(f)
	f.StringVar(&o.confirm, "confirm-test-cluster", "", "the same context again: it is a cluster for testing, and may be disturbed")
	f.StringVar((*string)(&o.target), "target", string(target.Edge), "nodes to test: 2k8s-edge, kubeedge or core")
	f.Var(&o.nodes, "nodes", "only these nodes of the target kind")
	f.StringVar(&o.site, "site", "", "only edge nodes of this site")
	f.Var(&o.lift, "lift-taint", "key of one more taint to take off the target nodes for the run")
	f.Var(&o.pause, "pause", "namespace/name of a Deployment to scale to zero for the run, such as one that puts taints back")
	f.Var(&o.ways, "ways", "only these of "+strings.Join(ways, ", "))
	f.Var(&o.has, "has", "what the cluster has for apps that need it, and the runner cannot see: network-policy, device, block-device")
	f.StringVar(&o.machine, "machine", "", "only apps for this machine: ci or big")
	f.StringVar(&o.results, "results", "apps-results", "directory the results are kept in")
	if err := f.Parse(argv); err != nil {
		return o, err
	}
	o.apps = f.Args()
	return o, o.check()
}

var errNoContext = errors.New("-context is required: the runner does not use the current context")

func (o *options) check() error {
	switch {
	case o.context == "":
		return errNoContext
	case o.confirm != o.context:
		return fmt.Errorf("a run changes taints, restarts hosts, and installs apps with rights on the whole cluster: "+
			"if %q is a cluster for testing, repeat its name with -confirm-test-cluster", o.context)
	case o.target != target.Edge && o.target != target.KubeEdge && o.target != target.Core:
		return fmt.Errorf("unknown target %q", o.target)
	case o.target != target.Edge && o.link != "":
		return errors.New("-link is only for 2k8s-edge nodes")
	case slices.Contains(o.ways, "outage") && o.link == "":
		return fmt.Errorf("-ways outage: %w", errNoLink)
	}
	for _, w := range o.ways {
		if !slices.Contains(ways, w) {
			return fmt.Errorf("-ways: unknown %q", w)
		}
	}
	for _, h := range o.has {
		if _, ok := needs[h]; !ok {
			return fmt.Errorf("-has: unknown %q", h)
		}
	}
	for _, d := range o.pause {
		if ns, name, ok := strings.Cut(d, "/"); !ok || ns == "" || name == "" {
			return fmt.Errorf("-pause is %q, not namespace/name", d)
		}
	}
	return nil
}

func onlyFor(machine string, apps []*app) []*app {
	return slices.DeleteFunc(apps, func(a *app) bool { return machine != "" && a.Machine != machine })
}

func runCommand(ctx context.Context, argv []string, stdout, stderr io.Writer) (bool, error) {
	o, err := parseRun(argv, stderr)
	if err != nil {
		return false, err
	}
	apps, err := loadApps(o.corpus, o.apps)
	if err != nil {
		return false, err
	}
	if apps = onlyFor(o.machine, apps); len(apps) == 0 {
		return false, errors.New("no app to run")
	}
	if err = o.command(ctx, io.Discard, stderr, "docker", "version"); err != nil {
		return false, fmt.Errorf("the scripts of the apps run in Docker: %w", err)
	}
	c, err := connect(o.kubeconfig, o.context, stderr)
	if err != nil {
		return false, err
	}
	return c.runApps(ctx, apps, o, stdout)
}

// runApps runs them one after another. An error of the runner ends it, as the cluster may not be as it was.
func (c *cluster) runApps(ctx context.Context, apps []*app, o options, stdout io.Writer) (bool, error) {
	all := true
	for _, a := range apps {
		r, err := c.runApp(ctx, a, o)
		if r != nil {
			ok, werr := writeReport(r, stdout)
			all, err = all && ok, errors.Join(err, werr)
		}
		if err != nil {
			return false, fmt.Errorf("%s: %w", a.Name, err)
		}
		if ctx.Err() != nil {
			return false, nil // the report says it
		}
	}
	return all, nil
}

func cleanUpCommand(ctx context.Context, argv []string, stderr io.Writer) error {
	o := options{command: command}
	f := newFlags("clean-up", stderr)
	o.shared(f)
	id := f.String("run", "", "the run to undo, or \"all\"; without it the runs found are listed")
	if err := f.Parse(argv); err != nil {
		return err
	}
	if o.context == "" {
		return errNoContext
	}
	c, err := connect(o.kubeconfig, o.context, stderr)
	if err != nil {
		return err
	}
	return c.cleanUp(ctx, o, *id)
}

// cleanUp undoes killed runs: what is on the cluster says of which app they were.
func (c *cluster) cleanUp(ctx context.Context, o options, id string) error {
	ctx, cancel := context.WithTimeout(ctx, undoTimeout)
	defer cancel()
	dir, err := os.MkdirTemp("", "apps-clean-up-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	return c.CleanUp(ctx, id, target.IsApp, func(ctx context.Context, id string) ([]string, error) {
		ns, err := c.Kube.CoreV1().Namespaces().Get(ctx, id, metav1.GetOptions{})
		if err != nil {
			return nil, err
		}
		a, err := loadApp(filepath.Join(o.corpus, ns.Annotations[annotationApp]))
		if err != nil {
			return nil, err
		}
		b, l, err := c.tools(a, o, id, dir, c.Log.Writer())
		if err != nil {
			return nil, err
		}
		defer b.close()
		if l.program == "" && a.has("outage") {
			c.Log.Print("without -link the link is not restored, should the run have cut it")
		}
		return c.undo(ctx, a, id, b, l)
	})
}

func listCommand(argv []string, stdout, stderr io.Writer) error {
	f := newFlags("list", stderr)
	corpus := f.String("corpus", defaultCorpus, "directory of the apps")
	machine := f.String("machine", "", "only apps for this machine: ci or big")
	asJSON := f.Bool("json", false, "only the names, as a JSON list")
	if err := f.Parse(argv); err != nil {
		return err
	}
	apps, err := loadApps(*corpus, f.Args())
	if err != nil {
		return err
	}
	apps = onlyFor(*machine, apps)
	if *asJSON {
		names := []string{}
		for _, a := range apps {
			names = append(names, a.Name)
		}
		return json.NewEncoder(stdout).Encode(names)
	}
	for _, a := range apps {
		line := fmt.Sprintf("%s %s: %s; machine %s", a.Name, a.Version, strings.Join(a.ways(), ", "), a.Machine)
		if len(a.Needs) > 0 {
			line += "; needs " + strings.Join(a.Needs, ", ")
		}
		fmt.Fprintln(stdout, line)
	}
	return nil
}

func reportCommand(argv []string, stdout, stderr io.Writer) (bool, error) {
	runs, err := loadRuns("report", argv, stderr)
	if err != nil {
		return false, err
	}
	if len(runs) != 1 {
		return false, errors.New("report takes one directory of results")
	}
	return writeReport(runs[0], stdout)
}

func tableCommand(argv []string, stdout, stderr io.Writer) error {
	runs, err := loadRuns("table", argv, stderr)
	if err == nil {
		fmt.Fprint(stdout, table(runs))
	}
	return err
}

func loadRuns(name string, argv []string, stderr io.Writer) ([]*run, error) {
	f := newFlags(name, stderr)
	corpus := f.String("corpus", defaultCorpus, "directory of the apps")
	if err := f.Parse(argv); err != nil {
		return nil, err
	}
	if f.NArg() == 0 {
		return nil, fmt.Errorf("%s takes directories of results", name)
	}
	var runs []*run
	for _, dir := range f.Args() {
		r, err := loadRun(dir, *corpus)
		if err != nil {
			return nil, err
		}
		runs = append(runs, r)
	}
	return runs, nil
}
