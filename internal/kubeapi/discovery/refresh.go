package discovery

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	apidiscoveryv2 "k8s.io/api/apidiscovery/v2"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/discovery"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/kube-openapi/pkg/handler3"

	"github.com/2youio/2k8s-edge/internal/kubeapi/cache"
	"github.com/2youio/2k8s-edge/internal/tunnel"
)

// Run refreshes the documents soon after each reconnect and every Interval while
// the tunnel is up, with the credentials the clients last used, until ctx ends.
func (h *Handler) Run(ctx context.Context, c *cache.Cache) {
	backoff := tunnel.Backoff{Min: h.cfg.Retry, Max: h.cfg.Interval}
	up, changed := h.cfg.Tunnel()
	next := time.Now().Add(rand.N(h.cfg.Spread))
	for {
		var due <-chan time.Time
		if up {
			due = time.After(time.Until(next))
		}
		select {
		case <-ctx.Done():
			return
		case <-changed:
			if up, changed = h.cfg.Tunnel(); up {
				if soon := time.Now().Add(rand.N(h.cfg.Spread)); soon.Before(next) {
					next = soon
				}
			}
		case <-due:
			// Edges that reconnected together drift apart.
			next = time.Now().Add(wait.Jitter(h.cfg.Interval*3/4, 0.25))
			if err := h.refresh(ctx, c); err == nil {
				backoff.Reset()
			} else if ctx.Err() == nil {
				h.cfg.Logf("discovery: refresh: %v", err)
				next = time.Now().Add(backoff.Next())
			}
		}
	}
}

var (
	// errRefused is of credentials the apiserver no longer accepts.
	errRefused = errors.New("credentials refused")
	errBusy    = errors.New("the apiserver is busy")
)

// maxCredentials bounds the credentials tried for an identity: the kubelet's comes back
// with its next request.
const maxCredentials = 3

// maxFailed bounds the API servers that a pass waits for in vain: with more it is the
// kube-apiserver that does not answer.
const maxFailed = 3

type docKey struct{ path, accept string }

// verified is a body that was found to be the apiserver's current answer.
type verified struct {
	body string
	// at is the pass that found it, or what plainState was then.
	at string
}

// pass is one refresh of all identities' documents. They are mostly the same for all:
// a body that was found current for one is not asked about again for the next.
type pass struct {
	*Handler
	name string
	// plain is plainState's result, once asked for.
	plain string
	// failed has the group versions, as paths, of API servers that did not answer.
	failed map[string]bool
}

// refresh brings the documents up to date of all identities that have a credential left.
func (h *Handler) refresh(ctx context.Context, c *cache.Cache) error {
	ids, err := h.store.identities()
	if err != nil {
		return err
	}
	h.passes++
	p := &pass{Handler: h, name: "pass " + strconv.Itoa(h.passes), failed: map[string]bool{}}
	now := h.store.Online(h.cfg.Now())
	var errs []error
	for _, id := range ids {
		err := errRefused
		for n := 0; n < maxCredentials && errors.Is(err, errRefused); n++ {
			cl := c.Caller(id)
			if cl == nil {
				break
			}
			err = p.refreshIdentity(ctx, cl)
		}
		if errors.Is(err, errRefused) {
			continue // none of its credentials is good
		}
		if err == nil {
			err = h.store.touch(id, now, h.cfg.Retention/10)
		}
		if err == nil {
			continue
		}
		errs = append(errs, fmt.Errorf("%s: %w", id, err))
		if up, _ := h.cfg.Tunnel(); !up || ctx.Err() != nil || errors.Is(err, errBusy) {
			return errors.Join(errs...)
		}
	}
	maps.DeleteFunc(h.verified, func(_ docKey, v verified) bool { return v.at != p.name && v.at != p.plain })
	return errors.Join(append(errs, h.store.prune(now.Add(-h.cfg.Retention)))...)
}

func (p *pass) refreshIdentity(ctx context.Context, cl cache.Caller) error {
	recs, err := p.store.records(cl.Identity(), "")
	if err != nil {
		return err
	}
	var specs, plain []record
	for _, r := range recs {
		switch {
		case isGroupSpec(r.Path):
			specs = append(specs, r)
		case r.ETag == "" && r.Path != versionPath:
			plain = append(plain, r)
		default:
			if err := p.renew(ctx, cl, r, p.name); err != nil {
				return err
			}
		}
	}
	if err := p.refreshSpecs(ctx, cl, specs); err != nil {
		return err
	}
	return p.refreshPlain(ctx, cl, plain)
}

// renew fetches r again unless its body was found current at the same time.
func (p *pass) renew(ctx context.Context, cl cache.Caller, r record, at string) error {
	k, gv := docKey{r.Path, r.Accept}, strings.TrimPrefix(r.Path, openAPIV3)
	if p.failed[gv] || r.stored() && p.verified[k] == (verified{r.Body, at}) {
		return nil
	}
	doc, other, err := p.fetch(ctx, cl, r, true)
	if err != nil {
		if up, _ := p.cfg.Tunnel(); up && ctx.Err() == nil && isProxied(r.Path) && len(p.failed) < maxFailed {
			p.failed[gv] = true
			p.cfg.Logf("discovery: refresh: %s: %v", r.Path, err)
			return nil // its API server may be the one that hangs
		}
		return err
	}
	if other == nil {
		p.verified[k] = verified{doc.Body, at}
		return nil
	}
	other.Body.Close()
	return refusal(r.Path, other) // else it is gone, or tried again in the next pass
}

// refusal is the error of an answer that is no use to go on after.
func refusal(path string, resp *http.Response) error {
	switch {
	case isProxied(path):
		return nil
	case resp.StatusCode == http.StatusUnauthorized:
		return errRefused
	case resp.StatusCode == http.StatusTooManyRequests:
		return errBusy
	}
	return nil
}

// refreshSpecs refreshes the OpenAPI v3 documents whose hash is not that of the
// index, which has been refreshed before.
func (p *pass) refreshSpecs(ctx context.Context, cl cache.Caller, specs []record) error {
	if len(specs) == 0 {
		return nil
	}
	hashes := map[string]string{}
	var index handler3.OpenAPIV3Discovery
	if data := p.stored(cl.Identity(), openAPIV3); data != nil && json.Unmarshal(data, &index) == nil {
		for _, gv := range index.Paths {
			if u, err := url.Parse(gv.ServerRelativeURL); err == nil {
				hashes[u.Path] = u.Query().Get("hash")
			}
		}
	}
	for _, r := range specs {
		hash, listed := hashes[r.Path]
		var err error
		switch {
		case listed && hash == r.hash():
		case !listed && len(hashes) > 0: // it is gone
			err = p.store.drop(cl.Identity(), r)
		default:
			err = p.renew(ctx, cl, r, p.name)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// stored returns the body of a document of id's that needs no particular Accept.
func (p *pass) stored(id cache.Identity, path string) []byte {
	recs, err := p.store.records(id, path)
	r, ok := preferred("", recs)
	if err != nil || !ok {
		return nil
	}
	gz, err := p.store.body(r.Body)
	if err != nil {
		return nil
	}
	zr, err := gzip.NewReader(bytes.NewReader(gz))
	if err != nil {
		return nil
	}
	data, err := io.ReadAll(zr)
	if err != nil {
		return nil
	}
	return data
}

// refreshPlain refreshes the unaggregated discovery documents. They have no ETag,
// and a client may have some 60, so aggregated discovery's ETags tell whether
// anything has changed since each was found current.
func (p *pass) refreshPlain(ctx context.Context, cl cache.Caller, recs []record) error {
	if len(recs) == 0 {
		return nil
	}
	if p.plain == "" {
		if err := p.plainState(ctx, cl); err != nil {
			return err
		}
	}
	for _, r := range recs {
		if err := p.renew(ctx, cl, r, p.plain); err != nil {
			return err
		}
	}
	return p.addVersions(ctx, cl, recs)
}

// plainState sets p.plain to the ETags of aggregated discovery, or to the pass's name,
// which no document was found current at yet, if there are none.
func (p *pass) plainState(ctx context.Context, cl cache.Caller) error {
	state := ""
	for i, path := range []string{apiPath, apisPath} {
		hdr := http.Header{"Accept": {discovery.AcceptV2 + "," + discovery.AcceptV1}, "Accept-Encoding": {"gzip"}}
		if p.aggregated[i] != "" {
			hdr.Set("If-None-Match", p.aggregated[i])
		}
		resp, err := p.ask(ctx, cl, path, hdr, true)
		if err != nil {
			return err
		}
		resp.Body.Close()
		if err := refusal(path, resp); err != nil {
			return err
		}
		if resp.StatusCode != http.StatusNotModified {
			p.aggregated[i] = ""
			gvk := apidiscoveryv2.SchemeGroupVersion.WithKind("APIGroupDiscoveryList")
			if ok, _ := discovery.ContentTypeIsGVK(resp.Header.Get("Content-Type"), gvk); ok && resp.StatusCode == http.StatusOK {
				p.aggregated[i] = resp.Header.Get("ETag")
			}
		}
		if p.aggregated[i] == "" {
			p.plain = p.name
			return nil
		}
		state += p.aggregated[i]
	}
	p.plain = state
	return nil
}

// addVersions fetches the group versions that /apis lists for a client that reads
// them all but lacks some, as of a new CRD: offline it would find them missing.
func (p *pass) addVersions(ctx context.Context, cl cache.Caller, recs []record) error {
	data := p.stored(cl.Identity(), apisPath)
	if data == nil {
		return nil
	}
	obj, _, err := clientgoscheme.Codecs.UniversalDeserializer().Decode(data, nil, nil)
	list, ok := obj.(*metav1.APIGroupList)
	if err != nil || !ok {
		return nil
	}
	listed := metav1.ExtractGroupVersions(list)
	have := map[string]map[string]bool{} // by Accept, then path
	for _, r := range recs {
		if have[r.Accept] == nil {
			have[r.Accept] = map[string]bool{}
		}
		have[r.Accept][r.Path] = true
	}
	for accept, paths := range have {
		var missing []string
		for _, gv := range listed {
			if path := apisPath + "/" + gv; !paths[path] {
				missing = append(missing, path)
			}
		}
		if len(missing) > len(listed)/2 { // it reads only some; all is not exact, as one may be unavailable
			continue
		}
		for _, path := range missing {
			if err := p.renew(ctx, cl, record{Path: path, Accept: accept}, p.plain); err != nil {
				return err
			}
		}
	}
	return nil
}
