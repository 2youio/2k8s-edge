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
	"net/netip"
	"strconv"
	"strings"
	"time"
	"unicode"

	corev1 "k8s.io/api/core/v1"

	"github.com/2youio/2k8s-edge/internal/controller/nodes"
	"github.com/2youio/2k8s-edge/internal/tunnel"
)

// kubeletPort is the kubelet's of a Node that reports none.
const kubeletPort = 10250

const (
	maxConnectRequest = 16 << 10
	// directDialTimeout is that of kube-apiserver's own dialer.
	directDialTimeout = 30 * time.Second
)

// Targets and results in the egress metrics.
const (
	targetEdge   = "edge"
	targetDirect = "direct"
	targetNone   = "none" // refused before it was known

	resultOK       = "ok"
	resultRefused  = "refused"
	resultNoTunnel = "no_tunnel"
	resultFailed   = "failed"
)

// connectError is why a CONNECT failed. kubectl shows its message to the user.
type connectError struct {
	code   int
	result string
	msg    string
}

func (e *connectError) Error() string { return e.msg }

func refused(code int, format string, a ...any) error {
	return &connectError{code, resultRefused, fmt.Sprintf(format, a...)}
}

var errNoRequest = errors.New("no request")

// egress is a listener for CONNECT requests. It is not an http.Server, which could not put
// the reason of a refusal in the status line.
type egress struct {
	h     *Hub
	nodes *NodeWatch
	// user, if set, is the common name of the only client certificate let in.
	user string
	// kubeletsOnly refuses everything but the kubelets' ports of Nodes.
	kubeletsOnly bool
	// expendable streams are not waited for by a hub that stops.
	expendable bool
}

// ServeEgress serves the HTTPConnect protocol of kube-apiserver's egress selector on ln, a Unix
// socket, until the hub is closed. Whoever can open the socket is taken for the apiserver.
func (h *Hub) ServeEgress(ln net.Listener, nodes *NodeWatch) error {
	return (&egress{h: h, nodes: nodes}).serve(ln)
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
	return (&egress{h: h, nodes: nodes, user: user, kubeletsOnly: true, expendable: true}).serve(tls.NewListener(ln, serving))
}

func (e *egress) serve(ln net.Listener) error { return tunnel.AcceptAll(e.h.ctx, ln, e.serveConn) }

func (e *egress) serveConn(c net.Conn) {
	defer c.Close()
	defer context.AfterFunc(e.h.ctx, func() { _ = c.Close() })()
	target, err := readConnect(c)
	if err == nil {
		err = e.authorize(c)
	}
	if err != nil {
		e.fail(c, target, targetNone, err)
		return
	}
	if !e.expendable {
		defer e.h.hold(&e.h.egress)()
	}
	class, to, err := e.route(target)
	hd := tunnel.Header{Target: tunnel.TargetKubelet, Node: to, Expendable: e.expendable}
	var remote net.Conn
	switch {
	case err != nil:
	case class == targetEdge:
		remote, err = e.dialEdge(hd)
	default:
		d := net.Dialer{Timeout: directDialTimeout}
		remote, err = d.DialContext(e.h.ctx, "tcp", to)
	}
	if err != nil {
		e.fail(c, target, class, err)
		return
	}
	defer remote.Close()
	e.h.m.EgressConnects.WithLabelValues(class, resultOK).Inc()
	open := e.h.m.EgressOpen.WithLabelValues(class)
	open.Inc()
	defer open.Dec()
	if respond(c, http.StatusOK, "Connection established") != nil {
		return
	}
	if class == targetEdge {
		e.h.spliceToEdge(hd, remote, c)
	} else {
		tunnel.Splice(remote, c, tunnel.Uncounted{}, tunnel.Uncounted{})
	}
}

// fail answers a CONNECT that failed, if one came.
func (e *egress) fail(c net.Conn, target, class string, err error) {
	if errors.Is(err, errNoRequest) {
		if !errors.Is(err, io.EOF) {
			e.h.log.Info("no CONNECT request", "remote", c.RemoteAddr(), "err", err)
		}
		return
	}
	var ce *connectError
	if !errors.As(err, &ce) {
		ce = &connectError{http.StatusBadGateway, resultFailed, err.Error()}
	}
	level := slog.LevelInfo
	if ce.result == resultNoTunnel {
		level = slog.LevelDebug // metrics-server tries every edge at every scrape
	}
	e.h.log.Log(e.h.ctx, level, "CONNECT failed", "target", target, "code", ce.code, "err", ce.msg)
	e.h.m.EgressConnects.WithLabelValues(class, ce.result).Inc()
	_ = respond(c, ce.code, ce.msg)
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

func (e *egress) authorize(c net.Conn) error {
	if e.user == "" {
		return nil
	}
	if name := c.(*tls.Conn).ConnectionState().PeerCertificates[0].Subject.CommonName; name != e.user {
		return refused(http.StatusForbidden, "%q may not use this proxy", name)
	}
	return nil
}

// route tells where a CONNECT goes: to is an edge node's name, or an address to dial directly.
func (e *egress) route(target string) (class, to string, err error) {
	host, port, err := net.SplitHostPort(target)
	if err != nil {
		return targetNone, "", refused(http.StatusBadRequest, "bad target: %v", err)
	}
	var n *corev1.Node
	if _, err := netip.ParseAddr(host); err != nil { // a name
		ctx, cancel := context.WithTimeout(e.h.ctx, tunnel.HandshakeTimeout)
		defer cancel()
		if n, err = e.nodes.get(ctx, strings.ToLower(host)); err != nil {
			return targetNone, "", &connectError{http.StatusServiceUnavailable, resultFailed, err.Error()}
		}
	}
	switch {
	case n == nil && e.kubeletsOnly:
		return targetNone, "", refused(http.StatusForbidden, "%s is not a node", host)
	case n == nil:
		return targetDirect, target, nil
	case nodes.IsEdge(n):
		class, to = targetEdge, n.Name
	default:
		class, to = targetDirect, net.JoinHostPort(cmp.Or(internalIP(n), host), port)
	}
	want := cmp.Or(int(n.Status.DaemonEndpoints.KubeletEndpoint.Port), kubeletPort)
	if (class == targetEdge || e.kubeletsOnly) && port != strconv.Itoa(want) {
		return class, "", refused(http.StatusForbidden, "port %s of node %s: only the kubelet's, %d, can be reached", port, n.Name, want)
	}
	return class, to, nil
}

func (e *egress) dialEdge(hd tunnel.Header) (net.Conn, error) {
	c, err := e.h.dialNode(e.h.ctx, hd)
	switch {
	case errors.Is(err, ErrNotConnected):
		return nil, &connectError{http.StatusServiceUnavailable, resultNoTunnel, fmt.Sprintf("edge node %s has no tunnel to 2k8s-hub", hd.Node)}
	case err != nil:
		return nil, fmt.Errorf("edge node %s: %w", hd.Node, err)
	}
	return c, nil
}
