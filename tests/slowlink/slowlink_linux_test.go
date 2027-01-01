// Package slowlink measures API traffic beside bulk transfers in the real tunnel over a slow link (cell has the fields):
//
//	go test ./tests/slowlink -timeout 30m -v -matrix 'kbit=256,1000 rtt=50,300 queue=45000,1000000 load=none,up4' -out /tmp/cells.jsonl
//
// reps=N measures each cell N times. Latencies are logged as median/p99/longest in ms, and f for those that failed.
package slowlink

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	_ "unsafe" // for go:linkname

	"github.com/hashicorp/yamux"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/hub"
	"github.com/2youio/2k8s-edge/internal/kubeapi/upstream"
	"github.com/2youio/2k8s-edge/internal/tunnel"
	"github.com/2youio/2k8s-edge/internal/tunnel/tunneltest"
)

var (
	matrix   = flag.String("matrix", "", "the cells to measure: every combination of these comma-separated fields")
	out      = flag.String("out", "", "file to append each cell's result to, as a line of JSON")
	parallel = flag.Int("cells", 32, "cells at a time")
)

// cell is a link, a load and the settings tried.
type cell struct {
	Kbit  int    // both ways
	RTT   int    // ms
	Queue int    // bytes, each way
	Load  string // none, or the words of startLoad joined by +
	Secs  int    // with fill and tail
	Rep   int
	// Timeout is yamux's for writes and pings, in seconds; 0 for the product's.
	Timeout int
	// NotSent is tcp_notsent_lowat: what a socket takes beyond what TCP has sent. 0 for the system's.
	NotSent int
	// APIRead is SO_RCVBUF of the hub's connections to the apiserver. 0 for the system's.
	APIRead int
	// Limit is what all bulk streams of a direction may send together, in kbit/s. 0 for no limit.
	Limit int
	// Every is how many seconds apart the requests of each probe are, but those of Open. 0 for 1.
	Every int
	// Second has the bulk in a tunnel of its own.
	Second int
}

var loads = regexp.MustCompile("^(none|(up|down|list|olist|stall|slist)[1-9][0-9]*)$")

const cellEnv = "SLOWLINK_CELL"

//go:linkname yamuxConfig github.com/2youio/2k8s-edge/internal/tunnel.yamuxConfig
var yamuxConfig *yamux.Config

// fill is how long the load runs before the probes start, tail how long after the last.
const fill, tail = 10 * time.Second, 15 * time.Second

// port is the hub's.
const port = 10443

// probe collects latencies in ms. One without an answer counts as failed, with how long it waited.
type probe struct {
	mu     sync.Mutex
	MS     []int
	Failed int
	Errs   map[string]int `json:",omitempty"`
	last   time.Time      // the last event of a watch
}

func (p *probe) add(d time.Duration, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.MS = append(p.MS, int(d.Milliseconds()))
	if err != nil {
		p.Failed++
		if p.Errs == nil {
			p.Errs = map[string]int{}
		}
		s := err.Error()
		p.Errs[s[max(0, len(s)-70):]]++
	}
}

func (p *probe) String() string {
	s := slices.Sorted(slices.Values(p.MS))
	if len(s) == 0 {
		return "-"
	}
	at := func(q float64) int { return s[min(int(q*float64(len(s))), len(s)-1)] }
	return fmt.Sprintf("%d/%d/%d f%d", at(.5), at(.99), s[len(s)-1], p.Failed)
}

type result struct {
	Cell               cell
	Lease, Get, Watch  *probe // on the edge's connection to the apiserver
	Open               *probe // a new connection from the core to the kubelet, with one request
	WatchGap           int    // ms, the longest without an event
	Down               []string
	UpKbit, DownKbit   int // of the bulk
	BulkBreaks         int
	BulkErrs           map[string]int
	UpDrops, DownDrops int
	UpQueue, DownQueue int // ms, the longest
	LoadAvg            string
}

func TestMatrix(t *testing.T) {
	if s := os.Getenv(cellEnv); s != "" {
		var c cell
		if err := json.Unmarshal([]byte(s), &c); err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(measure(t, c))
		fmt.Printf("\nRESULT %s\n", b)
		return
	}
	if *matrix == "" {
		t.Skip("no -matrix")
	}
	var f *os.File
	if *out != "" {
		var err error
		if f, err = os.OpenFile(*out, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644); err != nil {
			t.Fatal(err)
		}
		defer f.Close()
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	slots := make(chan struct{}, *parallel)
	for _, c := range cells(t, *matrix) {
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			b, err := child(c)
			mu.Lock()
			defer mu.Unlock()
			var r result
			if err == nil {
				err = json.Unmarshal(b, &r)
			}
			if err != nil {
				t.Errorf("%+v: %v", c, err)
				return
			}
			if f != nil {
				if _, err := f.Write(append(b, '\n')); err != nil {
					t.Error(err)
				}
			}
			t.Logf("%+v\n  lease %v  get %v  watch %v gap %d  open %v\n  bulk %d up %d down kbit/s, %d breaks %v  tunnel down %q  drops %d/%d queue %d/%d ms",
				c, r.Lease, r.Get, r.Watch, r.WatchGap, r.Open, r.UpKbit, r.DownKbit, r.BulkBreaks, r.BulkErrs, r.Down, r.UpDrops, r.DownDrops, r.UpQueue, r.DownQueue)
		})
	}
	wg.Wait()
}

// cells is every combination of the values in spec.
func cells(t *testing.T, spec string) []cell {
	all := []cell{{Secs: 90, Load: "none"}}
	for _, f := range strings.Fields(spec) {
		name, vals, _ := strings.Cut(f, "=")
		var next []cell
		for _, v := range strings.Split(vals, ",") {
			n, err := strconv.Atoi(v)
			if name != "load" && err != nil {
				t.Fatalf("%s: %v", f, err)
			}
			if name == "reps" {
				for i := range n {
					for _, c := range all {
						c.Rep = i
						next = append(next, c)
					}
				}
				continue
			}
			for _, c := range all {
				to, ok := map[string]*int{"kbit": &c.Kbit, "rtt": &c.RTT, "queue": &c.Queue, "secs": &c.Secs,
					"timeout": &c.Timeout, "notsent": &c.NotSent, "second": &c.Second, "apiread": &c.APIRead,
					"limit": &c.Limit, "every": &c.Every}[name]
				switch {
				case ok:
					*to = n
				case name == "load":
					c.Load = v
				default:
					t.Fatalf("unknown field %q", name)
				}
				next = append(next, c)
			}
		}
		all = next
	}
	for _, c := range all {
		if c.Kbit <= 0 || c.Queue < mtu || time.Duration(c.Secs)*time.Second <= fill+tail {
			t.Fatalf("%+v: kbit and queue are needed, and more than %v", c, fill+tail)
		}
		for _, w := range strings.Split(c.Load, "+") {
			if !loads.MatchString(w) {
				t.Fatalf("unknown load %q", w)
			}
		}
	}
	return all
}

// child measures c in new namespaces.
func child(c cell) ([]byte, error) {
	b, err := json.Marshal(c)
	if err != nil {
		return nil, err
	}
	cmd := exec.Command("/proc/self/exe", "-test.run=^TestMatrix$", "-test.timeout=20m")
	cmd.Env = append(os.Environ(), cellEnv+"="+string(b))
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags:  syscall.CLONE_NEWUSER | syscall.CLONE_NEWNET,
		UidMappings: []syscall.SysProcIDMap{{HostID: os.Getuid(), Size: 1}},
		GidMappings: []syscall.SysProcIDMap{{HostID: os.Getgid(), Size: 1}},
		Pdeathsig:   syscall.SIGKILL,
	}
	o, err := cmd.CombinedOutput()
	_, r, ok := bytes.Cut(o, []byte("\nRESULT "))
	if err != nil || !ok {
		return nil, fmt.Errorf("%v: %s", err, o)
	}
	r, _, _ = bytes.Cut(r, []byte("\n"))
	return r, nil
}

// downs records why tunnels ended, and why tries for another failed.
type downs struct {
	slog.Handler
	start time.Time
	mu    sync.Mutex
	list  []string
}

// Enabled overrides the discarding handler's, without which Handle is not called.
func (d *downs) Enabled(context.Context, slog.Level) bool { return true }

func (d *downs) Handle(_ context.Context, r slog.Record) error {
	if r.Message == "tunnel down" {
		r.Attrs(func(a slog.Attr) bool {
			if a.Key == "err" {
				d.mu.Lock()
				d.list = append(d.list, fmt.Sprintf("%.0fs %v", time.Since(d.start).Seconds(), a.Value))
				d.mu.Unlock()
			}
			return true
		})
	}
	return nil
}

// restart has the times count from now on.
func (d *downs) restart(now time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.start = now
}

const kubelet = "https://edge-1:10250"

func measure(t *testing.T, c cell) result {
	if c.Timeout != 0 {
		yamuxConfig.ConnectionWriteTimeout = time.Duration(c.Timeout) * time.Second
	}
	if c.NotSent != 0 {
		if err := os.WriteFile("/proc/sys/net/ipv4/tcp_notsent_lowat", []byte(strconv.Itoa(c.NotSent)), 0); err != nil {
			t.Fatal(err)
		}
	}
	up, down := shape(t, c)
	var upBytes, downBytes atomic.Int64
	s := startServers(t, c, &downBytes)

	r := result{Cell: c, Lease: &probe{}, Get: &probe{}, Watch: &probe{}, Open: &probe{}, BulkErrs: map[string]int{}}
	log := &downs{Handler: slog.DiscardHandler, start: time.Now()}
	tun := s.join(t, "edge-1", log)
	bulkTun, bulkNode := tun, kubelet
	if c.Second != 0 {
		bulkTun, bulkNode = s.join(t, "edge-2", log), "https://edge-2:10250"
	}
	api := &http.Client{Transport: upstream.Transport(tun, s.edgeTLS)}
	warm, cancel := context.WithTimeout(t.Context(), time.Minute)
	if err := request(warm, api, http.MethodGet, s.api+"/small"); err != nil {
		t.Fatal(err)
	}
	cancel()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	start := time.Now()
	log.restart(start)
	end := start.Add(time.Duration(c.Secs) * time.Second)
	var mu sync.Mutex
	broke := func(err error) {
		if ctx.Err() != nil {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		r.BulkBreaks++
		msg := err.Error()
		r.BulkErrs[msg[max(0, len(msg)-70):]]++
	}
	other := &http.Client{Transport: upstream.Transport(bulkTun, s.edgeTLS)}
	startLoad(ctx, c.Load, s, bulkNode, api, other, &downBytes, &upBytes, broke)
	r.Watch.last = start.Add(fill)
	go s.watch(ctx, api, r.Watch, &r.WatchGap, start.Add(fill))

	time.Sleep(fill)
	u0, d0, t0 := upBytes.Load(), downBytes.Load(), time.Now()
	probeCtx, stop := context.WithDeadline(ctx, end)
	defer stop()
	var wg sync.WaitGroup
	every := func(d time.Duration, p *probe, f func() error) {
		wg.Go(func() {
			for next := time.Now(); next.Before(end.Add(-tail)); next = next.Add(d) {
				time.Sleep(time.Until(next))
				wg.Go(func() {
					began := time.Now()
					err := f()
					p.add(time.Since(began), err)
				})
			}
		})
	}
	between := time.Duration(max(c.Every, 1)) * time.Second
	every(between, r.Lease, func() error { return request(probeCtx, api, http.MethodPut, s.api+"/lease") })
	every(between, r.Get, func() error { return request(probeCtx, api, http.MethodGet, s.api+"/small") })
	every(3*time.Second, r.Open, func() error { return request(probeCtx, s.core(true), http.MethodGet, kubelet+"/small") })
	wg.Wait()
	time.Sleep(time.Until(end))
	secs := time.Since(t0).Seconds()
	r.UpKbit = int(float64(upBytes.Load()-u0) * 8 / 1000 / secs)
	r.DownKbit = int(float64(downBytes.Load()-d0) * 8 / 1000 / secs)
	cancel()
	r.Watch.mu.Lock() // kept: its reader may still run
	r.WatchGap = max(r.WatchGap, int(time.Since(r.Watch.last).Milliseconds()))
	mu.Lock()
	log.mu.Lock()
	r.Down = log.list
	up.mu.Lock()
	down.mu.Lock()
	r.UpDrops, r.UpQueue = up.drops, int(up.maxQueue.Milliseconds())
	r.DownDrops, r.DownQueue = down.drops, int(down.maxQueue.Milliseconds())
	b, _ := os.ReadFile("/proc/loadavg")
	r.LoadAvg, _, _ = strings.Cut(string(b), " ")
	return r
}

// startLoad starts the bulk streams that the words of load name, each again when it breaks:
// upN and downN are N connections to the kubelet, as of logs and cp; listN are N lists on the connection
// that the probes use, olistN on another; stallN are N of up, and slistN of list, whose reader stops.
func startLoad(ctx context.Context, load string, s *servers, node string, api, other *http.Client, down, up *atomic.Int64, broke func(error)) {
	for _, w := range strings.Split(load, "+") {
		kind := strings.TrimRight(w, "0123456789")
		n, _ := strconv.Atoi(w[len(kind):])
		for range n {
			go func() {
				for ctx.Err() == nil {
					var err error
					switch kind {
					case "up":
						err = get(ctx, s.core(false), node+"/bulk", up, false)
					case "stall":
						err = get(ctx, s.core(false), node+"/bulk", up, true)
					case "down":
						err = s.post(ctx, node+"/sink")
					case "list":
						err = get(ctx, api, s.api+"/list", down, false)
					case "slist":
						err = get(ctx, api, s.api+"/list", down, true)
					case "olist":
						err = get(ctx, other, s.api+"/list", down, false)
					default:
						panic("unknown load " + w)
					}
					broke(err)
					time.Sleep(time.Second)
				}
			}()
		}
	}
}

// counted counts what is read.
type counted struct {
	io.Reader
	n *atomic.Int64
}

func (c counted) Read(b []byte) (int, error) {
	n, err := c.Reader.Read(b)
	c.n.Add(int64(n))
	return n, err
}

// zeros is an endless body, at most so many kbit/s of all its readers together unless that is 0.
type zeros struct {
	kbit int
	mu   sync.Mutex
	next time.Time
}

func (z *zeros) Read(b []byte) (int, error) {
	if z.kbit != 0 {
		b = b[:min(len(b), 2<<10)]
		z.mu.Lock()
		if now := time.Now(); z.next.Before(now) {
			z.next = now
		}
		at := z.next
		z.next = at.Add(time.Duration(len(b)*8) * time.Second / time.Duration(z.kbit*1000))
		z.mu.Unlock()
		time.Sleep(time.Until(at))
	}
	clear(b)
	return len(b), nil
}

func get(ctx context.Context, c *http.Client, url string, n *atomic.Int64, stall bool) error {
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if stall {
		<-ctx.Done()
		return ctx.Err()
	}
	_, err = io.Copy(io.Discard, counted{resp.Body, n})
	return errors.Join(err, errors.New("bulk ended"))
}

func request(ctx context.Context, c *http.Client, method, url string) error {
	req, _ := http.NewRequestWithContext(ctx, method, url, bytes.NewReader(make([]byte, 600)))
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, err = io.Copy(io.Discard, resp.Body)
	return err
}

// servers are the core's side, and the kubelet.
type servers struct {
	hub              *hub.Hub
	hubCA, clusterCA *tunneltest.CA
	edgeTLS, coreTLS *tls.Config
	proxy            *url.URL
	api, kubelet     string
	up, down         *zeros // the bulk
}

func startServers(t *testing.T, c cell, down *atomic.Int64) *servers {
	s := &servers{hubCA: tunneltest.NewCA(t, "hub"), clusterCA: tunneltest.NewCA(t, "cluster"),
		up: &zeros{kbit: c.Limit}, down: &zeros{kbit: c.Limit}}
	s.edgeTLS = &tls.Config{RootCAs: s.clusterCA.Pool()}
	s.coreTLS = &tls.Config{RootCAs: s.clusterCA.Pool(), Certificates: []tls.Certificate{s.clusterCA.Issue(t, tunneltest.Leaf{CN: "scraper"}).TLS}}
	leaf := tunneltest.Localhost("edge-1")
	leaf.DNS = append(leaf.DNS, "edge-2")
	serving := s.clusterCA.Issue(t, leaf)

	mux := http.NewServeMux()
	small := func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = w.Write(make([]byte, 1000))
	}
	mux.HandleFunc("/small", small)
	mux.HandleFunc("/lease", small)
	mux.HandleFunc("/bulk", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.Copy(w, s.up) })
	mux.HandleFunc("/list", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.Copy(w, s.down) })
	mux.HandleFunc("/sink", func(_ http.ResponseWriter, r *http.Request) { _, _ = io.Copy(io.Discard, counted{r.Body, down}) })
	mux.HandleFunc("/watch", func(w http.ResponseWriter, r *http.Request) {
		for r.Context().Err() == nil {
			_, _ = fmt.Fprintf(w, "%-500d\n", time.Now().UnixNano())
			w.(http.Flusher).Flush()
			time.Sleep(time.Second)
		}
	})
	serve := func(h2 bool) string {
		srv := httptest.NewUnstartedServer(mux)
		srv.EnableHTTP2 = h2
		srv.TLS = &tls.Config{Certificates: []tls.Certificate{serving.TLS}}
		srv.StartTLS()
		return srv.Listener.Addr().String()
	}
	apiserver := serve(true)
	s.api, s.kubelet = "https://"+apiserver, serve(false)

	node := func(name string) *corev1.Node {
		return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{edgev1.LabelEdgeAgent: edgev1.EdgeAgent2k8sEdge}}}
	}
	client := fake.NewClientset(node("edge-1"), node("edge-2"))
	nodes := hub.WatchNodes(t.Context(), client, "core")
	var d net.Dialer
	s.hub = hub.New(hub.Config{
		Name: "core", Auth: &hub.Authenticator{Client: client}, Nodes: nodes, Logger: slog.New(slog.DiscardHandler),
		DialAPIServer: func(ctx context.Context) (net.Conn, error) {
			conn, err := d.DialContext(ctx, "tcp", apiserver)
			if err == nil && c.APIRead != 0 {
				err = conn.(*net.TCPConn).SetReadBuffer(c.APIRead)
			}
			return conn, err
		},
	})
	ln := listen(t, fmt.Sprintf("%s:%d", nearIP, port))
	hubTLS := tunnel.ServerTLS(s.hubCA.Issue(t, tunneltest.Localhost("hub")).Get, s.clusterCA.Pool())
	go func() { _ = http.Serve(tls.NewListener(ln, hubTLS), s.hub) }()
	pln := listen(t, "127.0.0.1:0")
	proxyTLS := tunnel.ServerTLS(serving.Get, s.clusterCA.Pool())
	go func() { _ = s.hub.ServeKubeletProxy(pln, proxyTLS, nodes, "scraper") }()
	s.proxy = &url.URL{Scheme: "https", Host: pln.Addr().String()}
	return s
}

func listen(t *testing.T, addr string) net.Listener {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	return ln
}

// join runs the real tunnel client of a node, over the link.
func (s *servers) join(t *testing.T, node string, log slog.Handler) *tunnel.Client {
	cert := s.clusterCA.Issue(t, tunneltest.NodeLeaf(node)).TLS
	cl := tunnel.NewClient(tunnel.ClientConfig{
		Dial: tunnel.DialOptions{URL: fmt.Sprintf("wss://%s:%d%s", farIP, port, tunnel.Path), TLSConfig: &tls.Config{
			RootCAs: s.hubCA.Pool(), ServerName: "hub",
			GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return &cert, nil },
		}},
		Handlers: map[string]tunnel.StreamHandler{tunnel.TargetKubelet: tunnel.ToLocal(func() (string, error) { return s.kubelet, nil })},
		Logger:   slog.New(log),
	})
	go cl.Run(t.Context())
	tunneltest.EventuallyWithin(t, time.Minute, func() bool { return s.hub.HasTunnel(node) })
	return cl
}

// core is a client on the core of the kubelets, through the hub, with a new connection for each request.
func (s *servers) core(asAPIServer bool) *http.Client {
	tr := &http.Transport{Proxy: http.ProxyURL(s.proxy), TLSClientConfig: s.coreTLS, DisableKeepAlives: true}
	if asAPIServer {
		tr.TLSHandshakeTimeout = 10 * time.Second
	}
	return &http.Client{Transport: tr}
}

func (s *servers) post(ctx context.Context, url string) error {
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, url, io.NopCloser(s.down))
	resp, err := s.core(false).Do(req)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	return errors.New("bulk ended: " + resp.Status)
}

// watch reads events, which carry when they were sent, and watches again when that breaks.
func (s *servers) watch(ctx context.Context, c *http.Client, p *probe, gap *int, from time.Time) {
	for ; ctx.Err() == nil; time.Sleep(time.Second) {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, s.api+"/watch", nil)
		resp, err := c.Do(req)
		if err != nil {
			continue
		}
		b := make([]byte, 501)
		for {
			if _, err := io.ReadFull(resp.Body, b); err != nil {
				break
			}
			now := time.Now()
			if now.Before(from) {
				continue
			}
			ns, _ := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
			p.add(now.Sub(time.Unix(0, ns)), nil)
			p.mu.Lock()
			*gap = max(*gap, int(now.Sub(p.last).Milliseconds()))
			p.last = now
			p.mu.Unlock()
		}
		_ = resp.Body.Close()
	}
}
