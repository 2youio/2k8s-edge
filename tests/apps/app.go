package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"

	"github.com/2youio/2k8s-edge/tests/internal/results"
)

const appFile = "app.yaml"

// app is an app of the corpus, as its file says.
type app struct {
	dir string

	Name    string `json:"name"`
	Version string `json:"version"`
	Source  source `json:"source"`
	// Machine is what the app needs to run on: ci, a runner of GitHub Actions, or big.
	Machine string `json:"machine"`
	// Needs is what the cluster must have, of the keys of needs.
	Needs []string `json:"needs,omitempty"`
	// Nodes is how many edge nodes it needs, 1 if not set.
	Nodes int `json:"nodes,omitempty"`

	// Namespace is where it is installed, the name of the app if not set.
	Namespace string `json:"namespace,omitempty"`
	// Namespaces are patterns of others that the app or its suite makes.
	Namespaces []string `json:"namespaces,omitempty"`
	// Objects are patterns of the cluster-wide objects that its suite makes and may leave. Those of the installation are known.
	Objects []string `json:"objects,omitempty"`
	// Images are directories of images: they are built here and loaded onto the nodes, also that of a suite in a pod.
	Images  []string  `json:"images,omitempty"`
	Install []install `json:"install"`
	// Ready are the workloads to wait for, [namespace/]kind/name. Those in Namespace are waited for anyway.
	Ready []string `json:"ready,omitempty"`

	Suite  *suite      `json:"suite,omitempty"`
	Client *clientSpec `json:"client,omitempty"`
	// Smoke is the script that the client pod runs: see README.md. Client may be left out.
	Smoke  string  `json:"smoke,omitempty"`
	Outage *outage `json:"outage,omitempty"`

	Exceptions []results.Exception `json:"exceptions,omitempty"`
}

type source struct {
	Repo   string `json:"repo"`
	Commit string `json:"commit"`
}

// install is one step: a chart, a manifest or a script.
type install struct {
	Chart   string `json:"chart,omitempty"` // oci://… or the name in Repo
	Repo    string `json:"repo,omitempty"`
	Version string `json:"version,omitempty"`
	Values  string `json:"values,omitempty"` // a file of the app
	Release string `json:"release,omitempty"`

	Manifest string `json:"manifest,omitempty"` // a URL or a file of the app
	// SHA256 is that of the chart's archive or of the manifest behind a URL.
	SHA256 string `json:"sha256,omitempty"`

	Script string `json:"script,omitempty"` // called with install or uninstall
}

// suite is the project's own tests.
type suite struct {
	// Image has what the script needs: a reference with a digest, or the name of a directory in images.
	Image string `json:"image"`
	Run   string `json:"run"`
	// Pod runs it in a pod on a node, with all rights. Image is then the name of a directory.
	Pod bool `json:"pod,omitempty"`
	// Limit is how long it may take, for the tests of one try.
	Limit metav1.Duration `json:"limit"`
	// Skip is what the script leaves out: it gets the patterns in SKIP.
	Skip []skip `json:"skip,omitempty"`
}

// skip leaves out the tests that a regular expression matches.
type skip struct {
	Tests  string `json:"tests"`
	Reason string `json:"reason"`
}

// clientSpec is the pod on each node that uses the app.
type clientSpec struct {
	Image string            `json:"image,omitempty"` // with curl if not set
	Env   map[string]string `json:"env,omitempty"`
	// Secrets of the app's namespace are the client's environment.
	Secrets []string `json:"secrets,omitempty"`
}

type outage struct {
	// Serves must work offline, Recovers only after the reconnect: [namespace/]kind/name.
	Serves   []string `json:"serves"`
	Recovers []string `json:"recovers,omitempty"`
	// Change is a script that changes something on the core after the reconnect and waits until the app has it.
	Change string `json:"change"`
	// Brief adds a cut of the link without restarts, before the long one. Change is called with "meanwhile" while the link
	// is cut, and with "after" once it is back. The smoke script then has "offline", which fails until the app knows.
	Brief bool `json:"brief,omitempty"`
	// AllHosts adds a restart of all hosts at once.
	AllHosts bool `json:"allHosts,omitempty"`
}

// ways are the tests of an app, in the order they run.
var ways = []string{"smoke", "outage", "suite"}

func (a *app) has(way string) bool {
	switch way {
	case "smoke":
		return a.Smoke != ""
	case "outage":
		return a.Outage != nil
	}
	return a.Suite != nil
}

func (a *app) ways() []string {
	return slices.DeleteFunc(slices.Clone(ways), func(w string) bool { return !a.has(w) })
}

var (
	errNotPinned = errors.New("not pinned")
	commit       = regexp.MustCompile(`^[0-9a-f]{40}$`)
	sum          = regexp.MustCompile(`^[0-9a-f]{64}$`)
	digest       = regexp.MustCompile(`@sha256:[0-9a-f]{64}$`)
	workload     = regexp.MustCompile(`^([a-z0-9.-]+/)?(deploy|sts|ds)/[a-z0-9.-]+$`)
)

func loadApp(dir string) (*app, error) {
	data, err := os.ReadFile(filepath.Join(dir, appFile))
	if err != nil {
		return nil, err
	}
	a := &app{dir: dir}
	if err = yaml.UnmarshalStrict(data, a); err == nil {
		err = a.check()
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", filepath.Join(dir, appFile), err)
	}
	a.Nodes = max(a.Nodes, 1)
	if a.Namespace == "" {
		a.Namespace = a.Name
	}
	if a.Smoke != "" && a.Client == nil {
		a.Client = &clientSpec{}
	}
	if a.Client != nil && a.Client.Image == "" {
		a.Client.Image = curlImage
	}
	for i := range a.Install {
		if s := &a.Install[i]; s.Chart != "" && s.Release == "" {
			s.Release = a.Name
		}
	}
	return a, nil
}

// commonDir has scripts that several apps use, as common/<name>.
const commonDir = "common"

// shared is the path of what is for all apps, beside the corpus.
func (a *app) shared(name string) string { return filepath.Join(a.dir, "..", "..", name) }

// file is the path of one of the app's files on this host.
func (a *app) file(name string) string {
	if strings.HasPrefix(name, commonDir+"/") {
		return a.shared(name)
	}
	return filepath.Join(a.dir, name)
}

// mounted is its path in a container.
func mounted(name string) string {
	if strings.HasPrefix(name, commonDir+"/") {
		return "/" + name
	}
	return "/app/" + name
}

// loadApps returns the named apps of the corpus, all without names.
func loadApps(corpus string, names []string) ([]*app, error) {
	if len(names) == 0 {
		dirs, err := os.ReadDir(corpus)
		if err != nil {
			return nil, err
		}
		for _, d := range dirs {
			if d.IsDir() {
				names = append(names, d.Name())
			}
		}
	}
	var out []*app
	for _, name := range names {
		a, err := loadApp(filepath.Join(corpus, name))
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("no app %s in %s", name, corpus)
		}
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, nil
}

// pinned fails for a version that may be another tomorrow.
func pinned(what, version string) error {
	if version == "" || strings.Contains(version, "latest") || strings.ContainsAny(version, "*^~<>=| ") {
		return fmt.Errorf("%s: version %q: %w", what, version, errNotPinned)
	}
	return nil
}

func (a *app) check() error {
	errs := []error{pinned("the app", a.Version)}
	add := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }
	file := func(what, name string) {
		if name == "" {
			add("%s is missing", what)
		} else if _, err := os.Stat(a.file(name)); err != nil || !filepath.IsLocal(name) {
			add("%s: no file %s", what, name)
		}
	}
	workloads := func(what string, names []string) {
		for _, w := range names {
			if !workload.MatchString(w) {
				add("%s: %q is not [namespace/]deploy|sts|ds/name", what, w)
			}
		}
	}
	if a.Name != filepath.Base(a.dir) {
		add("name %q is not that of the directory", a.Name)
	}
	if a.Source.Repo == "" || !commit.MatchString(a.Source.Commit) {
		add("source needs a repo and a full commit: %w", errNotPinned)
	}
	if a.Machine != "ci" && a.Machine != "big" {
		add("machine is %q, not ci or big", a.Machine)
	}
	for _, n := range a.Needs {
		if _, ok := needs[n]; !ok {
			add("unknown need %q", n)
		}
	}
	for _, p := range slices.Concat(a.Namespaces, a.Objects) {
		if _, err := path.Match(p, ""); err != nil || strings.Trim(p, "*?") == "" {
			add("namespaces, objects: bad pattern %q", p)
		}
	}
	if len(a.Install) == 0 {
		add("nothing to install")
	}
	for i, s := range a.Install {
		what := fmt.Sprintf("install step %d", i+1)
		kinds := 0
		for _, v := range []string{s.Chart, s.Manifest, s.Script} {
			if v != "" {
				kinds++
			}
		}
		if kinds != 1 {
			add("%s: not one of chart, manifest and script", what)
			continue
		}
		switch {
		case s.Chart != "":
			errs = append(errs, pinned(what, s.Version))
			if strings.HasPrefix(s.Chart, "oci://") == (s.Repo != "") {
				add("%s: the chart needs either oci:// or a repo", what)
			}
			if s.Values != "" {
				file(what, s.Values)
			}
		case s.Script != "":
			file(what, s.Script)
			continue
		case !isURL(s.Manifest):
			file(what, s.Manifest)
			continue
		}
		if !sum.MatchString(s.SHA256) {
			add("%s: sha256: %w", what, errNotPinned)
		}
	}
	workloads("ready", a.Ready)
	for _, name := range a.Images {
		if dir, ok := a.imageDir(name); !ok || !filepath.IsLocal(name) {
			add("images: %q is not the name of a directory", name)
		} else if _, err := os.Stat(filepath.Join(dir, "Dockerfile")); err != nil {
			add("no %q in images", name)
		}
	}
	if s := a.Suite; s != nil {
		file("suite", s.Run)
		if dir, ok := a.imageDir(s.Image); !ok {
			if !digest.MatchString(s.Image) {
				add("image of the suite: %w", errNotPinned)
			}
		} else if _, err := os.Stat(filepath.Join(dir, "Dockerfile")); s.Image == "" || err != nil {
			add("image of the suite: no %q in images", s.Image)
		}
		if _, local := a.imageDir(s.Image); s.Pod && !local {
			add("a suite in a pod needs the name of a directory in images")
		}
		if s.Limit.Duration <= 0 || s.Limit.Duration > 6*time.Hour {
			add("limit of the suite: %s", s.Limit.Duration)
		}
		for _, k := range s.Skip {
			if _, err := regexp.Compile(k.Tests); err != nil || k.Tests == "" || k.Reason == "" {
				add("skip of the suite: %q needs a regular expression and a reason", k.Tests)
			}
		}
	}
	if a.Smoke != "" {
		file("smoke", a.Smoke)
	} else if a.Client != nil {
		add("a client without smoke")
	}
	if a.Client != nil && a.Client.Image != "" && !digest.MatchString(a.Client.Image) {
		add("image of the client: %w", errNotPinned)
	}
	if o := a.Outage; o != nil {
		if a.Smoke == "" {
			add("an outage needs smoke, to ask the app")
		}
		if len(o.Serves) == 0 {
			add("outage: nothing serves")
		}
		workloads("serves", o.Serves)
		workloads("recovers", o.Recovers)
		file("change", o.Change)
	}
	if len(a.ways()) == 0 {
		add("no suite, smoke or outage")
	}
	seen := map[string]bool{}
	for i, e := range a.Exceptions {
		if e.Reason == "" || e.Decision == "" || len(e.Tests) == 0 {
			add("exception %d needs tests, a reason and a decision", i+1)
		}
		for _, t := range e.Tests {
			if seen[t] {
				add("two exceptions for %s", t)
			}
			seen[t] = true
		}
	}
	return errors.Join(errs...)
}

// imageDir is the directory to build an image from, if it is not a reference.
func (a *app) imageDir(image string) (string, bool) {
	return a.shared(filepath.Join("images", image)), !strings.Contains(image, "/")
}

func isURL(s string) bool { return strings.HasPrefix(s, "https://") }

// excused returns the exception for a test, nil if there is none.
func (a *app) excused(test string) *results.Exception {
	for i, e := range a.Exceptions {
		if slices.Contains(e.Tests, test) {
			return &a.Exceptions[i]
		}
	}
	return nil
}

// owns reports whether a namespace is the app's by its name.
func (a *app) owns(namespace string) bool {
	return namespace == a.Namespace || matches(a.Namespaces, namespace)
}

func matches(patterns []string, name string) bool {
	return slices.ContainsFunc(patterns, func(p string) bool {
		ok, _ := path.Match(p, name)
		return ok
	})
}

// ref is a workload.
type ref struct{ namespace, kind, name string }

func (a *app) ref(s string) ref {
	parts := strings.Split(s, "/")
	if len(parts) == 2 {
		parts = append([]string{a.Namespace}, parts...)
	}
	return ref{parts[0], parts[1], parts[2]}
}

// nodeImages are the images to load onto the nodes.
func (a *app) nodeImages() []string {
	if s := a.Suite; s != nil && s.Pod && !slices.Contains(a.Images, s.Image) {
		return append(slices.Clone(a.Images), s.Image)
	}
	return a.Images
}

// uses lists the namespaces of the workloads that the file names, and the app's own.
func (a *app) uses() []string {
	names := slices.Clone(a.Ready)
	if a.Outage != nil {
		names = slices.Concat(names, a.Outage.Serves, a.Outage.Recovers)
	}
	out := []string{a.Namespace}
	for _, n := range names {
		out = append(out, a.ref(n).namespace)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func (r ref) String() string { return r.namespace + "/" + r.kind + "/" + r.name }
