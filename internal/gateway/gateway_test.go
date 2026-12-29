package gateway

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"testing"

	"github.com/shubham-sri/agentos/internal/config"
)

func TestIsPublic(t *testing.T) {
	for ip, want := range map[string]bool{
		"1.1.1.1": true, "2606:4700:4700::1111": true, "::ffff:1.1.1.1": true,
		"127.0.0.1": false, "10.1.2.3": false, "172.16.0.1": false, "192.168.127.254": false,
		"169.254.169.254": false, "100.100.100.200": false, "0.0.0.0": false, "224.0.0.1": false, "255.255.255.255": false,
		"::1": false, "::": false, "fe80::1": false, "fd00::1": false, "ff02::1": false,
		"::ffff:127.0.0.1": false, "::ffff:169.254.169.254": false, "::127.0.0.1": false,
		"64:ff9b::7f00:1": false, "2002:7f00:1::": false, "2001::1": false,
	} {
		if got := isPublic(netip.MustParseAddr(ip)); got != want {
			t.Errorf("%s = %v, want %v", ip, got, want)
		}
	}
}

func allow(hosts ...string) config.Access {
	a := config.Access{Network: "allowlist"}
	for _, h := range hosts {
		a.AllowHosts = append(a.AllowHosts, config.HostRule{Host: h})
	}
	return a
}

// testProxy sends every permitted connection to target, whatever its name.
func testProxy(t *testing.T, a config.Access, target string) *url.URL {
	dial := func(ctx context.Context, n, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, n, target)
	}
	s := httptest.NewServer(newProxy(a, nil, t.Logf, dial))
	t.Cleanup(s.Close)
	u, _ := url.Parse(s.URL)
	return u
}

func TestProxyForwardsAndHidesProxyHeaders(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "%s|%s|%s", r.Host, r.URL.Path, r.Header.Get("Proxy-Authorization"))
	}))
	defer up.Close()
	p := testProxy(t, allow("ok.test"), up.Listener.Addr().String())
	c := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(p)}}
	raw, err := net.Dial("tcp", p.Host)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	// A Host header that disagrees with the checked URL must not reach upstream.
	fmt.Fprint(raw, "GET http://ok.test/path HTTP/1.1\r\nHost: other.test\r\nProxy-Authorization: secret\r\n\r\n")
	res, err := http.ReadResponse(bufio.NewReader(raw), nil)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	if string(body) != "ok.test|/path|" {
		t.Fatalf("got %q", body)
	}
	res, err = c.Get("http://bad.test/")
	if err != nil || res.StatusCode != http.StatusForbidden {
		t.Fatalf("bad host: %v %v", res, err)
	}
}

func TestConnectTunnelsBothWays(t *testing.T) {
	l, _ := net.Listen("tcp", "127.0.0.1:0")
	defer l.Close()
	go func() {
		c, err := l.Accept()
		if err != nil {
			return
		}
		data, _ := io.ReadAll(c) // needs our half-close to finish
		fmt.Fprintf(c, "got %d", len(data))
		c.Close()
	}()
	p := testProxy(t, allow("ok.test"), l.Addr().String())
	c, err := net.Dial("tcp", p.Host)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	// First bytes sent together with the CONNECT must not be lost.
	fmt.Fprintf(c, "CONNECT ok.test:443 HTTP/1.1\r\nHost: ok.test\r\n\r\nearly")
	br := bufio.NewReader(c)
	if line, _ := br.ReadString('\n'); !strings.Contains(line, "200") {
		t.Fatal(line)
	}
	br.ReadString('\n')
	c.Write(make([]byte, 100_000))
	c.(*net.TCPConn).CloseWrite()
	rest, _ := io.ReadAll(br)
	if string(rest) != "got 100005" {
		t.Fatalf("got %q", rest)
	}
}

// With the real dialer, an allowed name that points at this machine is refused.
func TestAllowedNameCannotReachLocalAddress(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("reached the host") }))
	defer up.Close()
	_, port, _ := net.SplitHostPort(up.Listener.Addr().String())
	s := httptest.NewServer(Proxy(config.Access{Network: "open"}, http.NotFoundHandler(), t.Logf, func(string) {}, nil))
	defer s.Close()
	pu, _ := url.Parse(s.URL)
	c := &http.Client{Transport: &http.Transport{Proxy: func(*http.Request) (*url.URL, error) { return pu, nil }}}
	for _, h := range []string{"localhost", "127.0.0.1", "[::1]", "[::ffff:127.0.0.1]", "0.0.0.0"} {
		res, err := c.Get("http://" + h + ":" + port)
		if err != nil {
			t.Fatal(err)
		}
		if res.StatusCode != http.StatusForbidden {
			t.Errorf("%s: %s", h, res.Status)
		}
	}
}
