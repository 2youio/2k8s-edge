package hub

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"k8s.io/apimachinery/pkg/util/sets"
)

// metrics are 2k8s-hub's Prometheus metrics.
type metrics struct {
	Tunnels         *prometheus.GaugeVec   // kind=node|bootstrap
	Connects        *prometheus.CounterVec // kind
	Disconnects     *prometheus.CounterVec // reason
	AuthFailures    prometheus.Counter
	StreamsOpen     *prometheus.GaugeVec   // direction=edge_to_core|core_to_edge
	StreamsRefused  *prometheus.CounterVec // target
	Bytes           *prometheus.CounterVec // direction=up|down (edge→core, core→edge)
	PeerForwards    *prometheus.CounterVec // direction=out|in
	KubeletConnects *prometheus.CounterVec // target=edge|direct|none, result
	KubeletOpen     *prometheus.GaugeVec   // target=edge|direct
	PodConnects     *prometheus.CounterVec // result
	PodOpen         prometheus.Gauge
}

// newMetrics creates the metrics of h, on reg if not nil.
func newMetrics(reg prometheus.Registerer, h *Hub) *metrics {
	f := promauto.With(reg)
	f.NewGaugeFunc(prometheus.GaugeOpts{
		Name: "edge_hub_peers", Help: "Peer hubs whose registry this hub holds."},
		func() float64 { return float64(len(h.reg.Hubs()) - 1) })
	f.NewGaugeFunc(prometheus.GaugeOpts{
		Name: "edge_hub_holder_conflicts", Help: "Nodes claimed by more than one hub."},
		func() float64 { return float64(h.reg.Conflicts()) })
	if reg != nil {
		reg.MustRegister(nodeTunnels{h})
	}
	return &metrics{
		Tunnels: f.NewGaugeVec(prometheus.GaugeOpts{
			Name: "edge_hub_tunnels", Help: "Tunnels held by this hub."}, []string{"kind"}),
		Connects: f.NewCounterVec(prometheus.CounterOpts{
			Name: "edge_hub_tunnel_connects_total", Help: "Tunnels accepted."}, []string{"kind"}),
		Disconnects: f.NewCounterVec(prometheus.CounterOpts{
			Name: "edge_hub_tunnel_disconnects_total", Help: "Tunnels ended, by reason."}, []string{"reason"}),
		AuthFailures: f.NewCounter(prometheus.CounterOpts{
			Name: "edge_hub_tunnel_auth_failures_total", Help: "Tunnels refused for their credentials."}),
		StreamsOpen: f.NewGaugeVec(prometheus.GaugeOpts{
			Name: "edge_hub_streams_open", Help: "Open streams."}, []string{"direction"}),
		StreamsRefused: f.NewCounterVec(prometheus.CounterOpts{
			Name: "edge_hub_streams_refused_total", Help: "Streams refused, by requested target."}, []string{"target"}),
		Bytes: f.NewCounterVec(prometheus.CounterOpts{
			Name: "edge_hub_stream_bytes_total", Help: "Bytes spliced; up is edge to core."}, []string{"direction"}),
		PeerForwards: f.NewCounterVec(prometheus.CounterOpts{
			Name: "edge_hub_peer_forwards_total", Help: "Streams forwarded between hubs."}, []string{"direction"}),
		KubeletConnects: f.NewCounterVec(prometheus.CounterOpts{
			Name: "edge_hub_kubelet_connects_total", Help: "Connections of the core to kubelets, by target and result."},
			[]string{"target", "result"}),
		KubeletOpen: f.NewGaugeVec(prometheus.GaugeOpts{
			Name: "edge_hub_kubelet_open", Help: "Open connections to kubelets."}, []string{"target"}),
		PodConnects: f.NewCounterVec(prometheus.CounterOpts{
			Name: "edge_hub_pod_connects_total", Help: "Connections of this host to pods of edge nodes, by result."}, []string{"result"}),
		PodOpen: f.NewGauge(prometheus.GaugeOpts{
			Name: "edge_hub_pod_open", Help: "Open connections of this host to pods of edge nodes."}),
	}
}

var nodeTunnelUp = prometheus.NewDesc("edge_hub_node_tunnel_up",
	"1 from the hub holding the node's tunnel; 0 from the lowest-named hub if none does.", []string{"node"}, nil)

// nodeTunnels reports each node's tunnel as it is at the scrape. Down nodes are
// known by their Nodes' EdgeConnected, which outlives the hubs but not the node.
type nodeTunnels struct{ h *Hub }

func (c nodeTunnels) Describe(ch chan<- *prometheus.Desc) { ch <- nodeTunnelUp }

func (c nodeTunnels) Collect(ch chan<- prometheus.Metric) {
	report := func(node string, v float64) {
		ch <- prometheus.MustNewConstMetric(nodeTunnelUp, prometheus.GaugeValue, v, node)
	}
	held := c.h.reg.Held()
	for _, node := range held {
		report(node, 1)
	}
	if c.h.cfg.Conditions == nil || !c.h.lowest() {
		return
	}
	up := sets.New(held...) // a node may go down during the scrape
	for _, node := range c.h.cfg.Conditions.edges() {
		if !up.Has(node) && !c.h.HasTunnel(node) {
			report(node, 0)
		}
	}
}
