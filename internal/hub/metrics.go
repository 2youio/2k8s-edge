package hub

import "github.com/prometheus/client_golang/prometheus"

// Metrics are 2k8s-hub's Prometheus metrics.
type Metrics struct {
	Tunnels        *prometheus.GaugeVec   // kind=node|bootstrap
	Connects       *prometheus.CounterVec // kind
	Disconnects    *prometheus.CounterVec // reason
	AuthFailures   prometheus.Counter
	StreamsOpen    *prometheus.GaugeVec   // direction=edge_to_core|core_to_edge
	StreamsRefused *prometheus.CounterVec // target
	Bytes          *prometheus.CounterVec // direction=up|down (edge→core, core→edge)
	PeerForwards   *prometheus.CounterVec // direction=out|in
	Peers          prometheus.Gauge
	Conflicts      prometheus.GaugeFunc
	NodeTunnelUp   *prometheus.GaugeVec // node
}

// NewMetrics creates the metrics and registers them on reg, if not nil.
// conflicts reports how many nodes more than one hub claims.
func NewMetrics(reg prometheus.Registerer, conflicts func() int) *Metrics {
	m := &Metrics{
		Tunnels: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "edge_hub_tunnels", Help: "Tunnels held by this hub."}, []string{"kind"}),
		Connects: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "edge_hub_tunnel_connects_total", Help: "Tunnels accepted."}, []string{"kind"}),
		Disconnects: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "edge_hub_tunnel_disconnects_total", Help: "Tunnels ended, by reason."}, []string{"reason"}),
		AuthFailures: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "edge_hub_tunnel_auth_failures_total", Help: "Tunnels refused for their credentials."}),
		StreamsOpen: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "edge_hub_streams_open", Help: "Open streams."}, []string{"direction"}),
		StreamsRefused: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "edge_hub_streams_refused_total", Help: "Streams refused, by requested target."}, []string{"target"}),
		Bytes: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "edge_hub_stream_bytes_total", Help: "Bytes spliced; up is edge to core."}, []string{"direction"}),
		PeerForwards: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "edge_hub_peer_forwards_total", Help: "Streams forwarded between hubs."}, []string{"direction"}),
		Peers: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "edge_hub_peers", Help: "Peer hubs whose registry this hub holds."}),
		Conflicts: prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Name: "edge_hub_holder_conflicts", Help: "Nodes claimed by more than one hub."},
			func() float64 { return float64(conflicts()) }),
		NodeTunnelUp: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "edge_hub_node_tunnel_up", Help: "1 if this hub holds the node's tunnel, 0 once it is down."}, []string{"node"}),
	}
	if reg != nil {
		reg.MustRegister(m.Tunnels, m.Connects, m.Disconnects, m.AuthFailures, m.StreamsOpen,
			m.StreamsRefused, m.Bytes, m.PeerForwards, m.Peers, m.Conflicts, m.NodeTunnelUp)
	}
	return m
}
