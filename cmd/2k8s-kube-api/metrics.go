package main

import (
	"net/http"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// metricsPath is not /metrics, which is the apiserver's.
const metricsPath = "/2k8s-kube-api/metrics"

var certExpiry = prometheus.NewDesc("edge_kube_api_kubelet_certificate_expiration_timestamp_seconds",
	"When the kubelet's client certificate expires. A node offline until then needs a new bootstrap token.", nil, nil)

// withMetrics is next with the metrics at metricsPath, for anyone who can connect.
func withMetrics(next http.Handler, kubelet certLoader) http.Handler {
	metrics := metricsHandler(kubelet)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == metricsPath {
			metrics.ServeHTTP(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func metricsHandler(kubelet certLoader) http.Handler {
	reg := prometheus.NewRegistry()
	reg.MustRegister(prometheus.CollectorFunc(func(ch chan<- prometheus.Metric) {
		if cert, err := kubelet(); err == nil {
			ch <- prometheus.MustNewConstMetric(certExpiry, prometheus.GaugeValue, float64(cert.Leaf.NotAfter.Unix()))
		}
	}))
	return promhttp.HandlerFor(reg, promhttp.HandlerOpts{})
}
