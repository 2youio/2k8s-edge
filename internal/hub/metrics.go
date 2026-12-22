package hub

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// metrics are 2k8s-hub's Prometheus metrics.
type metrics struct {
	Tunnels        *prometheus.GaugeVec   // kind=node|bootstrap
	Connects       *prometheus.CounterVec // kind
	Disconnects    *prometheus.CounterVec // reason
	AuthFailures   prometheus.Counter
	StreamsOpen    *prometheus.GaugeVec   // direction=edge_to_core|core_to_edge
	StreamsRefused *prometheus.CounterVec // target
	Bytes          *prometheus.CounterVec // direction=up|down (edge→core, core→edge)
	PeerForwards   *prometheus.CounterVec // direction=out|in
	NodeTunnelUp   *prometheus.GaugeVec   // node
}

// newMetrics creates the metrics of a hub with registry r, on reg if not nil.
func newMetrics(reg prometheus.Registerer, r *Registry) *metrics {
	f := promauto.With(reg)
	f.NewGaugeFunc(prometheus.GaugeOpts{
		Name: "edge_hub_peers", Help: "Peer hubs whose registry this hub holds."},
		func() float64 { return float64(len(r.Hubs()) - 1) })
	f.NewGaugeFunc(prometheus.GaugeOpts{
		Name: "edge_hub_holder_conflicts", Help: "Nodes claimed by more than one hub."},
		func() float64 { return float64(r.Conflicts()) })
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
		NodeTunnelUp: f.NewGaugeVec(prometheus.GaugeOpts{
			Name: "edge_hub_node_tunnel_up",
			Help: "1 if this hub holds the node's tunnel, 0 if no hub does; no series if a peer does."}, []string{"node"}),
	}
}
