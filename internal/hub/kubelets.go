package hub

import (
	"bufio"
	"cmp"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/2youio/2k8s-edge/internal/controller/nodes"
	"github.com/2youio/2k8s-edge/internal/tunnel"
)

const (
	maxConnectRequest = 16 << 10
	// directDialTimeout is that of kube-apiserver's own dialer.
	directDialTimeout = 30 * time.Second
)

// Targets and results in the metrics of the connections to kubelets.
const (
	targetEdge   = "edge"
	targetDirect = "direct"
	targetNone   = "none" // refused before it was known

	resultOK       = "ok"
	resultRefused  = "refused"
	resultShared   = "shared_address"
	resultNoTunnel = "no_tunnel"
	resultFailed   = "failed"
)

// connectError is why a connection failed.
type connectError struct {
	result string
	msg    string
	// code is for a client of the proxy: 502 if zero.
	code int
}

func (e *connectError) Error() string { return e.msg }

func refused(code int, format string, a ...any) error {
	return &connectError{resultRefused, fmt.Sprintf(format, a...), code}
}

var errNoRequest = errors.New("no request")

// kubeletProxy is a listener for CONNECT requests. It is not an http.Server, which could not put
// the reason of a refusal in the status line.
type kubeletProxy struct {
	h     *Hub
	nodes *NodeWatch
	// user is the common name of the only client certificate let in.
	user string
}

// ServeKubeletProxy is an HTTPS proxy on ln to the kubelets of Nodes, by node name, until the
// hub is closed. It is for metrics-server: only a client certificate of user gets in. Its
// scrapes are expendable: they come again, and its idle connections would hold every edge.
func (h *Hub) ServeKubeletProxy(ln net.Listener, serving *tls.Config, nodes *NodeWatch, user string) error {
	if user == "" {
		return errors.New("the kubelet proxy needs a user")
	}
	serving = serving.Clone()
	serving.ClientAuth = tls.RequireAndVerifyClientCert
	return tunnel.AcceptAll(h.ctx, tls.NewListener(ln, serving), (&kubeletProxy{h: h, nodes: nodes, user: user}).serveConn)
}

func (e *kubeletProxy) serveConn(c net.Conn) {
	defer c.Close()
	defer context.AfterFunc(e.h.ctx, func() { _ = c.Close() })()
	target, err := readConnect(c)
	if errors.Is(err, errNoRequest) {
		if !errors.Is(err, io.EOF) {
			e.h.log.Info("no CONNECT request", "remote", c.RemoteAddr(), "err", err)
		}
		return
	}
	if err == nil {
		err = e.authorize(c)
	}
	var to kubelet
	if err == nil {
		to, err = e.route(target)
	}
	if err == nil {
		err = e.h.carry(c, to, func() error { return respond(c, http.StatusOK, "Connection established") })
	}
	if err != nil {
		ce := e.h.failed(target, to, err)
		_ = respond(c, cmp.Or(ce.code, http.StatusBadGateway), ce.msg)
	}
}

// kubelet is where a connection goes: to the edge node called node, or directly to addr.
type kubelet struct {
	node, addr string
	// expendable streams are not waited for by a hub that stops.
	expendable bool
}

// class is the target in the metrics.
func (k kubelet) class() string {
	switch {
	case k.node != "":
		return targetEdge
	case k.addr != "":
		return targetDirect
	}
	return targetNone
}

// carry connects c with the kubelet at to, and returns once that has ended, or an error if it did not
// come about. connected is called before any data.
func (h *Hub) carry(c net.Conn, to kubelet, connected func() error) error {
	if !to.expendable {
		defer h.hold(&h.kubeletStreams)()
	}
	hd := tunnel.Header{Target: tunnel.TargetKubelet, Node: to.node, Expendable: to.expendable}
	var remote net.Conn
	var err error
	if to.node != "" {
		remote, err = h.dialEdge(hd)
	} else {
		d := net.Dialer{Timeout: directDialTimeout}
		remote, err = d.DialContext(h.ctx, "tcp", to.addr)
	}
	if err != nil {
		return err
	}
	defer remote.Close()
	h.m.KubeletConnects.WithLabelValues(to.class(), resultOK).Inc()
	open := h.m.KubeletOpen.WithLabelValues(to.class())
	open.Inc()
	defer open.Dec()
	switch {
	case connected() != nil: // the client is gone
	case to.node != "":
		h.spliceToEdge(hd, remote, c)
	default:
		tunnel.Splice(remote, c, tunnel.Uncounted{}, tunnel.Uncounted{})
	}
	return nil
}

// failed logs and counts a connection that did not come about.
func (h *Hub) failed(target string, to kubelet, err error) *connectError {
	ce := asConnectError(err)
	level := slog.LevelInfo
	switch ce.result {
	case resultNoTunnel:
		level = slog.LevelDebug // metrics-server tries every edge at every scrape
	case resultShared:
		level = slog.LevelError
	}
	h.log.Log(h.ctx, level, "kubelet not reached", "target", target, "err", ce.msg)
	h.m.KubeletConnects.WithLabelValues(to.class(), ce.result).Inc()
	return ce
}

func asConnectError(err error) *connectError {
	var ce *connectError
	if !errors.As(err, &ce) {
		ce = &connectError{result: resultFailed, msg: err.Error()}
	}
	return ce
}

// readConnect reads a CONNECT request and returns its target.
func readConnect(c net.Conn) (string, error) {
	_ = c.SetDeadline(time.Now().Add(tunnel.HandshakeTimeout))
	defer func() { _ = c.SetDeadline(time.Time{}) }()
	br := bufio.NewReader(io.LimitReader(c, maxConnectRequest))
	if _, err := br.Peek(1); err != nil {
		return "", fmt.Errorf("%w: %w", errNoRequest, err)
	}
	r, err := http.ReadRequest(br)
	switch {
	case err != nil:
		return "", refused(http.StatusBadRequest, "not an HTTP request: %v", err)
	case r.Method != http.MethodConnect:
		return "", refused(http.StatusMethodNotAllowed, "only CONNECT is served")
	case br.Buffered() > 0:
		return "", refused(http.StatusBadRequest, "data before the reply to CONNECT")
	}
	return r.URL.Host, nil
}

// respond answers a CONNECT. The client has the reason only from the status line, and takes
// anything after the header of a 200 for the target's.
func respond(c net.Conn, code int, reason string) error {
	reason = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, reason)
	end := "\r\n\r\n"
	if code != http.StatusOK {
		end = "\r\nContent-Length: 0\r\nConnection: close\r\n\r\n"
	}
	_ = c.SetWriteDeadline(time.Now().Add(tunnel.HandshakeTimeout))
	_, err := fmt.Fprintf(c, "HTTP/1.1 %d %.500s%s", code, reason, end)
	_ = c.SetWriteDeadline(time.Time{})
	return err
}

func (e *kubeletProxy) authorize(c net.Conn) error {
	if name := c.(*tls.Conn).ConnectionState().PeerCertificates[0].Subject.CommonName; name != e.user {
		return refused(http.StatusForbidden, "%q may not use this proxy", name)
	}
	return nil
}

// route tells where a CONNECT goes: only to the kubelet's port of a Node, by its name.
func (e *kubeletProxy) route(target string) (kubelet, error) {
	host, port, err := net.SplitHostPort(target)
	if err != nil {
		return kubelet{}, refused(http.StatusBadRequest, "bad target: %v", err)
	}
	ctx, cancel := context.WithTimeout(e.h.ctx, tunnel.HandshakeTimeout)
	defer cancel()
	n, err := e.nodes.get(ctx, strings.ToLower(host))
	if err != nil {
		return kubelet{}, &connectError{resultFailed, err.Error(), http.StatusServiceUnavailable}
	}
	if n == nil {
		return kubelet{}, refused(http.StatusForbidden, "%s is not a node", host)
	}
	to := kubelet{node: n.Name, expendable: true}
	if !nodes.IsEdge(n) {
		to = kubelet{addr: net.JoinHostPort(cmp.Or(nodes.InternalIP(n), host), port), expendable: true}
	}
	if want := nodes.KubeletPort(n); port != strconv.Itoa(want) {
		return to, refused(http.StatusForbidden, "port %s of node %s: only the kubelet's, %d, can be reached", port, n.Name, want)
	}
	return to, nil
}

func (h *Hub) dialEdge(hd tunnel.Header) (net.Conn, error) {
	c, err := h.dialNode(h.ctx, hd)
	switch {
	case errors.Is(err, ErrNotConnected):
		return nil, noTunnel(hd.Node)
	case err != nil:
		return nil, fmt.Errorf("edge node %s: %w", hd.Node, err)
	}
	return c, nil
}

func noTunnel(node string) error {
	return &connectError{resultNoTunnel, fmt.Sprintf("edge node %s has no tunnel to 2k8s-hub", node), http.StatusServiceUnavailable}
}
