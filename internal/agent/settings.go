package agent

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	certutil "k8s.io/client-go/util/cert"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/castore"
	"github.com/2youio/2k8s-edge/internal/joinenv"
	"github.com/2youio/2k8s-edge/internal/kubeapi/offlinewrites"
)

// NodeSettings is what the cluster has for the files that join.sh wrote: node.env, the CAs and offline-writes.yaml.
const NodeSettings Component = "node-settings"

// caPeriod is how long the CAs that were read count. A change of ConfigMap node-settings ends it early.
const caPeriod = time.Hour

// offlineWritesKey is the key of ConfigMap node-settings for the file of package offlinewrites.
const offlineWritesKey = "offline-writes"

// CAFiles are the paths of the CAs that 2k8s-kube-api reads at its start.
type CAFiles struct {
	Hub, Cluster, Client string
}

// Settings are values to try before 2k8s-kube-api starts with them. An empty one stays as it is.
type Settings struct {
	HubURL                     string
	HubCA, ClusterCA, ClientCA []byte
}

// publishedCAs is what the cluster last had, by path.
type publishedCAs struct {
	at      time.Time
	version string // of the ConfigMap node-settings then
	files   map[string][]byte
}

// published is what the cluster has and this node can use.
type published struct {
	env map[string]string // by variable
	cas map[string][]byte // by path
	// offlineWrites is the file of that name, if the cluster has one.
	offlineWrites *string
	// digest is of all this, the same on each node that has it.
	digest string
	// problems are what is wrong with the rest. hidden: some of it is not shown to this node.
	problems []string
	hidden   bool
}

func (a *Agent) envPath() string { return filepath.Join(a.Dir, "etc", "node.env") }

// applySettings puts the cluster's settings and CAs in the place of those of the join, each that works
// here. What the cluster does not have stays. digest is of those in use, "" unless they are all the
// cluster's. A problem with them does not keep the rest of the agent from working.
func (a *Agent) applySettings(ctx context.Context, n *corev1.Node, st *state) (digest string, problem *verdict, err error) {
	if a.Try == nil {
		return "", nil, nil
	}
	env, err := os.ReadFile(a.envPath())
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil, nil // not join.sh's host
	}
	if err != nil {
		return "", nil, err
	}
	p, err := a.published(ctx)
	if err != nil {
		return "", nil, err
	}
	have, now := map[string][]byte{a.envPath(): env}, map[string][]byte{}
	if b := setVariables(env, p.env); !bytes.Equal(b, env) {
		now[a.envPath()] = b
	}
	for path, b := range p.cas {
		if have[path], err = os.ReadFile(path); err != nil {
			return "", nil, err
		}
		if !sameCerts(have[path], b) {
			now[path] = b
		}
	}
	if p.offlineWrites != nil {
		path, b := offlinewrites.File(a.Dir), []byte(*p.offlineWrites)
		old, err := os.ReadFile(path)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return "", nil, err
		}
		if have[path] = old; !bytes.Equal(old, b) {
			now[path] = b
		}
	}
	failed := p.digest
	if p.hidden && st.SettingsFailure != nil { // that may be all that differs from the set that failed
		failed = st.SettingsFailure.Digest
	}
	if len(now) > 0 && !st.SettingsFailure.waits(failed, a.Clock.Now()) {
		if err := a.try(ctx, &p, env, now); err != nil {
			return "", nil, err
		}
		if len(now) > 0 {
			maps.DeleteFunc(have, func(path string, _ []byte) bool { return now[path] == nil })
			log.FromContext(ctx).Info("applying the cluster's settings", "files", slices.Sorted(maps.Keys(now)))
			if err := a.change(ctx, st, NodeSettings, p.digest, have, now); err != nil {
				return "", nil, err
			}
		}
	}
	if len(p.problems) > 0 {
		return "", &verdict{edgev1.ReasonConfigInvalid, "of the cluster's settings, these are not applied here: " + strings.Join(p.problems, "; ")}, nil
	}
	if len(now) > 0 {
		return "", nil, nil
	}
	if st.SettingsFailure != nil {
		st.SettingsFailure = nil
		err = a.saveState(st)
	}
	if p.hidden {
		return "", nil, err
	}
	return p.digest, nil, err
}

// try takes from now what does not work here, and adds why to the problems.
func (a *Agent) try(ctx context.Context, p *published, env []byte, now map[string][]byte) error {
	refused := func(s Settings) (bool, error) {
		err := a.Try(ctx, s)
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		if err != nil {
			p.problems = append(p.problems, err.Error())
		}
		return err != nil, nil
	}
	hub := Settings{HubCA: now[a.CAs.Hub]}
	if url, ok := p.env[joinenv.HubURL]; ok && !bytes.Equal(setVariables(env, map[string]string{joinenv.HubURL: url}), env) {
		hub.HubURL = url
	}
	tries := []Settings{hub}
	if hub.HubURL != "" && hub.HubCA != nil { // one of them may be wrong
		tries = append(tries, Settings{HubURL: hub.HubURL}, Settings{HubCA: hub.HubCA})
	}
	if hub.HubURL != "" || hub.HubCA != nil {
		var good Settings
		for _, s := range tries {
			bad, err := refused(s)
			if err != nil {
				return err
			}
			if !bad {
				good = s
				break
			}
		}
		if good.HubURL == "" && hub.HubURL != "" {
			delete(p.env, joinenv.HubURL)
			if now[a.envPath()] = setVariables(env, p.env); bytes.Equal(now[a.envPath()], env) {
				delete(now, a.envPath())
			}
		}
		if good.HubCA == nil {
			delete(now, a.CAs.Hub)
		}
	}
	for _, c := range []struct {
		path string
		ca   []byte
		s    Settings
	}{
		{a.CAs.Cluster, now[a.CAs.Cluster], Settings{ClusterCA: now[a.CAs.Cluster]}},
		{a.CAs.Client, now[a.CAs.Client], Settings{ClientCA: now[a.CAs.Client]}},
	} {
		if c.ca == nil {
			continue
		}
		bad, err := refused(c.s)
		if err != nil {
			return err
		}
		if bad {
			delete(now, c.path)
		}
	}
	return nil
}

// published reads what the cluster has.
func (a *Agent) published(ctx context.Context) (published, error) {
	p := published{env: map[string]string{}}
	settings, version, err := a.configMap(ctx, &p, ConfigNamespace, edgev1.NodeSettingsName)
	if err != nil {
		return p, err
	}
	for _, s := range []struct {
		key, variable string
		check         func(string) error
	}{
		{joinenv.HubURLKey, joinenv.HubURL, joinenv.CheckHubURL},
		{joinenv.PodSignerKey, joinenv.PodSigner, func(string) error { return nil }},
		{joinenv.ReleasesURLKey, joinenv.ReleasesURL, checkMirror},
	} {
		value, ok := settings[s.key]
		if !ok {
			continue
		}
		if err := cmp.Or(joinenv.CheckValue(value), s.check(value)); err != nil {
			p.problems = append(p.problems, fmt.Sprintf("ConfigMap %s/%s: %s %v", ConfigNamespace, edgev1.NodeSettingsName, s.key, err))
			continue
		}
		p.env[s.variable] = value
	}
	if b, ok := settings[offlineWritesKey]; ok {
		if _, err := offlinewrites.Parse([]byte(b)); err != nil {
			p.problems = append(p.problems, fmt.Sprintf("ConfigMap %s/%s: %s: %v", ConfigNamespace, edgev1.NodeSettingsName, offlineWritesKey, err))
		} else {
			p.offlineWrites = &b
		}
	}
	if err := a.readCAs(ctx, &p, version); err != nil {
		return p, err
	}
	files := maps.Clone(p.cas)
	files[a.envPath()] = setVariables(nil, p.env)
	if p.offlineWrites != nil {
		files[offlineWritesKey] = []byte(*p.offlineWrites)
	}
	p.digest = digestOf(files)
	return p, nil
}

// readCAs reads the CAs, or takes those that it read not long ago.
func (a *Agent) readCAs(ctx context.Context, p *published, version string) error {
	if c := a.cas; c != nil && c.version == version && a.Clock.Since(c.at) < caPeriod {
		p.cas = c.files
		return nil
	}
	p.cas = map[string][]byte{}
	problems := len(p.problems)
	// The hubs can write only the first. A CA that vouches for the apiserver or its clients must not come
	// from what they can.
	for _, f := range []struct{ path, namespace, name, key string }{
		{a.CAs.Hub, ConfigNamespace, castore.HubCA, castore.CertKey},
		{a.CAs.Cluster, ConfigNamespace, "kube-root-ca.crt", "ca.crt"},
		{a.CAs.Client, metav1.NamespaceSystem, "extension-apiserver-authentication", "client-ca-file"},
	} {
		data, _, err := a.configMap(ctx, p, f.namespace, f.name)
		if err != nil {
			return err
		}
		if data[f.key] == "" {
			continue
		}
		if _, err := certSet([]byte(data[f.key])); err != nil {
			p.problems = append(p.problems, fmt.Sprintf("ConfigMap %s/%s: %s: %v", f.namespace, f.name, f.key, err))
			continue
		}
		p.cas[f.path] = []byte(data[f.key])
	}
	if a.cas = nil; len(p.problems) == problems && !p.hidden { // else they may soon be better
		a.cas = &publishedCAs{a.Clock.Now(), version, p.cas}
	}
	return nil
}

// configMap returns the data of a ConfigMap, none if it is not there, and its version. A cluster with
// older manifests does not show it to nodes, and one that has just started may refuse for a moment.
func (a *Agent) configMap(ctx context.Context, p *published, namespace, name string) (map[string]string, string, error) {
	var cm corev1.ConfigMap
	err := a.Client.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, &cm)
	if apierrors.IsForbidden(err) {
		p.hidden = true
		return nil, "", nil
	}
	if apierrors.IsNotFound(err) {
		return nil, "", nil
	}
	return cm.Data, cm.ResourceVersion, err
}

func checkMirror(url string) error {
	if url == "" { // the default
		return nil
	}
	_, err := ParseReleasesURL(url)
	return err
}

// setVariables gives variables of a systemd EnvironmentFile their values, and leaves the rest as it is.
func setVariables(env []byte, values map[string]string) []byte {
	var out strings.Builder
	done := map[string]bool{}
	for line := range strings.Lines(string(env)) {
		name, _, _ := strings.Cut(line, "=")
		value, ok := values[name]
		switch {
		case !ok:
			out.WriteString(line)
		case !done[name]:
			out.WriteString(name + "=" + value + "\n")
		}
		done[name] = ok
	}
	for _, name := range slices.Sorted(maps.Keys(values)) {
		if !done[name] {
			if s := out.String(); s != "" && !strings.HasSuffix(s, "\n") {
				out.WriteString("\n")
			}
			out.WriteString(name + "=" + values[name] + "\n")
		}
	}
	return []byte(out.String())
}

// sameCerts reports whether two PEM files have the same certificates, in any order.
func sameCerts(a, b []byte) bool {
	if bytes.Equal(a, b) {
		return true
	}
	x, errA := certSet(a)
	y, errB := certSet(b)
	return errA == nil && errB == nil && x.Equal(y)
}

// certSet refuses a bundle with a damaged block, which the parser would leave out without an error.
func certSet(b []byte) (sets.Set[string], error) {
	certs, err := certutil.ParseCertsPEM(b)
	if err != nil {
		return nil, err
	}
	for _, marker := range []string{"BEGIN CERTIFICATE", "END CERTIFICATE"} {
		if n := bytes.Count(b, []byte(marker)); n != len(certs) {
			return nil, fmt.Errorf("%d times %q, but %d certificates can be read", n, marker, len(certs))
		}
	}
	set := sets.New[string]()
	for _, c := range certs {
		set.Insert(string(c.Raw))
	}
	return set, nil
}
