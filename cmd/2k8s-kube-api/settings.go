package main

import (
	"context"
	"crypto/x509"
	"fmt"
	"net/http"
	"net/url"

	certutil "k8s.io/client-go/util/cert"

	"github.com/2youio/2k8s-edge/internal/agent"
	"github.com/2youio/2k8s-edge/internal/kubeapi/cache"
	"github.com/2youio/2k8s-edge/internal/tunnel"
)

// trial checks new settings beside what this process works with. It opens no tunnel: a hub closes a
// node's first one for the second, and with it each exec and watch.
type trial struct {
	tunnel    *tunnelFlags
	apiserver *apiserverFlags
	client    *tunnel.Client // the tunnel of now
	kubelet   certLoader
}

func (t trial) run(ctx context.Context, s agent.Settings) error {
	if s.ClientCA != nil {
		if err := t.clientCA(s.ClientCA); err != nil {
			return fmt.Errorf("the kubelet's certificate with the CA of clients: %w", err)
		}
	}
	if s.HubURL != "" || s.HubCA != nil {
		if err := t.hub(ctx, s); err != nil {
			return err
		}
	}
	if s.ClusterCA != nil {
		if err := t.clusterCA(ctx, s.ClusterCA); err != nil {
			return fmt.Errorf("the apiserver with the CA of the cluster: %w", err)
		}
	}
	return nil
}

// hub sends the request for a tunnel without the upgrade: a hub that would take it asks for that.
func (t trial) hub(ctx context.Context, s agent.Settings) error {
	f := *t.tunnel
	if s.HubURL != "" {
		f.hubURL = s.HubURL
	}
	with := ""
	if s.HubCA != nil {
		with = " with the CA of the hubs"
	}
	failed := func(err error) error { return fmt.Errorf("no hub at %s%s: %w", f.hubURL, with, err) }
	cfg, err := f.config()
	if err != nil {
		return err
	}
	if s.HubCA != nil {
		if cfg.Dial.TLSConfig.RootCAs, err = certutil.NewPoolFromBytes(s.HubCA); err != nil {
			return failed(err)
		}
	}
	u, err := url.Parse(f.hubURL)
	if err != nil {
		return failed(err)
	}
	u.Scheme = "https"
	code, err := get(ctx, u, &http.Transport{TLSClientConfig: cfg.Dial.TLSConfig, Proxy: cfg.Dial.Proxy, DisableKeepAlives: true})
	if err == nil && code != http.StatusUpgradeRequired {
		err = fmt.Errorf("it answers %d %s to this node", code, http.StatusText(code))
	}
	if err != nil {
		return failed(err)
	}
	return nil
}

func (t trial) clusterCA(ctx context.Context, ca []byte) error {
	pool, err := certutil.NewPoolFromBytes(ca)
	if err != nil {
		return err
	}
	tr := t.apiserver.transportWith(t.client, pool)
	defer tr.CloseIdleConnections()
	u := t.apiserver.url()
	u.Path = "/version"
	_, err = get(ctx, u, cache.KubeletTransport(t.kubelet, tr))
	return err
}

// clientCA checks that this process would still know the kubelet.
func (t trial) clientCA(ca []byte) error {
	pool, err := certutil.NewPoolFromBytes(ca)
	if err != nil {
		return err
	}
	cert, err := t.kubelet()
	if err != nil {
		return err
	}
	between := x509.NewCertPool()
	for _, der := range cert.Certificate[1:] {
		if c, err := x509.ParseCertificate(der); err == nil {
			between.AddCert(c)
		}
	}
	_, err = cert.Leaf.Verify(x509.VerifyOptions{Roots: pool, Intermediates: between, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}})
	return agent.Steady(err)
}

// get returns the status of the answer.
func get(ctx context.Context, u *url.URL, tr http.RoundTripper) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, agentRequestTimeout)
	defer cancel()
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return 0, err
	}
	resp, err := tr.RoundTrip(r)
	if err != nil {
		return 0, agent.Steady(err)
	}
	return resp.StatusCode, resp.Body.Close()
}
