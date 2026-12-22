package clustercheck

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	authzv1 "k8s.io/api/authorization/v1"
	certv1 "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/redirect"
)

func want(t *testing.T, r Result, status corev1.ConditionStatus, reason, msg string) {
	t.Helper()
	if r.Status != status || r.Reason != reason || !strings.Contains(r.Message, msg) {
		t.Errorf("%+v, want %s %s %q", r, status, reason, msg)
	}
}

func TestReporter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := fake.NewClientset(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "hub", UID: "u"}})
		var broken atomic.Bool
		broken.Store(true)
		client.PrependReactor("patch", "pods", func(clienttesting.Action) (bool, runtime.Object, error) {
			if broken.Load() {
				return true, nil, errors.New("the apiserver is away")
			}
			return false, nil, nil
		})
		var res atomic.Pointer[Result]
		set := func(r Result) { res.Store(&r) }
		set(missing("NoSigner", "edge nodes cannot join"))
		reg := prometheus.NewRegistry()
		r := &Reporter{Client: client, Namespace: "ns", Pod: "hub", Registerer: reg, Logger: slog.New(slog.DiscardHandler),
			Checks: []Check{{Type: NodeCertificates, Run: func(context.Context) Result { return *res.Load() }}}}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go r.Run(ctx)
		step := func(d time.Duration) { time.Sleep(d); synctest.Wait() }
		events := func() []corev1.Event {
			l, err := client.CoreV1().Events("ns").List(ctx, metav1.ListOptions{})
			if err != nil {
				t.Fatal(err)
			}
			return l.Items
		}
		condition := func() *corev1.PodCondition {
			p, err := client.CoreV1().Pods("ns").Get(ctx, "hub", metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if len(p.Status.Conditions) == 0 {
				return nil
			}
			return &p.Status.Conditions[0]
		}
		gauge := func(v string) {
			t.Helper()
			if err := testutil.GatherAndCompare(reg, strings.NewReader("# HELP edge_hub_cluster_check What the cluster gives 2k8s-edge: 1 it is there, 0 it is missing, -1 not known yet.\n"+
				"# TYPE edge_hub_cluster_check gauge\nedge_hub_cluster_check{check=\"edge.2you.io/NodeCertificates\"} "+v+"\n")); err != nil {
				t.Error(err)
			}
		}

		step(time.Second)
		if condition() != nil {
			t.Fatal("written by an apiserver that is away")
		}
		broken.Store(false)
		step(2 * time.Minute)
		if c := condition(); c == nil || c.Type != NodeCertificates || c.Status != corev1.ConditionFalse || c.Reason != "NoSigner" || c.Message != "edge nodes cannot join" {
			t.Fatalf("condition %+v", c)
		}
		gauge("0")
		ev := events()
		if len(ev) != 1 || ev[0].InvolvedObject.UID != "u" || ev[0].Type != corev1.EventTypeWarning || ev[0].Reason != "NoSigner" || ev[0].Message != "edge nodes cannot join" {
			t.Fatalf("events %+v", ev)
		}
		set(ok("signed"))
		step(2 * time.Minute)
		if c := condition(); c.Status != corev1.ConditionTrue {
			t.Fatalf("condition %+v", c)
		}
		gauge("1")
		if n := len(events()); n != 1 {
			t.Errorf("%d events", n)
		}
		set(unknown("NoneAsked", ""))
		step(2 * time.Minute)
		gauge("-1")
	})
}

func TestRemind(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := fake.NewClientset(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "hub"}})
		n := 0
		client.PrependReactor("create", "events", func(clienttesting.Action) (bool, runtime.Object, error) {
			n++
			if n == 1 {
				return true, nil, errors.New("away")
			}
			return true, nil, nil
		})
		r := &Reporter{Client: client, Namespace: "ns", Pod: "hub", Registerer: prometheus.NewRegistry(), Logger: slog.New(slog.DiscardHandler), Checks: []Check{NoKubeletAccess()}}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go r.Run(ctx)
		time.Sleep(80 * time.Minute)
		synctest.Wait()
		if n != 4 { // a failure, its retry, and one every half hour
			t.Errorf("%d events", n)
		}
	})
}

// An answer that holds is not asked for again until then, a bad one each round.
func TestHolds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var n atomic.Int32
		r := &Reporter{Client: fake.NewClientset(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "hub"}}), Namespace: "ns", Pod: "hub",
			Registerer: prometheus.NewRegistry(), Logger: slog.New(slog.DiscardHandler), Checks: []Check{{Type: Authorization, Holds: time.Hour, Run: func(context.Context) Result {
				if n.Add(1) < 3 {
					return unknown("NotRead", "")
				}
				return ok("")
			}}}}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go r.Run(ctx)
		time.Sleep(50 * time.Minute)
		synctest.Wait()
		if n.Load() != 3 {
			t.Errorf("asked %d times", n.Load())
		}
		time.Sleep(20 * time.Minute)
		synctest.Wait()
		if n.Load() != 4 {
			t.Errorf("asked %d times", n.Load())
		}
	})
}

func TestRedirectCheck(t *testing.T) {
	loop := netip.MustParsePrefix("127.8.0.0/16") // stands in for a range that is redirected
	want(t, Redirect(loop, 1).Run(t.Context()), corev1.ConditionFalse, "NoRedirect", "127.8.0.0:1")

	for _, c := range []struct {
		says   string
		status corev1.ConditionStatus
		reason string
	}{{redirect.Banner, corev1.ConditionTrue, "OK"}, {"SSH-2.0-OpenSSH_9.9\n", corev1.ConditionFalse, "NoRedirect"}, {"", corev1.ConditionFalse, "NoRedirect"}} {
		ln, err := net.Listen("tcp", "127.8.0.0:0")
		if err != nil {
			t.Skip("only Linux has all of 127/8: ", err)
		}
		go func() {
			if conn, err := ln.Accept(); err == nil {
				_, _ = io.WriteString(conn, c.says)
				conn.Close()
			}
		}()
		want(t, Redirect(loop, uint16(ln.Addr().(*net.TCPAddr).Port)).Run(t.Context()), c.status, c.reason, "")
		ln.Close()
	}
}

func TestEgressCheck(t *testing.T) {
	host := ""
	client := fake.NewClientset()
	c := Egress(client, "ns", "hub", func() string { return host })
	want(t, c.Run(t.Context()), corev1.ConditionFalse, "NoEgressSelector", "--egress-selector-config-file")
	host = "10.0.0.1"
	want(t, c.Run(t.Context()), corev1.ConditionFalse, "DialsByAddress", "Hostname")
	asked := 0 // the apiserver, which now has the flag
	client.PrependReactor("get", "pods", func(clienttesting.Action) (bool, runtime.Object, error) {
		asked++
		host = "core-a"
		return false, nil, nil
	})
	for range 2 {
		want(t, c.Run(t.Context()), corev1.ConditionTrue, "OK", "")
	}
	if asked != 1 {
		t.Errorf("asked %d times", asked)
	}
	want(t, NoKubeletAccess().Run(t.Context()), corev1.ConditionFalse, "NotConfigured", "--virtual-node-cidr")
}

func TestSigner(t *testing.T) {
	now := time.Now()
	csr := func(name string, age time.Duration, change func(*certv1.CertificateSigningRequest)) *certv1.CertificateSigningRequest {
		c := &certv1.CertificateSigningRequest{ObjectMeta: metav1.ObjectMeta{Name: name, CreationTimestamp: metav1.NewTime(now.Add(-age))},
			Spec: certv1.CertificateSigningRequestSpec{SignerName: certv1.KubeAPIServerClientKubeletSignerName, Username: "system:bootstrap:abcdef", Groups: []string{edgev1.BootstrapGroup}}}
		if change != nil {
			change(c)
		}
		return c
	}
	with := func(typ certv1.RequestConditionType) func(*certv1.CertificateSigningRequest) {
		return func(c *certv1.CertificateSigningRequest) {
			c.Status.Conditions = []certv1.CertificateSigningRequestCondition{{Type: typ}}
		}
	}
	signed := func(c *certv1.CertificateSigningRequest) {
		with(certv1.CertificateApproved)(c)
		c.Status.Certificate = []byte("x")
	}
	type csrs = []*certv1.CertificateSigningRequest
	for name, c := range map[string]struct {
		asked  csrs
		status corev1.ConditionStatus
		reason string
		msg    string
	}{
		"nothing asked":   {nil, corev1.ConditionUnknown, "NoneAsked", ""},
		"signed":          {csrs{csr("a", time.Hour, signed)}, corev1.ConditionTrue, "OK", ""},
		"not signed":      {csrs{csr("a", time.Hour, with(certv1.CertificateApproved))}, corev1.ConditionFalse, "NoSigner", "edge nodes cannot join"},
		"not approved":    {csrs{csr("a", time.Hour, nil)}, corev1.ConditionFalse, "NotApproved", "bootstrap-rbac.yaml"},
		"too young":       {csrs{csr("a", time.Minute, nil)}, corev1.ConditionUnknown, "NoneAsked", ""},
		"denied":          {csrs{csr("a", time.Hour, with(certv1.CertificateDenied))}, corev1.ConditionUnknown, "NoneAsked", ""},
		"works again":     {csrs{csr("a", time.Hour, nil), csr("b", time.Minute, signed)}, corev1.ConditionTrue, "OK", ""},
		"no longer works": {csrs{csr("a", time.Hour, signed), csr("b", 5*time.Minute, with(certv1.CertificateApproved))}, corev1.ConditionFalse, "NoSigner", "request b"},
		"a core node's renewal": {csrs{csr("a", time.Hour, nil), csr("b", time.Minute, func(c *certv1.CertificateSigningRequest) {
			signed(c)
			c.Spec.Username, c.Spec.Groups = "system:node:core-a", []string{edgev1.NodesGroup}
		})}, corev1.ConditionFalse, "NotApproved", "request a"},
	} {
		t.Run(name, func(t *testing.T) {
			var objs []runtime.Object
			for _, r := range c.asked {
				objs = append(objs, r)
			}
			want(t, Signer(fake.NewClientset(objs...)).Run(t.Context()), c.status, c.reason, c.msg)
		})
	}
}

func TestAuthorized(t *testing.T) {
	for _, allowed := range []bool{true, false} {
		client := fake.NewClientset()
		client.PrependReactor("create", "selfsubjectaccessreviews", func(clienttesting.Action) (bool, runtime.Object, error) {
			return true, &authzv1.SelfSubjectAccessReview{Status: authzv1.SubjectAccessReviewStatus{Allowed: allowed}}, nil
		})
		if allowed {
			want(t, Authorized(client).Run(t.Context()), corev1.ConditionFalse, "NotLimited", "--authorization-mode=Node,RBAC")
		} else {
			want(t, Authorized(client).Run(t.Context()), corev1.ConditionTrue, "OK", "")
		}
	}
	client := fake.NewClientset()
	client.PrependReactor("*", "*", func(clienttesting.Action) (bool, runtime.Object, error) { return true, nil, errors.New("away") })
	want(t, Authorized(client).Run(t.Context()), corev1.ConditionUnknown, "NotRead", "away")
	want(t, Signer(client).Run(t.Context()), corev1.ConditionUnknown, "NotRead", "away")
}
