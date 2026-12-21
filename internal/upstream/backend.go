package upstream

import (
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"sync/atomic"
	"time"

	"torus-proxy/internal/requestid"
)

type Backend struct {
	URL     string
	Proxy   *httputil.ReverseProxy
	healthy atomic.Bool
}

// IsHealthy returns true if the backend is currently healthy
func (b *Backend) IsHealthy() bool {
	return b.healthy.Load()
}

// SetHealthy updates the health status
func (b *Backend) SetHealthy(val bool) {
	b.healthy.Store(val)
}

// CloseIdleConnections releases idle connections held by the
// backend's transport.
//
// Active requests are not interrupted. The runtime should call
// this method after request processing has completed.
func (b *Backend) CloseIdleConnections() {
	if b == nil || b.Proxy == nil {
		return
	}

	if closer, ok := b.Proxy.Transport.(interface {
		CloseIdleConnections()
	}); ok {
		closer.CloseIdleConnections()
	}
}

// This creates new backend
func NewBackend(targetUrl string, observabilityEnabled bool) (*Backend, error) {
	u, err := url.Parse(targetUrl)
	if err != nil {
		return nil, err
	}

	proxy := httputil.NewSingleHostReverseProxy(u)

	proxy.Director = nil

	// Custom connection pool
	customTransport := &http.Transport{
		DialContext: (&net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		MaxIdleConns:          10000,
		MaxIdleConnsPerHost:   2000,
		IdleConnTimeout:       90 * time.Second,
		DisableKeepAlives:     false,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		ResponseHeaderTimeout: 5 * time.Second,
	}

	proxy.Rewrite = func(pr *httputil.ProxyRequest) {
		pr.Out.URL.Scheme = u.Scheme
		pr.Out.URL.Host = u.Host

		// Direct-peer policy. Never copy the inbound forwarding chain.
		h := pr.Out.Header
		h.Del("Forwarded")
		h.Del("X-Real-IP")
		h.Del("X-Forwarded-For")
		if peer, err := netip.ParseAddrPort(pr.In.RemoteAddr); err == nil {
			h.Set("X-Forwarded-For", peer.Addr().WithZone("").Unmap().String())
		}

		// X-Forwarded-Proto
		if pr.In.TLS != nil {
			h.Set("X-Forwarded-Proto", "https")
		} else {
			h.Set("X-Forwarded-Proto", "http")
		}

		h.Del("X-Forwarded-Host")
		if host := pr.In.Host; host != "" {
			h.Set("X-Forwarded-Host", host)
		}

		h.Set("X-Request-ID", requestid.FromHeader(pr.In.Header))
	}
	proxy.Transport = newInstrumentedTransport(
		customTransport,
		observabilityEnabled,
		targetUrl,
	)

	proxy.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
		// Error text can contain the request target or arbitrary upstream data.
		log.Printf("proxy error: bad gateway (%T)", err)
		http.Error(w, "Bad Gateway", http.StatusBadGateway)
	}

	b := &Backend{
		URL:   targetUrl,
		Proxy: proxy,
	}
	b.SetHealthy(true)
	return b, nil
}
