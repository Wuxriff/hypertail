package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"testing"
	"time"
)

func TestRemoveHopByHopHeaders(t *testing.T) {
	h := http.Header{}
	h.Set("Connection", "keep-alive")
	h.Set("Keep-Alive", "timeout=5")
	h.Set("Proxy-Authorization", "Basic xxx")
	h.Set("Transfer-Encoding", "chunked")
	h.Set("Content-Type", "text/plain")
	h.Set("X-Custom", "value")

	removeHopByHopHeaders(h)

	for _, hop := range hopByHopHeaders {
		if got := h.Get(hop); got != "" {
			t.Errorf("hop-by-hop header %q was not removed, got %q", hop, got)
		}
	}
	if got := h.Get("Content-Type"); got != "text/plain" {
		t.Errorf("Content-Type = %q, want text/plain", got)
	}
	if got := h.Get("X-Custom"); got != "value" {
		t.Errorf("X-Custom = %q, want value", got)
	}
}

func TestCopyHeaders(t *testing.T) {
	src := http.Header{}
	src.Add("X-Multi", "a")
	src.Add("X-Multi", "b")
	src.Set("X-Single", "one")

	dst := http.Header{}
	copyHeaders(dst, src)

	if got := dst.Values("X-Multi"); len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Errorf("X-Multi = %v, want [a b]", got)
	}
	if got := dst.Get("X-Single"); got != "one" {
		t.Errorf("X-Single = %q, want one", got)
	}
}

// TestHandleHTTP exercises plain HTTP proxying end to end: a client configured
// to use the proxy reaches a backend through it, and hop-by-hop headers are
// stripped while end-to-end headers and the body pass through.
func TestHandleHTTP(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The proxy must strip this on the way in.
		if got := r.Header.Get("Proxy-Authorization"); got != "" {
			t.Errorf("backend received Proxy-Authorization = %q, want it stripped", got)
		}
		w.Header().Set("X-Backend", "hit")
		w.Header().Set("Connection", "close") // proxy must strip on the way out
		fmt.Fprint(w, "hello from backend")
	}))
	defer backend.Close()

	proxy := &forwardProxy{transport: http.DefaultTransport.(*http.Transport).Clone()}
	proxySrv := httptest.NewServer(proxy)
	defer proxySrv.Close()

	proxyURL, _ := url.Parse(proxySrv.URL)
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}}

	req, _ := http.NewRequest(http.MethodGet, backend.URL, nil)
	req.Header.Set("Proxy-Authorization", "Basic secret")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("request through proxy failed: %v", err)
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(resp.Body)
	if string(body) != "hello from backend" {
		t.Errorf("body = %q, want %q", body, "hello from backend")
	}
	if got := resp.Header.Get("X-Backend"); got != "hit" {
		t.Errorf("X-Backend = %q, want hit", got)
	}
	if got := resp.Header.Get("Connection"); got != "" {
		t.Errorf("Connection header = %q, want it stripped", got)
	}
}

// TestHandleConnect exercises the CONNECT tunnel end to end against a TCP echo
// server, including bytes the client pipelines immediately after the CONNECT
// request line (the buffered-reader drain path).
func TestHandleConnect(t *testing.T) {
	echoLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen echo: %v", err)
	}
	defer echoLn.Close()
	go func() {
		for {
			c, err := echoLn.Accept()
			if err != nil {
				return
			}
			go func() { io.Copy(c, c); c.Close() }()
		}
	}()

	proxy := &forwardProxy{transport: http.DefaultTransport.(*http.Transport).Clone()}
	proxySrv := httptest.NewServer(proxy)
	defer proxySrv.Close()

	proxyAddr := proxySrv.Listener.Addr().String()
	echoAddr := echoLn.Addr().String()

	conn, err := net.Dial("tcp", proxyAddr)
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	defer conn.Close()

	// Send the CONNECT request and pipeline the payload in the same write so
	// the proxy must drain the buffered bytes left over after the request.
	if _, err := fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\nping", echoAddr, echoAddr); err != nil {
		t.Fatalf("write CONNECT: %v", err)
	}

	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil {
		t.Fatalf("read CONNECT response: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT status = %d, want 200", resp.StatusCode)
	}

	// The pipelined "ping" should come back echoed.
	buf := make([]byte, 4)
	if _, err := io.ReadFull(br, buf); err != nil {
		t.Fatalf("read echoed pipelined bytes: %v", err)
	}
	if string(buf) != "ping" {
		t.Errorf("pipelined echo = %q, want ping", buf)
	}

	// And the tunnel should keep working for subsequent writes.
	if _, err := conn.Write([]byte("pong")); err != nil {
		t.Fatalf("write to tunnel: %v", err)
	}
	if _, err := io.ReadFull(br, buf); err != nil {
		t.Fatalf("read echoed bytes: %v", err)
	}
	if string(buf) != "pong" {
		t.Errorf("tunnel echo = %q, want pong", buf)
	}
}

func TestExitDialerFailsClosed(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	nodeSet := func(context.Context) error { return nil }
	tests := []struct {
		name        string
		nodeIP      string
		exitNodeSet func(context.Context) error
		wantDial    bool
		wantErr     bool
	}{
		{"through the tailnet", "127.0.0.1", nodeSet, true, false},
		{"from the host address", "100.64.0.1", nodeSet, true, true},
		{"exit node gone", "127.0.0.1", func(context.Context) error { return errNoExitNode }, false, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var dialed net.Conn
			d := &exitDialer{
				dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
					c, err := (&net.Dialer{}).DialContext(ctx, network, addr)
					dialed = c
					return c, err
				},
				ips:         func() (netip.Addr, netip.Addr) { return netip.MustParseAddr(tt.nodeIP), netip.Addr{} },
				exitNodeSet: tt.exitNodeSet,
			}
			conn, err := d.DialContext(context.Background(), "tcp", ln.Addr().String())
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if (dialed != nil) != tt.wantDial {
				t.Fatalf("dialed = %v, want %v", dialed != nil, tt.wantDial)
			}
			if err == nil {
				conn.Close()
			} else if dialed != nil {
				if _, err := dialed.Write([]byte("x")); !errors.Is(err, net.ErrClosed) {
					t.Errorf("bypassing connection left open: %v", err)
				}
			}
		})
	}
}

func newDirectProxy(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(&forwardProxy{
		transport:        &http.Transport{DialContext: (&net.Dialer{}).DialContext},
		halfCloseTimeout: 500 * time.Millisecond,
	})
	t.Cleanup(srv.Close)
	return srv
}

func TestConnectHalfClose(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		req, _ := io.ReadAll(c)
		c.Write(append([]byte("got "), req...))
	}()

	conn, err := net.Dial("tcp", newDirectProxy(t).Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: x\r\n\r\n", ln.Addr())
	br := bufio.NewReader(conn)
	if _, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect}); err != nil {
		t.Fatal(err)
	}
	conn.Write([]byte("req"))
	conn.(*net.TCPConn).CloseWrite()

	got, err := io.ReadAll(br)
	if err != nil || string(got) != "got req" {
		t.Fatalf("reply = %q, err = %v, want %q", got, err, "got req")
	}
}

func TestHTTPStreamsImmediately(t *testing.T) {
	release := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, "first")
		w.(http.Flusher).Flush()
		<-release
	}))
	defer up.Close()
	defer close(release)

	proxyURL, err := url.Parse(newDirectProxy(t).URL)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{Proxy: func(*http.Request) (*url.URL, error) { return proxyURL, nil }}}
	resp, err := client.Get(up.URL)
	if err != nil {
		t.Fatalf("response held back until the upstream finished: %v", err)
	}
	defer resp.Body.Close()
	buf := make([]byte, 5)
	if _, err := io.ReadFull(resp.Body, buf); err != nil || string(buf) != "first" {
		t.Fatalf("first chunk = %q, err = %v", buf, err)
	}
}

// halfClosedTunnel opens a tunnel to a target running serve and closes the
// client's sending side.
func halfClosedTunnel(t *testing.T, serve func(net.Conn)) *bufio.Reader {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		io.Copy(io.Discard, c)
		serve(c)
	}()

	conn, err := net.Dial("tcp", newDirectProxy(t).Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: x\r\n\r\n", ln.Addr())
	br := bufio.NewReader(conn)
	if _, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect}); err != nil {
		t.Fatal(err)
	}
	conn.(*net.TCPConn).CloseWrite()
	return br
}

func TestHalfClosedTunnelIsClosedWhenIdle(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	br := halfClosedTunnel(t, func(net.Conn) { <-release })

	_, err := br.ReadByte()
	var ne net.Error
	if err == nil || (errors.As(err, &ne) && ne.Timeout()) {
		t.Fatalf("err = %v, want the proxy to close the idle tunnel", err)
	}
}

func TestHalfClosedTunnelStaysOpenWhileActive(t *testing.T) {
	br := halfClosedTunnel(t, func(c net.Conn) {
		for range 10 {
			time.Sleep(100 * time.Millisecond)
			c.Write([]byte("x"))
		}
	})

	got, err := io.ReadAll(br)
	if err != nil || len(got) != 10 {
		t.Fatalf("got %d bytes, err = %v, want 10 bytes sent over longer than the idle timeout", len(got), err)
	}
}

func TestHTTPSendsHeadersBeforeBody(t *testing.T) {
	release := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		<-release
	}))
	defer up.Close()
	defer close(release)

	proxyURL, err := url.Parse(newDirectProxy(t).URL)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{Proxy: func(*http.Request) (*url.URL, error) { return proxyURL, nil }}}
	resp, err := client.Get(up.URL)
	if err != nil {
		t.Fatalf("headers held back until the first body byte: %v", err)
	}
	resp.Body.Close()
}
