package hub

import (
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/streaming/pkg/httpstream"
	"k8s.io/streaming/pkg/httpstream/spdy"

	"github.com/2youio/2k8s-edge/internal/tunnel/tunneltest"
)

const (
	apiserverUser = "kube-apiserver-kubelet-client"
	metricsUser   = "metrics-server"
)

// fakeKubelet serves exec (cat, with "err" on stderr), logs, port-forward to an echo server
// and metrics, over TLS to the apiserver's and metrics-server's client certificates only.
func fakeKubelet(t *testing.T, p *pki, node string, ips ...net.IP) (addr string) {
	t.Helper()
	pod := tunneltest.EchoServer(t)
	mux := http.NewServeMux()
	mux.HandleFunc("/exec", serveExec)
	mux.HandleFunc("/portForward", func(w http.ResponseWriter, r *http.Request) { servePortForward(w, r, pod) })
	mux.HandleFunc("/containerLogs", func(w http.ResponseWriter, r *http.Request) {
		for i := 0; r.Context().Err() == nil; i++ {
			fmt.Fprintf(w, "line %d\n", i)
			w.(http.Flusher).Flush()
			if r.FormValue("follow") == "" {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	})
	mux.HandleFunc("/metrics/resource", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprintf(w, "node %s\n", node) })
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if c := r.TLS.PeerCertificates; len(c) == 0 || !slices.Contains([]string{apiserverUser, metricsUser}, c[0].Subject.CommonName) {
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
		mux.ServeHTTP(w, r)
	}))
	srv.TLS = &tls.Config{ClientAuth: tls.VerifyClientCertIfGiven, ClientCAs: p.clusterCA.Pool(),
		Certificates: []tls.Certificate{p.clusterCA.Issue(t, tunneltest.Leaf{CN: node, DNS: []string{node}, IPs: ips}).TLS}}
	srv.StartTLS()
	t.Cleanup(func() { srv.CloseClientConnections(); srv.Close() })
	return srv.Listener.Addr().String()
}

// upgrade answers a SPDY upgrade and returns the streams the client opens.
func upgrade(w http.ResponseWriter, r *http.Request, protocols ...string) (httpstream.Connection, <-chan httpstream.Stream) {
	streams := make(chan httpstream.Stream, 16)
	if _, err := httpstream.Handshake(r, w, protocols); err != nil {
		return nil, nil
	}
	return spdy.NewResponseUpgrader().UpgradeResponse(w, r, func(s httpstream.Stream, replied <-chan struct{}) error {
		go func() { <-replied; streams <- s }()
		return nil
	}), streams
}

func serveExec(w http.ResponseWriter, r *http.Request) {
	conn, streams := upgrade(w, r, "v4.channel.k8s.io")
	if conn == nil {
		return
	}
	defer conn.Close()
	byType := map[string]httpstream.Stream{}
	for len(byType) < 4 {
		select {
		case s := <-streams:
			byType[s.Headers().Get(corev1.StreamType)] = s
		case <-conn.CloseChan():
			return
		}
	}
	_, _ = io.WriteString(byType[corev1.StreamTypeStderr], "err")
	_, _ = io.Copy(byType[corev1.StreamTypeStdout], byType[corev1.StreamTypeStdin])
	_ = json.NewEncoder(byType[corev1.StreamTypeError]).Encode(metav1.Status{Status: metav1.StatusSuccess})
	for _, s := range byType {
		_ = s.Close()
	}
	select { // let the client have it all
	case <-conn.CloseChan():
	case <-time.After(5 * time.Second):
	}
}

func servePortForward(w http.ResponseWriter, r *http.Request, pod string) {
	conn, streams := upgrade(w, r, "portforward.k8s.io")
	if conn == nil {
		return
	}
	defer conn.Close()
	pairs := map[string][]httpstream.Stream{}
	for {
		select {
		case <-conn.CloseChan():
			return
		case s := <-streams:
			id := s.Headers().Get(corev1.PortForwardRequestIDHeader)
			if pairs[id] = append(pairs[id], s); len(pairs[id]) < 2 {
				continue
			}
			data, errs := pairs[id][0], pairs[id][1]
			if data.Headers().Get(corev1.StreamType) == corev1.StreamTypeError {
				data, errs = errs, data
			}
			go func() {
				defer errs.Close()
				defer data.Close()
				c, err := net.Dial("tcp", pod)
				if err != nil {
					fmt.Fprint(errs, err)
					return
				}
				defer c.Close()
				go func() { _, _ = io.Copy(c, data); _ = c.(*net.TCPConn).CloseWrite() }()
				_, _ = io.Copy(data, c)
			}()
		}
	}
}
