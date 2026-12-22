// Package leader runs 2k8s-hub's controllers on the one hub that holds their Lease. Whatever
// ends them, the lost Lease or missing CRDs too, only starts them again: the hub's tunnels go on.
package leader

import (
	"cmp"
	"context"
	"crypto/x509"
	"fmt"
	"log/slog"
	"net/netip"
	"sync/atomic"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/utils/clock"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/castore"
	"github.com/2youio/2k8s-edge/internal/controller/autonomy"
	"github.com/2youio/2k8s-edge/internal/controller/convert"
	"github.com/2youio/2k8s-edge/internal/controller/csr"
	"github.com/2youio/2k8s-edge/internal/controller/hoststep"
	"github.com/2youio/2k8s-edge/internal/controller/kubeletaddress"
	"github.com/2youio/2k8s-edge/internal/controller/nodegroup"
	"github.com/2youio/2k8s-edge/internal/controller/nodes"
	"github.com/2youio/2k8s-edge/internal/controller/podcidr"
	"github.com/2youio/2k8s-edge/internal/controller/site"
	"github.com/2youio/2k8s-edge/internal/controller/upgrade"
	"github.com/2youio/2k8s-edge/internal/pki"
	"github.com/2youio/2k8s-edge/internal/tunnel"
)

// LeaseName is the Lease the hubs elect the leader with.
const LeaseName = "2k8s-hub-controllers"

const (
	upgradePoll        = 5 * time.Second
	upgradePendingPoll = 30 * time.Second
	sitePeriod         = 30 * time.Second
	podCIDRRetry       = time.Minute
	kubeEdgeCount      = 5 * time.Minute
	// stopTimeout is how long reconciles may take to end before the Lease is released.
	stopTimeout = 10 * time.Second
)

// caPeriod is how long a renewed CA, or a ConfigMap that someone changed, may wait.
const caPeriod = 10 * time.Minute

// Config configures the controllers.
type Config struct {
	REST *rest.Config
	// Namespace holds the Lease and the CA of 2k8s-kube-api.
	Namespace string
	Tunnels   nodes.Tunnels
	// CANamespaces also get the ConfigMap with that CA's certificate.
	CANamespaces []string
	// APIServer returns the apiserver's serving certificate: no node gets one for its names.
	APIServer func(ctx context.Context) (*x509.Certificate, error)
	// PodSigner signs the certificates that nodes show their pods as kubernetes.default.
	PodSigner string
	// DefaultRange gives podCIDRs to nodes without a Site's range; without it they get none.
	DefaultRange netip.Prefix
	// KubeletPort is the port that the kubelets of all edge nodes should have.
	KubeletPort int
	// MaintenanceTaint is the key of the taint that takes DaemonSets off a node; it has a default.
	MaintenanceTaint string
	// Settle delays the first start: to a hub that has just started, edges on their way back
	// to it, and those its peers hold, look disconnected. Certificates wait for it too.
	Settle time.Duration
	// LeaseDuration is how long a dead leader keeps the Lease.
	LeaseDuration time.Duration
	// MinBackoff and MaxBackoff bound the delay of another start; defaults 1 s and 1 min.
	MinBackoff, MaxBackoff time.Duration
	// KubeEdgePeriod is how often to look whether KubeEdge has come or gone; default 1 min.
	KubeEdgePeriod time.Duration
	Logger         *slog.Logger
}

// Run runs the controllers whenever this hub leads, until ctx ends; then it gives up the Lease.
func Run(ctx context.Context, cfg Config) {
	cfg.REST = rest.CopyConfig(cfg.REST)
	cfg.REST.ContentType = "" // custom resources have no protobuf form
	backoff := tunnel.Backoff{Min: cmp.Or(cfg.MinBackoff, time.Second), Max: cmp.Or(cfg.MaxBackoff, time.Minute)}
	select {
	case <-ctx.Done():
		return
	case <-time.After(cfg.Settle):
	}
	tunnel.Retry(ctx, backoff, cfg.lead, func(err error, d time.Duration) {
		cfg.Logger.Warn("controllers stopped", "err", err, "retry_in", d)
	})
}

// lead waits for the Lease and runs the controllers until something ends them. A manager
// starts only once, so each call makes its own, with controllers that remember nothing.
func (cfg Config) lead(ctx context.Context, up func()) error {
	crds, err := discovery.NewDiscoveryClientForConfig(cfg.REST)
	if err != nil {
		return err
	}
	if err := checkCRDs(crds); err != nil {
		return err
	}
	kubeEdge, err := hasKubeEdge(ctx, crds)
	if apierrors.IsForbidden(err) {
		cfg.Logger.Warn("nothing is done for KubeEdge: 2k8s-hub lacks the rights of deploy/kubeedge", "err", err)
	} else if err != nil {
		return err
	}
	mgr, err := ctrl.NewManager(cfg.REST, ctrl.Options{
		Scheme:                        nodes.Scheme(),
		Metrics:                       metricsserver.Options{BindAddress: "0"}, // 2k8s-hub serves them
		LeaderElection:                true,
		LeaderElectionID:              LeaseName,
		LeaderElectionNamespace:       cfg.Namespace,
		LeaderElectionReleaseOnCancel: true,
		LeaseDuration:                 &cfg.LeaseDuration,
		RenewDeadline:                 ptr.To(cfg.LeaseDuration * 2 / 3),
		RetryPeriod:                   ptr.To(cfg.LeaseDuration * 2 / 15),
		GracefulShutdownTimeout:       ptr.To(stopTimeout),
		// Names are taken for the life of the process.
		Controller: config.Controller{SkipNameValidation: ptr.To(true)},
		Cache: cache.Options{
			DefaultTransform: cache.TransformStripManagedFields(),
			ByObject:         map[client.Object]cache.ByObject{&corev1.Node{}: {Transform: slimNode}},
		},
	})
	if err != nil {
		return err
	}
	if err := cfg.setup(mgr, crds, kubeEdge); err != nil {
		return err
	}
	up()
	return mgr.Start(ctx)
}

func (cfg Config) setup(mgr ctrl.Manager, crds discovery.DiscoveryInterface, kubeEdge bool) error {
	rc := rest.CopyConfig(cfg.REST) // a client of it has a rate limit of its own
	rc.ContentType = runtime.ContentTypeProtobuf
	pods, err := kubernetes.NewForConfig(rc)
	if err != nil {
		return err
	}
	clientset, err := kubernetes.NewForConfig(cfg.REST)
	if err != nil {
		return err
	}
	store := &castore.Store{Client: clientset, Namespace: cfg.Namespace, Name: castore.KubeAPICA, Constraint: pki.LoopbackOnly, Namespaces: cfg.CANamespaces}
	var ca atomic.Pointer[pki.CA]
	if err := mgr.Add(manager.RunnableFunc(func(ctx context.Context) error { // only on the leader
		store.Keep(ctx, caPeriod, cfg.Logger, func(c *pki.CA) error { ca.Store(c); return nil })
		return nil
	})); err != nil {
		return err
	}
	upgrades := &upgrade.Reconciler{
		Client: mgr.GetClient(), Pods: mgr.GetAPIReader(), Clock: clock.RealClock{}, Tunnels: cfg.Tunnels,
		Recorder: mgr.GetEventRecorder("edgenodeupgrade"), Poll: upgradePoll, PendingPoll: upgradePendingPoll,
		MaintenanceTaint: cfg.MaintenanceTaint,
		HostStep:         &hoststep.Jobs{Client: mgr.GetClient(), Reader: mgr.GetAPIReader()},
	}
	reserved := podcidr.CalicoPools(mgr.GetAPIReader(), clock.RealClock{})
	podCIDRs := &podcidr.Allocator{
		Client: mgr.GetClient(), Recorder: mgr.GetEventRecorder("edge-podcidr"),
		DefaultRange: cfg.DefaultRange, Reserved: reserved, Retry: podCIDRRetry,
	}
	upgrades.PodCIDRs = podCIDRs
	reconcilers := []interface{ SetupWithManager(ctrl.Manager) error }{
		upgrades,
		&site.StatusReconciler{Client: mgr.GetClient(), Tunnels: cfg.Tunnels, Reserved: reserved, Period: sitePeriod},
		&site.SettingsReconciler{Client: mgr.GetClient()},
		podCIDRs,
		&autonomy.Reconciler{Nodes: mgr.GetClient(), Pods: pods, MinBackoff: time.Second, MaxBackoff: time.Minute},
		&kubeletaddress.Reconciler{Client: mgr.GetClient(), Recorder: mgr.GetEventRecorder("edge-kubelet-address"), Port: cfg.KubeletPort},
		&csr.Reconciler{Client: mgr.GetClient(), CA: ca.Load, APIServer: cfg.APIServer,
			PodSigner: cfg.PodSigner, APIService: func(ctx context.Context) ([]netip.Addr, error) { return apiService(ctx, clientset) }},
		&csr.NodeReconciler{Client: mgr.GetClient(), Tunnels: cfg.Tunnels},
	}
	if kubeEdge {
		upgrades.Convert = &convert.Jobs{Client: mgr.GetClient(), Reader: mgr.GetAPIReader()}
		reconcilers = append(reconcilers,
			&convert.NodeReconciler{Client: mgr.GetClient()},
			&nodegroup.Reconciler{Client: mgr.GetClient(), Groups: mgr.GetCache(), Recorder: mgr.GetEventRecorder("edge-nodegroup")},
			&upgrade.CountReconciler{Client: mgr.GetClient(), Reader: mgr.GetAPIReader(), Clock: clock.RealClock{}, Period: kubeEdgeCount},
		)
	}
	if err := mgr.Add(manager.RunnableFunc(func(ctx context.Context) error { return cfg.watchKubeEdge(ctx, crds, kubeEdge) })); err != nil {
		return err
	}
	for _, r := range reconcilers {
		if err := r.SetupWithManager(mgr); err != nil {
			return err
		}
	}
	return nil
}

// apiService returns the addresses of the Service default/kubernetes.
func apiService(ctx context.Context, client kubernetes.Interface) ([]netip.Addr, error) {
	svc, err := client.CoreV1().Services(metav1.NamespaceDefault).Get(ctx, "kubernetes", metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	var out []netip.Addr
	for _, s := range svc.Spec.ClusterIPs {
		ip, err := netip.ParseAddr(s)
		if err != nil {
			return nil, err
		}
		out = append(out, ip)
	}
	return out, nil
}

// hasKubeEdge reports whether the cluster has KubeEdge's CRDs and lets 2k8s-hub read them: a cache
// that may not would end all controllers. Its error is Forbidden without the right.
func hasKubeEdge(ctx context.Context, crds discovery.DiscoveryInterface) (bool, error) {
	served, err := discovery.IsResourceEnabled(crds, nodegroup.Resource)
	if err != nil || !served {
		return false, err
	}
	r := nodegroup.Resource
	err = crds.RESTClient().Get().AbsPath("/apis", r.Group, r.Version, r.Resource).Param("limit", "1").Do(ctx).Error()
	return err == nil, err
}

// watchKubeEdge ends the controllers when what hasKubeEdge says has changed: others start then.
func (cfg Config) watchKubeEdge(ctx context.Context, crds discovery.DiscoveryInterface, had bool) error {
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(cmp.Or(cfg.KubeEdgePeriod, time.Minute)):
		}
		if has, err := hasKubeEdge(ctx, crds); (err == nil || apierrors.IsForbidden(err)) && has != had {
			return fmt.Errorf("%s: usable is now %t", nodegroup.Resource.GroupResource(), has)
		}
	}
}

// checkCRDs returns an error unless both CRDs are served. Without the check a leader would
// hold the Lease and list every Node only to time out on the missing kinds.
func checkCRDs(crds discovery.DiscoveryInterface) error {
	for _, resource := range []string{"sites", "edgenodeupgrades"} {
		gvr := edgev1.SchemeGroupVersion.WithResource(resource)
		ok, err := discovery.IsResourceEnabled(crds, gvr)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("the CRD of %s is not installed", gvr.GroupResource())
		}
	}
	return nil
}

var stripManagedFields = cache.TransformStripManagedFields()

// slimNode drops what no controller reads, which is most of a Node.
func slimNode(o any) (any, error) {
	if n, ok := o.(*corev1.Node); ok {
		n.Status = corev1.NodeStatus{Conditions: n.Status.Conditions, Addresses: n.Status.Addresses,
			DaemonEndpoints: n.Status.DaemonEndpoints,
			NodeInfo:        corev1.NodeSystemInfo{KubeletVersion: n.Status.NodeInfo.KubeletVersion}}
	}
	return stripManagedFields(o)
}
