// Command conformance runs the upstream Kubernetes conformance tests on the edge nodes of a test
// cluster and compares the results. See README.md.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/2youio/2k8s-edge/tests/internal/target"
)

const usage = `usage: conformance <command> [flags]

  run       run the tests on the chosen nodes and put the cluster back
  clean-up  undo what a killed run left on a cluster
  images    list the images a profile pulls
  report    print the report of a run again: report DIR
  compare   compare runs: compare DIR DIR...
  table     list all tests of runs, for docs/conformance.md: table DIR...
`

// Exit codes: the tests failed, or the runner did.
const (
	exitFailed = 1
	exitError  = 2
)

func main() {
	signals := make(chan os.Signal, 4)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	signal.Ignore(syscall.SIGPIPE) // "| tee" dies of the same Ctrl-C, and the clean-up must still run
	os.Exit(command(os.Args[1:], signals, os.Stdout, os.Stderr))
}

func command(args []string, signals <-chan os.Signal, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return exitError
	}
	ok, err := false, error(nil)
	switch args[0] {
	case "run":
		ok, err = runCommand(args[1:], signals, stdout, stderr)
	case "clean-up":
		ok, err = true, cleanUpCommand(args[1:], signals, stderr)
	case "images":
		ok, err = true, imagesCommand(args[1:], stdout, stderr)
	case "report":
		ok, err = reportCommand(args[1:], stdout)
	case "compare":
		ok, err = true, severalCommand(args[1:], 2, compare, stdout)
	case "table":
		ok, err = true, severalCommand(args[1:], 1, table, stdout)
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
	profile                      profile
	allowDisruptive              bool
	siteLocal, coreReachesPods   string
	suiteImage, toolsImage       string
	e2eArgs                      []string
	results                      string
}

func parseRun(argv []string, stderr io.Writer) (options, error) {
	var o options
	var name string
	var procs int
	var limit time.Duration
	f := flag.NewFlagSet("run", flag.ContinueOnError)
	f.SetOutput(stderr)
	f.StringVar(&o.kubeconfig, "kubeconfig", "", "kubeconfig file; default as kubectl's")
	f.StringVar(&o.context, "context", "", "context of the cluster to test, required")
	f.StringVar(&o.confirm, "confirm-test-cluster", "", "the same context again: it is a cluster for testing, and may be disturbed")
	f.StringVar((*string)(&o.target), "target", string(target.Edge), "nodes to test: 2k8s-edge, kubeedge or core")
	f.Var(&o.nodes, "nodes", "only these nodes of the target kind")
	f.StringVar(&o.site, "site", "", "only edge nodes of this site")
	f.StringVar(&name, "profile", "quick", "quick, conformance or serial")
	f.BoolVar(&o.allowDisruptive, "allow-disruptive", false, "needed for the profile serial: it evicts pods and fills nodes")
	f.StringVar(&o.siteLocal, "site-local", "as-is", "site-local endpoints on the 2k8s-edge nodes during the run: as-is, on or off")
	f.StringVar(&o.coreReachesPods, "core-reaches-pods", "", "yes or no: can core nodes open connections to pod addresses on the target nodes; required for 2k8s-edge")
	f.Var(&o.lift, "lift-taint", "key of one more taint to take off the target nodes for the run")
	f.Var(&o.pause, "pause", "namespace/name of a Deployment to scale to zero for the run, such as one that puts taints back")
	f.IntVar(&procs, "procs", 0, "tests at a time; default by profile")
	f.DurationVar(&limit, "limit", 0, "time limit of the tests; default by profile")
	f.StringVar(&o.suiteImage, "suite-image", "", "conformance image; default registry.k8s.io/conformance of the cluster's version")
	f.StringVar(&o.toolsImage, "tools-image", defaultToolsImage, "image with sleep, gzip and pkill, to read the results")
	f.Func("e2e-arg", "one more argument for e2e.test, such as --dns-domain=example.org; may be repeated",
		func(s string) error {
			if strings.Contains(s, " ") {
				return errors.New("the conformance image cannot take an argument with a space")
			}
			o.e2eArgs = append(o.e2eArgs, s)
			return nil
		})
	f.StringVar(&o.results, "results", "conformance-results", "directory the results are kept in")
	if err := f.Parse(argv); err != nil {
		return o, err
	}
	if f.NArg() > 0 {
		return o, fmt.Errorf("unexpected argument %q", f.Arg(0))
	}
	var err error
	if o.profile, err = profileOf(name); err != nil {
		return o, err
	}
	if procs > 0 {
		o.profile.procs = procs
	}
	if limit > 0 {
		o.profile.limit = limit
	}
	return o, o.check()
}

// selection is the choice of nodes.
func (o *options) selection() target.Selection {
	return target.Selection{Kind: o.target, Nodes: o.nodes, Site: o.site, Lift: o.lift, SiteLocal: o.siteLocal,
		Least: o.profile.minNodes, What: "the profile " + o.profile.name}
}

var errNoContext = errors.New("-context is required: the runner does not use the current context")

func (o *options) check() error {
	switch {
	case o.context == "":
		return errNoContext
	case o.confirm != o.context:
		return fmt.Errorf("a run changes taints, and pods that restart meanwhile may land on the wrong node: "+
			"if %q is a cluster for testing, repeat its name with -confirm-test-cluster", o.context)
	case o.target != target.Edge && o.target != target.KubeEdge && o.target != target.Core:
		return fmt.Errorf("unknown target %q", o.target)
	case o.profile.disruptive && !o.allowDisruptive:
		return fmt.Errorf("the profile %s evicts pods and fills nodes: add -allow-disruptive on a cluster made for it", o.profile.name)
	case o.siteLocal != "as-is" && o.siteLocal != "on" && o.siteLocal != "off":
		return fmt.Errorf("-site-local is %q, not as-is, on or off", o.siteLocal)
	case o.siteLocal != "as-is" && o.target != target.Edge:
		return errors.New("-site-local is only for 2k8s-edge nodes")
	case o.coreReachesPods != "" && o.coreReachesPods != "yes" && o.coreReachesPods != "no":
		return fmt.Errorf("-core-reaches-pods is %q, not yes or no", o.coreReachesPods)
	case o.coreReachesPods == "" && o.target == target.Edge:
		return errors.New("-core-reaches-pods is required for 2k8s-edge nodes: \"no\" if they are behind NAT and nothing routes to their pods")
	}
	for _, d := range o.pause {
		if ns, name, ok := strings.Cut(d, "/"); !ok || ns == "" || name == "" {
			return fmt.Errorf("-pause is %q, not namespace/name", d)
		}
	}
	return nil
}

func runCommand(argv []string, signals <-chan os.Signal, stdout, stderr io.Writer) (bool, error) {
	o, err := parseRun(argv, stderr)
	if err != nil {
		return false, err
	}
	c, err := connect(o.kubeconfig, o.context, log.New(stderr, "", log.Ltime))
	if err != nil {
		return false, err
	}
	dir, err := c.run(o, signals)
	if dir == "" {
		return false, err
	}
	r, rerr := loadRun(dir)
	if rerr != nil {
		return false, errors.Join(err, rerr)
	}
	ok, werr := writeReport(r, stdout)
	return ok && err == nil, errors.Join(err, werr)
}

func cleanUpCommand(argv []string, signals <-chan os.Signal, stderr io.Writer) error {
	f := flag.NewFlagSet("clean-up", flag.ContinueOnError)
	f.SetOutput(stderr)
	kubeconfig := f.String("kubeconfig", "", "kubeconfig file; default as kubectl's")
	name := f.String("context", "", "context of the cluster, required")
	id := f.String("run", "", "the run to undo, or \"all\"; without it the runs found are listed")
	if err := f.Parse(argv); err != nil {
		return err
	}
	if *name == "" {
		return errNoContext
	}
	c, err := connect(*kubeconfig, *name, log.New(stderr, "", log.Ltime))
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), undoTimeout)
	defer cancel()
	go func() {
		select {
		case <-signals:
			cancel()
		case <-ctx.Done():
		}
	}()
	return c.cleanUp(ctx, *id)
}

func imagesCommand(argv []string, stdout, stderr io.Writer) error {
	f := flag.NewFlagSet("images", flag.ContinueOnError)
	f.SetOutput(stderr)
	name := f.String("profile", "conformance", "quick, conformance or serial")
	if err := f.Parse(argv); err != nil {
		return err
	}
	p, err := profileOf(*name)
	if err != nil {
		return err
	}
	fmt.Fprint(stdout, p.imageList())
	return nil
}

func reportCommand(argv []string, stdout io.Writer) (bool, error) {
	if len(argv) != 1 {
		return false, errors.New("report takes one directory of results")
	}
	r, err := loadRun(argv[0])
	if err != nil {
		return false, err
	}
	return writeReport(r, stdout)
}

// writeReport prints the report of a run and keeps it beside the results.
func writeReport(r *run, stdout io.Writer) (bool, error) {
	ex, err := loadExceptions()
	if err != nil {
		return false, err
	}
	text, ok := report(r, ex)
	fmt.Fprint(stdout, text)
	return ok, os.WriteFile(filepath.Join(r.dir, "report.md"), []byte(text), 0o644)
}

// severalCommand prints what show makes of several runs.
func severalCommand(argv []string, least int, show func([]*run, []exception) string, stdout io.Writer) error {
	if len(argv) < least {
		return fmt.Errorf("the command takes %d or more directories of results", least)
	}
	var runs []*run
	for _, dir := range argv {
		r, err := loadRun(dir)
		if err != nil {
			return err
		}
		runs = append(runs, r)
	}
	ex, err := loadExceptions()
	if err != nil {
		return err
	}
	fmt.Fprint(stdout, show(runs, ex))
	return nil
}
