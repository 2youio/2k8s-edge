package main

import (
	"net/http"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// metricsPath is not /metrics, which is the apiserver's.
const metricsPath = "/2k8s-kube-api/metrics"

// expiring is a certificate whose end limits how long the node can be offline.
type expiring struct {
	name   string
	expiry *prometheus.Desc
	load   certLoader
}

func kubeletExpiry(load certLoader) expiring {
	return expiring{"kubelet certificate", prometheus.NewDesc("edge_kube_api_kubelet_certificate_expiration_timestamp_seconds",
		"When the kubelet's client certificate expires. A node offline until then needs a new bootstrap token.", nil, nil), load}
}

func podsExpiry(load certLoader) expiring {
	return expiring{"certificate for pods", prometheus.NewDesc("edge_kube_api_pods_certificate_expiration_timestamp_seconds",
		"When the certificate for kubernetes.default expires. Pods of a node offline until then cannot open connections to the API.", nil, nil), load}
}

// withMetrics is next with the metrics at metricsPath, for anyone who can connect.
func withMetrics(next http.Handler, certs []expiring, more ...prometheus.Collector) http.Handler {
	reg := prometheus.NewRegistry()
	reg.MustRegister(more...)
	reg.MustRegister(prometheus.CollectorFunc(func(ch chan<- prometheus.Metric) {
		for _, c := range certs {
			if cert, err := c.load(); err == nil {
				ch <- prometheus.MustNewConstMetric(c.expiry, prometheus.GaugeValue, float64(cert.Leaf.NotAfter.Unix()))
			}
		}
	}))
	metrics := promhttp.HandlerFor(reg, promhttp.HandlerOpts{})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == metricsPath {
			metrics.ServeHTTP(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}
