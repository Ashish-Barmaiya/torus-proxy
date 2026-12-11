package runtime

import (
	"net"
	"net/http"
	"time"
)

// newHealthTransport constructs a dedicated HTTP transport
// for a runtime generation's health-check client.
//
// Each runtime owns its transport and connection pool.
// The transport must not be shared across runtime generations.
func newHealthTransport() *http.Transport {
	return &http.Transport{
		Proxy: http.ProxyFromEnvironment,

		DialContext: (&net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,

		ForceAttemptHTTP2: true,

		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   http.DefaultMaxIdleConnsPerHost,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
}
