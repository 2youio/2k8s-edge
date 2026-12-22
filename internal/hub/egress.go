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

// KubeletPort is the kubelet's of a Node that reports none.
const KubeletPort = 10250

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
		e.fail(c, target, err)
		return
	}
	e.carry(c, target, func(code int, reason string) error { return respond(c, code, reason) })
}

// carry connects c with its target. reply tells the client how that went, before any data.
func (e *egress) carry(c net.Conn, target string, reply func(code int, reason string) error) {
	if !e.expendable {
		defer e.h.hold(&e.h.egress)()
	}
	class, to, err := e.route(target)
	if class == targetDirect && !e.kubeletsOnly {
		e.noteOwnKubelet(target)
	}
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
		ce := e.failed(target, class, err)
		_ = reply(ce.code, ce.msg)
		return
	}
	defer remote.Close()
	e.h.m.EgressConnects.WithLabelValues(class, resultOK).Inc()
	open := e.h.m.EgressOpen.WithLabelValues(class)
	open.Inc()
	defer open.Dec()
	if reply(http.StatusOK, "Connection established") != nil {
		return
	}
	if class == targetEdge {
		e.h.spliceToEdge(hd, remote, c)
	} else {
		tunnel.Splice(remote, c, tunnel.Uncounted{}, tunnel.Uncounted{})
	}
}

// noteOwnKubelet remembers how the apiserver dialled this node's kubelet, if target is that.
func (e *egress) noteOwnKubelet(target string) {
	n := e.nodes.lookup(e.h.cfg.Name) // nil too before the first list, which this does not wait for
	host, port, _ := net.SplitHostPort(target)
	if n == nil || port != strconv.Itoa(portOf(n)) {
		return
	}
	if (strings.EqualFold(host, n.Name) || host == internalIP(n)) && host != e.h.OwnKubeletDialled() {
		e.h.ownKubelet.Store(&host)
	}
}

// OwnKubeletDialled returns the host, a name or an address, by which a client of ServeEgress
// last dialled the kubelet of this hub's node, "" if none did.
func (h *Hub) OwnKubeletDialled() string {
	if p := h.ownKubelet.Load(); p != nil {
		return *p
	}
	return ""
}

// fail answers a CONNECT that failed, if one came.
func (e *egress) fail(c net.Conn, target string, err error) {
	if errors.Is(err, errNoRequest) {
		if !errors.Is(err, io.EOF) {
			e.h.log.Info("no CONNECT request", "remote", c.RemoteAddr(), "err", err)
		}
		return
	}
	ce := e.failed(target, targetNone, err)
	_ = respond(c, ce.code, ce.msg)
}

// failed logs and counts a stream that did not come about.
func (e *egress) failed(target, class string, err error) *connectError {
	var ce *connectError
	if !errors.As(err, &ce) {
		ce = &connectError{http.StatusBadGateway, resultFailed, err.Error()}
	}
	level := slog.LevelInfo
	if ce.result == resultNoTunnel {
		level = slog.LevelDebug // metrics-server tries every edge at every scrape
	}
	e.h.log.Log(e.h.ctx, level, "target not reached", "target", target, "code", ce.code, "err", ce.msg)
	e.h.m.EgressConnects.WithLabelValues(class, ce.result).Inc()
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
	ctx, cancel := context.WithTimeout(e.h.ctx, tunnel.HandshakeTimeout)
	defer cancel()
	var n *corev1.Node
	ip, perr := netip.ParseAddr(host)
	switch {
	case perr != nil:
		n, err = e.nodes.get(ctx, strings.ToLower(host))
	case e.nodes.virtual.Contains(ip):
		if n, err = e.nodes.byVirtual(ctx, ip); err == nil && n == nil {
			return targetNone, "", refused(http.StatusNotFound, "no node has the virtual address %s", ip)
		}
	}
	if err != nil {
		return targetNone, "", &connectError{http.StatusServiceUnavailable, resultFailed, err.Error()}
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
	want := portOf(n)
	if (class == targetEdge || e.kubeletsOnly) && port != strconv.Itoa(want) {
		return class, "", refused(http.StatusForbidden, "port %s of node %s: only the kubelet's, %d, can be reached", port, n.Name, want)
	}
	return class, to, nil
}

func portOf(n *corev1.Node) int {
	return cmp.Or(int(n.Status.DaemonEndpoints.KubeletEndpoint.Port), KubeletPort)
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
