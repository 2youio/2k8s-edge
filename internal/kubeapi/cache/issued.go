package cache

import (
	"bytes"
	"context"
	"errors"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	authnv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
)

const (
	// minReplay is the least time an issued token must have left to be given out again.
	minReplay = time.Hour
	// maxTokenRequest bounds the size of a TokenRequest.
	maxTokenRequest = 1 << 20
)

// issuedToken is a token the apiserver issued to the kubelet for a pod.
type issuedToken struct {
	Pod   types.UID `json:"pod"`
	Token string    `json:"token"`
	// Expiry is the token's own exp. For a default token the apiserver reports an hour, but
	// signs it for a year.
	Expiry time.Time `json:"expiry"`
}

// tokenRequestPath returns the ServiceAccount whose token r asks for, if it does.
func tokenRequestPath(r *http.Request) (Identity, bool) {
	gv, parts, ok := splitPath(r.URL.Path)
	if !ok || r.Method != http.MethodPost || gv != (schema.GroupVersion{Version: "v1"}) || len(parts) != 5 ||
		parts[0] != "namespaces" || parts[2] != "serviceaccounts" || parts[4] != "token" || r.URL.Query().Has("dryRun") {
		return "", false
	}
	return Identity(serviceAccountPrefix + parts[1] + ":" + parts[3]), true
}

// issuedKey is what a token is given out again for: the same pod, ServiceAccount and audiences.
func issuedKey(sa Identity, tr *authnv1.TokenRequest) string {
	audiences := slices.Compact(slices.Sorted(slices.Values(tr.Spec.Audiences)))
	return strings.Join(append([]string{string(tr.Spec.BoundObjectRef.UID), string(sa)}, audiences...), "\x1f")
}

// serveTokenRequest passes a TokenRequest of the kubelet's for a pod on and keeps the answer.
// With the apiserver out of reach it answers with the token kept, if that is good for long enough.
func (c *Cache) serveTokenRequest(w http.ResponseWriter, r *http.Request, cl *client, sa Identity) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxTokenRequest))
	if err != nil {
		writeStatus(w, r, apierrors.NewBadRequest("reading the TokenRequest: "+err.Error()))
		return
	}
	obj, _ := decode(body)
	tr, ok := obj.(*authnv1.TokenRequest)
	if !ok || tr.Spec.BoundObjectRef == nil || tr.Spec.BoundObjectRef.Kind != "Pod" || tr.Spec.BoundObjectRef.UID == "" {
		r.Body = io.NopCloser(bytes.NewReader(body))
		c.passthrough(w, r, cl)
		return
	}
	resp, answer, err := c.requestToken(r, cl, body)
	if err != nil {
		if r.Context().Err() == nil {
			c.replayToken(w, r, sa, tr)
		}
		return
	}
	if resp.StatusCode == http.StatusCreated {
		c.keepIssued(sa, tr, answer)
	}
	maps.Copy(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(answer)
}

// requestToken sends a TokenRequest upstream and reads the answer.
func (c *Cache) requestToken(r *http.Request, cl *client, body []byte) (*http.Response, []byte, error) {
	h := http.Header{}
	for _, k := range []string{"Accept", "Content-Type"} {
		h[k] = r.Header[k]
	}
	resp, err := c.do(r.Context(), cl, r.Method, r.URL.EscapedPath(), r.URL.Query(), h, bytes.NewReader(body), false)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	answer, err := io.ReadAll(resp.Body)
	return resp, answer, err
}

// keepIssued stores the token in the apiserver's answer to tr. Of two for the same key it keeps
// the one that is good for longer: volumes of a pod may differ only in the lifetime they ask for.
func (c *Cache) keepIssued(sa Identity, tr *authnv1.TokenRequest, answer []byte) {
	obj, err := decode(answer)
	issued, ok := obj.(*authnv1.TokenRequest)
	if err != nil || !ok {
		c.cfg.Logf("cache: unreadable token issued for %s: %v", sa, err)
		return
	}
	id, expiry := tokenIdentity(issued.Status.Token, "")
	if id != sa || expiry.Sub(c.now()) <= minReplay {
		return // never given out again
	}
	if len(tr.Spec.Audiences) == 0 { // the apiserver filled in its own
		c.noteAudiences(issued.Spec.Audiences)
	}
	c.noteKey(sa, issued.Status.Token)
	if err := c.cfg.Store.putIssued(issuedKey(sa, tr), issuedToken{Pod: tr.Spec.BoundObjectRef.UID, Token: issued.Status.Token, Expiry: expiry}); err != nil {
		c.cfg.Logf("cache: storing the token issued for %s: %v", sa, err)
	}
}

// replayToken answers tr with the token kept for it, or 503.
func (c *Cache) replayToken(w http.ResponseWriter, r *http.Request, sa Identity, tr *authnv1.TokenRequest) {
	t, err := c.cfg.Store.issued(issuedKey(sa, tr))
	if err != nil {
		c.cfg.Logf("cache: reading the token issued for %s: %v", sa, err)
	}
	now := c.now()
	left := t.Expiry.Sub(now)
	if left <= minReplay {
		writeStatus(w, r, c.unavailable())
		return
	}
	// The kubelet takes this time less expirationSeconds for the time of issue, and asks again at
	// 80% of the lifetime. With the token's own exp it would not ask for months after a reconnect.
	lifetime := time.Duration(ptr.Deref(tr.Spec.ExpirationSeconds, 3600)) * time.Second
	tr.Status = authnv1.TokenRequestStatus{Token: t.Token, ExpirationTimestamp: metav1.NewTime(now.Add(min(lifetime, left)))}
	if err := writeEncoded(w, answerTarget(r), verbGet, http.StatusCreated, tr); err != nil {
		writeStatus(w, r, err)
	}
}

// dropGoneTokens drops the tokens of pods that are no longer among the kubelet's.
func (c *Cache) dropGoneTokens(context.Context) {
	// In this order: a pod is in the kubelet's set before it gets a token.
	tokens, err := c.cfg.Store.issuedTokens()
	if err == nil && len(tokens) > 0 {
		var pods map[types.UID]bool
		if pods, err = c.kubeletPods(); pods != nil {
			maps.DeleteFunc(tokens, func(_ string, t issuedToken) bool { return pods[t.Pod] })
			err = c.cfg.Store.dropIssued(maps.Keys(tokens))
		}
	}
	if err != nil {
		c.cfg.Logf("cache: dropping the tokens of deleted pods: %v", err)
	}
}

// kubeletPods returns the UIDs of the kubelet's pods, from the set it learns of them itself; nil
// if there is none.
func (c *Cache) kubeletPods() (map[types.UID]bool, error) {
	name, err := c.cfg.KubeletName()
	if err != nil {
		return nil, nil // no certificate yet
	}
	sel := selector{Version: podsResource.Version, Resource: podsResource.Resource,
		Fields: fields.OneTermEqualSelector("spec.nodeName", strings.TrimPrefix(name, nodePrefix)).String()}
	objs, err := c.cfg.Store.objects(name, sel.key())
	if errors.Is(err, errSetGone) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	pods := make(map[types.UID]bool, len(objs))
	for _, o := range objs {
		obj, err := decode(o.Data)
		if err != nil {
			return nil, err
		}
		pods[obj.(*corev1.Pod).UID] = true
	}
	return pods, nil
}
