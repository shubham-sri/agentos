// Package gateway is what an agent can talk to: the AgentOS API and the egress
// proxy. Connections arrive on that agent's own pipe, so its identity is certain;
// nothing in a request can change it.
package gateway

import (
	"context"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"syscall"
	"time"

	"github.com/shubham-sri/agentos/internal/config"
	"github.com/shubham-sri/agentos/internal/pipe"
)

// Logf records what an agent tried to reach.
type Logf func(format string, args ...any)

// Server wraps a handler with limits suited to untrusted clients.
func Server(h http.Handler) *http.Server {
	return &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second, MaxHeaderBytes: 32 << 10,
		ErrorLog: log.New(io.Discard, "", 0)}
}

var errPrivate = errors.New("address is not on the public internet")

// Ranges that Go's own checks treat as ordinary addresses. Some v6 ranges can
// carry a private v4 address inside them.
var notPublic = func() (out []netip.Prefix) {
	for _, s := range []string{"0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "192.0.2.0/24", "192.88.99.0/24",
		"198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4",
		"::/96", "64:ff9b::/96", "64:ff9b:1::/48", "100::/64", "2001::/23", "2001:db8::/32", "2002::/16", "fec0::/10"} {
		out = append(out, netip.MustParsePrefix(s))
	}
	return
}()

func isPublic(ip netip.Addr) bool {
	ip = ip.Unmap().WithZone("")
	if !ip.IsGlobalUnicast() || ip.IsPrivate() {
		return false
	}
	for _, p := range notPublic {
		if p.Contains(ip) {
			return false
		}
	}
	return true
}

// publicOnly runs after DNS, on the exact address about to be dialled, so a name
// cannot pass the check and then resolve to somewhere else.
func publicOnly(_, address string, _ syscall.RawConn) error {
	ap, err := netip.ParseAddrPort(address)
	if err != nil {
		return err
	}
	if !isPublic(ap.Addr()) {
		return errPrivate
	}
	return nil
}

type proxy struct {
	access    config.Access
	api       http.Handler
	logf      Logf
	denied    func(addr string)
	rules     *Rules // nil: whoever connects is not an agent
	dial      func(ctx context.Context, network, addr string) (net.Conn, error)
	transport *http.Transport
}

// Proxy is the agent's only way out. Policy is checked by name, then by address.
// It also answers for the API, because some clients send even local calls to a proxy.
// denied is told each place that was refused. rules decide on places that are new after
// the agent read text from outside, and mark it before it gets any.
func Proxy(access config.Access, api http.Handler, logf Logf, denied func(addr string), rules *Rules) http.Handler {
	d := &net.Dialer{Timeout: 10 * time.Second, Control: publicOnly}
	p := newProxy(access, api, logf, d.DialContext)
	p.denied, p.rules = denied, rules
	return p
}

func newProxy(access config.Access, api http.Handler, logf Logf, dial func(context.Context, string, string) (net.Conn, error)) *proxy {
	return &proxy{access, api, logf, func(string) {}, nil, dial, &http.Transport{
		Proxy: nil, DialContext: dial, DisableCompression: true,
		MaxIdleConns: 16, IdleConnTimeout: 30 * time.Second, ResponseHeaderTimeout: 5 * time.Minute,
	}}
}

func (p *proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	defaultPort := 80
	if r.Method == http.MethodConnect {
		defaultPort = 443
	} else if r.URL.Scheme != "http" || r.URL.Host == "" {
		http.Error(w, "this is a proxy; send an absolute http:// URL or use CONNECT", http.StatusBadRequest)
		return
	}
	host, port := config.NormalizeHost(r.URL.Hostname()), defaultPort
	if s := r.URL.Port(); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 1 || n > 65535 {
			http.Error(w, "bad port", http.StatusBadRequest)
			return
		}
		port = n
	}
	if host == "" {
		http.Error(w, "missing host", http.StatusBadRequest)
		return
	}
	if port == pipe.APIPort && (host == "127.0.0.1" || host == "localhost") && r.Method != http.MethodConnect {
		p.api.ServeHTTP(w, r)
		return
	}
	addr := net.JoinHostPort(host, strconv.Itoa(port))
	if !p.access.Allows(host, port) {
		p.deny(w, addr, "not in this agent's access settings")
		return
	}
	switch answer, err := p.rules.host(r.Context(), addr); {
	case err != nil:
		p.logf("blocked connection to %s: %v", addr, err)
		http.Error(w, "blocked", http.StatusForbidden)
		return
	case answer == hostWaits:
		http.Error(w, "this is a new host after outside content, so it waits for the human's approval; try again later", http.StatusForbidden)
		return
	case answer == hostRefused:
		p.deny(w, addr, "a new place, after the agent may have read text from outside")
		return
	}
	if r.Method == http.MethodConnect {
		p.connect(w, r, addr)
	} else {
		p.forward(w, r, addr)
	}
}

func (p *proxy) deny(w http.ResponseWriter, addr, why string) {
	p.logf("blocked connection to %s: %s", addr, why)
	p.denied(addr)
	http.Error(w, "blocked by sandbox policy", http.StatusForbidden)
}

func (p *proxy) fail(w http.ResponseWriter, addr string, err error) {
	if errors.Is(err, errPrivate) {
		p.deny(w, addr, errPrivate.Error())
		return
	}
	http.Error(w, "could not connect", http.StatusBadGateway)
}

// mark comes before the first byte from outside. If it fails, nothing is handed over.
func (p *proxy) mark(w http.ResponseWriter, addr string) bool {
	who := ""
	if p.rules != nil && p.rules.forCode {
		who = "code it ran "
	}
	if err := p.rules.Mark(who + "connected to " + addr); err != nil {
		p.logf("ended a connection to %s: %v", addr, err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return false
	}
	return true
}

func (p *proxy) connect(w http.ResponseWriter, r *http.Request, addr string) {
	up, err := p.dial(r.Context(), "tcp", addr)
	if err != nil {
		p.fail(w, addr, err)
		return
	}
	defer up.Close()
	if !p.mark(w, addr) {
		return
	}
	down, buf, err := http.NewResponseController(w).Hijack()
	if err != nil {
		return
	}
	defer down.Close()
	p.logf("connected to %s", addr)
	if _, err := io.WriteString(down, "HTTP/1.1 200 Connection established\r\n\r\n"); err != nil {
		return
	}
	// The client may already have sent its first bytes.
	if n := buf.Reader.Buffered(); n > 0 {
		early, _ := buf.Reader.Peek(n)
		if _, err := up.Write(early); err != nil {
			return
		}
	}
	pipe.Splice(down, up)
}

var hopHeaders = []string{"Connection", "Proxy-Connection", "Keep-Alive", "Proxy-Authenticate",
	"Proxy-Authorization", "Te", "Trailer", "Transfer-Encoding", "Upgrade"}

func (p *proxy) forward(w http.ResponseWriter, r *http.Request, addr string) {
	out := r.Clone(r.Context())
	out.RequestURI = ""
	out.Host = r.URL.Host // the Host header must name the destination that was checked
	for _, h := range hopHeaders {
		out.Header.Del(h)
	}
	resp, err := p.transport.RoundTrip(out)
	if err != nil {
		p.fail(w, addr, err)
		return
	}
	defer resp.Body.Close()
	if !p.mark(w, addr) {
		return
	}
	p.logf("connected to %s", addr)
	for _, h := range hopHeaders {
		resp.Header.Del(h)
	}
	for k, v := range resp.Header {
		w.Header()[k] = v
	}
	w.WriteHeader(resp.StatusCode)
	rc, chunk := http.NewResponseController(w), make([]byte, 32<<10)
	for {
		n, err := resp.Body.Read(chunk)
		if n > 0 {
			if _, werr := w.Write(chunk[:n]); werr != nil {
				return
			}
			rc.Flush()
		}
		if err != nil {
			return
		}
	}
}
