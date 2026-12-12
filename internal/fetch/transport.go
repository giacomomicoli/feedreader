package fetch

import (
	"net"
	"net/http"
	"time"
)

// Per-phase transport bounds. They are not config constants: config.FetchTimeout
// bounds the whole request; these only make a stalled phase fail early.
const (
	dialTimeout            = 10 * time.Second
	keepAlive              = 30 * time.Second
	tlsHandshakeTimeout    = 10 * time.Second
	responseHeaderTimeout  = 20 * time.Second
	idleConnTimeout        = 90 * time.Second
	maxResponseHeaderBytes = 1 << 20
)

// newTransport returns a dedicated transport derived from
// http.DefaultTransport (keeping ProxyFromEnvironment and HTTP/2), with
// explicit timeouts. Compression stays enabled: the transport sends
// "Accept-Encoding: gzip" itself and decompresses the body transparently.
//
// With denyPrivate, every connection to a non-public address is refused at
// dial time (refusePrivate), and HTTP(S)_PROXY is ignored: through a proxy
// the dial would reach the proxy, never the target, so the check could not
// see where the request goes.
func newTransport(denyPrivate bool) *http.Transport {
	var t *http.Transport
	if dt, ok := http.DefaultTransport.(*http.Transport); ok {
		t = dt.Clone()
	} else {
		t = &http.Transport{Proxy: http.ProxyFromEnvironment, ForceAttemptHTTP2: true}
	}
	d := &net.Dialer{Timeout: dialTimeout, KeepAlive: keepAlive}
	if denyPrivate {
		d.Control = refusePrivate
		t.Proxy = nil
	}
	t.DialContext = d.DialContext
	t.TLSHandshakeTimeout = tlsHandshakeTimeout
	t.ResponseHeaderTimeout = responseHeaderTimeout
	t.IdleConnTimeout = idleConnTimeout
	t.MaxResponseHeaderBytes = maxResponseHeaderBytes
	t.DisableCompression = false
	return t
}
