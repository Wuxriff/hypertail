package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"tailscale.com/client/local"
	"tailscale.com/ipn"
	"tailscale.com/ipn/ipnstate"
	"tailscale.com/tsnet"
)

const (
	dialTimeout      = 15 * time.Second
	halfCloseTimeout = 60 * time.Second
	probeInterval    = 30 * time.Second
	probeTimeout     = 10 * time.Second
)

// Either one answering proves the tunnel works, so one site's outage is not ours.
var probeURLs = []string{
	"http://cp.cloudflare.com/generate_204",
	"http://www.gstatic.com/generate_204",
}

func main() {
	listen := flag.String("listen", "127.0.0.1:8080", "Local address to listen on for proxy requests")
	exitNode := flag.String("exit-node", "", "Tailscale exit node hostname or IP")
	hostname := flag.String("hostname", "hypertail", "Tailscale hostname for this node")
	stateDir := flag.String("state-dir", "", "Directory to store Tailscale state")
	verbose := flag.Bool("verbose", false, "Enable verbose logging")
	healthListen := flag.String("health-listen", "", "Address to serve the /healthz status endpoint on (empty disables)")
	flag.Parse()

	if *exitNode == "" {
		fmt.Fprintf(os.Stderr, "Usage: hypertail -exit-node <node>\n\n")
		fmt.Fprintf(os.Stderr, "Run a local HTTP proxy that routes traffic through a Tailscale exit node.\n\n")
		fmt.Fprintf(os.Stderr, "Example:\n")
		fmt.Fprintf(os.Stderr, "  hypertail -exit-node us-server\n")
		fmt.Fprintf(os.Stderr, "  curl -x http://127.0.0.1:8080 https://example.com\n\n")
		flag.PrintDefaults()
		os.Exit(1)
	}

	srv := &tsnet.Server{
		Hostname: *hostname,
	}
	if *stateDir != "" {
		srv.Dir = *stateDir
	}
	if !*verbose {
		srv.Logf = func(string, ...any) {}
	}
	defer srv.Close()

	log.Printf("Starting tsnet node %q, exit node %q", *hostname, *exitNode)

	ctx := context.Background()
	if _, err := srv.Up(ctx); err != nil {
		log.Fatalf("tsnet failed to start: %v", err)
	}

	lc, err := srv.LocalClient()
	if err != nil {
		log.Fatalf("failed to get local client: %v", err)
	}

	setCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	if err := setExitNode(setCtx, lc, *exitNode); err != nil {
		log.Fatalf("failed to set exit node: %v", err)
	}
	log.Printf("Exit node set to %q", *exitNode)

	dialer := &exitDialer{
		dial: srv.Dial,
		ips:  srv.TailscaleIPs,
		exitNodeSet: func(ctx context.Context) error {
			st, err := lc.StatusWithoutPeers(ctx)
			if err != nil {
				return fmt.Errorf("Status: %w", err)
			}
			if st.ExitNodeStatus == nil {
				return errNoExitNode
			}
			return nil
		},
	}

	if *healthListen != "" {
		started := time.Now()
		tunnel := &tunnelProbe{}
		go tunnel.run(ctx, &http.Client{
			Timeout:   probeTimeout,
			Transport: &http.Transport{DialContext: dialer.DialContext, DisableKeepAlives: true},
		})
		go func() {
			log.Printf("Health endpoint listening on %s/healthz", *healthListen)
			if err := http.ListenAndServe(*healthListen, healthzHandler(lc.Status, tunnel.lastErr, *exitNode, started)); err != nil {
				log.Fatalf("health server error: %v", err)
			}
		}()
	}

	transport := &http.Transport{
		DialContext:           dialer.DialContext,
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}

	proxy := &forwardProxy{transport: transport, halfCloseTimeout: halfCloseTimeout}

	httpSrv := &http.Server{
		Addr:    *listen,
		Handler: proxy,
	}

	go func() {
		log.Printf("Proxy listening on %s", *listen)
		if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("HTTP server error: %v", err)
		}
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	<-sigCh
	log.Println("Shutting down...")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := httpSrv.Shutdown(shutdownCtx); err != nil {
		log.Printf("HTTP server shutdown: %v", err)
	}
}

func setExitNode(ctx context.Context, lc *local.Client, exitNodeSel string) error {
	prefs, err := lc.GetPrefs(ctx)
	if err != nil {
		return fmt.Errorf("GetPrefs: %w", err)
	}

	// The netmap (and thus the peer list) may not be populated immediately
	// after the node comes up, so poll Status until the exit node selector
	// resolves to a known peer or the context expires.
	np := prefs.Clone()
	np.ClearExitNode()

	var lastErr error
	for {
		st, err := lc.Status(ctx)
		if err != nil {
			lastErr = fmt.Errorf("Status: %w", err)
		} else if err := np.SetExitNodeIP(exitNodeSel, st); err != nil {
			lastErr = fmt.Errorf("SetExitNodeIP(%q): %w", exitNodeSel, err)
		} else {
			lastErr = nil
			break
		}

		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for exit node %q: %w (last error: %v)", exitNodeSel, ctx.Err(), lastErr)
		case <-time.After(500 * time.Millisecond):
		}
	}

	_, err = lc.EditPrefs(ctx, &ipn.MaskedPrefs{
		Prefs:         *np,
		ExitNodeIPSet: true,
		ExitNodeIDSet: true,
	})
	if err != nil {
		return fmt.Errorf("EditPrefs: %w", err)
	}

	return nil
}

var errNoExitNode = errors.New("exit node is not set")

// exitDialer dials through the tailnet and refuses connections that would leave
// from the host's own address: tsnet falls back to the host network when no
// peer routes the destination, e.g. after the exit node is removed.
//
// If the exit node disappears between the exitNodeSet check and the dial, the
// destination still sees a TCP handshake from the host's address before the
// connection is closed. No payload is sent. Closing that window would require
// dialing netstack directly instead of using srv.Dial.
type exitDialer struct {
	dial        func(ctx context.Context, network, addr string) (net.Conn, error)
	ips         func() (ip4, ip6 netip.Addr)
	exitNodeSet func(context.Context) error
}

func (d *exitDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()

	if err := d.exitNodeSet(ctx); err != nil {
		return nil, err
	}
	conn, err := d.dial(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	local, err := netip.ParseAddrPort(conn.LocalAddr().String())
	ip4, ip6 := d.ips()
	if ip := local.Addr().Unmap(); err != nil || (ip != ip4 && ip != ip6) {
		conn.Close()
		return nil, fmt.Errorf("refusing %s: connection bypasses the exit node", addr)
	}
	return conn, nil
}

// tunnelProbe keeps the result of the latest request sent through the exit node.
type tunnelProbe struct {
	mu  sync.Mutex
	err error
}

func (p *tunnelProbe) lastErr() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.err
}

func (p *tunnelProbe) run(ctx context.Context, client *http.Client) {
	for {
		err := probe(ctx, client, probeURLs)
		p.mu.Lock()
		p.err = err
		p.mu.Unlock()

		select {
		case <-ctx.Done():
			return
		case <-time.After(probeInterval):
		}
	}
}

func probe(ctx context.Context, client *http.Client, urls []string) error {
	var errs []error
	for _, u := range urls {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return err
		}
		resp, err := client.Do(req)
		if err == nil {
			resp.Body.Close()
			return nil
		}
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// healthzStatus is the JSON shape served at /healthz.
type healthzStatus struct {
	Status         string `json:"status"`
	BackendState   string `json:"backend_state,omitempty"`
	ExitNode       string `json:"exit_node"`
	ExitNodeOnline *bool  `json:"exit_node_online,omitempty"`
	UptimeSeconds  int64  `json:"uptime_seconds"`
	Error          string `json:"error,omitempty"`
}

// healthzHandler answers 503 only for faults a restart can fix: a backend that is
// not Running, an unbound exit node, or a dead tunnel to an exit node that is
// online. An offline exit node is reported as "degraded" with 200, because
// restarting this container cannot bring it back.
func healthzHandler(status func(context.Context) (*ipnstate.Status, error), tunnelErr func() error, exitNodeSel string, started time.Time) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()

		body := healthzStatus{
			Status:        "ok",
			ExitNode:      exitNodeSel,
			UptimeSeconds: int64(time.Since(started).Seconds()),
		}
		code := http.StatusOK

		st, err := status(ctx)
		switch {
		case err != nil:
			body.Status = "unhealthy"
			body.Error = fmt.Sprintf("Status: %v", err)
			code = http.StatusServiceUnavailable
		default:
			body.BackendState = st.BackendState
			if st.ExitNodeStatus != nil {
				online := st.ExitNodeStatus.Online
				body.ExitNodeOnline = &online
			}
			switch {
			case st.BackendState != ipn.Running.String():
				body.Error = fmt.Sprintf("backend state is %q, want %q", st.BackendState, ipn.Running.String())
			case st.ExitNodeStatus == nil:
				body.Error = errNoExitNode.Error()
			case !st.ExitNodeStatus.Online:
				body.Status = "degraded"
				body.Error = "exit node is offline"
			default:
				if err := tunnelErr(); err != nil {
					body.Error = fmt.Sprintf("tunnel probe: %v", err)
				}
			}
			if body.Error != "" && body.Status != "degraded" {
				body.Status = "unhealthy"
				code = http.StatusServiceUnavailable
			}
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		json.NewEncoder(w).Encode(body)
	})
}

type forwardProxy struct {
	transport *http.Transport
	// halfCloseTimeout is how long a tunnel may stay idle once one side has
	// finished sending.
	halfCloseTimeout time.Duration
}

func (p *forwardProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodConnect {
		p.handleConnect(w, r)
		return
	}
	p.handleHTTP(w, r)
}

func (p *forwardProxy) handleHTTP(w http.ResponseWriter, r *http.Request) {
	r.RequestURI = ""
	removeHopByHopHeaders(r.Header)

	resp, err := p.transport.RoundTrip(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	removeHopByHopHeaders(resp.Header)
	copyHeaders(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)
	rc := http.NewResponseController(w)
	rc.Flush() // the upstream may send headers long before any body
	io.Copy(flushWriter{w, rc}, resp.Body)
}

// flushWriter sends every chunk at once so streamed responses are not held back.
type flushWriter struct {
	w  io.Writer
	rc *http.ResponseController
}

func (f flushWriter) Write(p []byte) (int, error) {
	n, err := f.w.Write(p)
	if err != nil {
		return n, err
	}
	return n, f.rc.Flush()
}

func (p *forwardProxy) handleConnect(w http.ResponseWriter, r *http.Request) {
	targetConn, err := p.transport.DialContext(r.Context(), "tcp", r.Host)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer targetConn.Close()

	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "hijacking not supported", http.StatusInternalServerError)
		return
	}

	clientConn, clientBuf, err := hj.Hijack()
	if err != nil {
		return
	}
	defer clientConn.Close()

	if _, err := clientConn.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n")); err != nil {
		return
	}

	t := &tunnel{idleTimeout: p.halfCloseTimeout}
	done := make(chan struct{})
	// Copy from clientBuf (not clientConn) so any bytes the client pipelined
	// after the CONNECT request are drained from the buffer before reading
	// directly from the socket.
	go func() {
		defer close(done)
		t.pipe(targetConn, clientConn, clientBuf)
	}()
	t.pipe(clientConn, targetConn, targetConn)
	<-done
}

// tunnel relays both directions of a CONNECT. Once one direction has finished,
// the other must keep moving data or it is closed after idleTimeout.
type tunnel struct {
	idleTimeout time.Duration
	halfClosed  atomic.Bool
}

// pipe copies r, which reads from src, into dst. On EOF it closes only dst's
// write side so the other direction can finish; on error it closes both.
func (t *tunnel) pipe(dst, src net.Conn, r io.Reader) {
	_, err := io.Copy(dst, readerFunc(func(p []byte) (int, error) {
		n, err := r.Read(p)
		if t.halfClosed.Load() {
			t.extend(src, dst)
		}
		return n, err
	}))
	if cw, ok := dst.(interface{ CloseWrite() error }); ok && err == nil && cw.CloseWrite() == nil {
		t.halfClosed.Store(true)
		t.extend(dst, src)
		return
	}
	dst.Close()
	src.Close()
}

// extend gives the direction that reads from and writes to another idleTimeout.
func (t *tunnel) extend(from, to net.Conn) {
	deadline := time.Now().Add(t.idleTimeout)
	from.SetReadDeadline(deadline)
	to.SetWriteDeadline(deadline)
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

func copyHeaders(dst, src http.Header) {
	for k, vs := range src {
		for _, v := range vs {
			dst.Add(k, v)
		}
	}
}

var hopByHopHeaders = []string{
	"Connection",
	"Keep-Alive",
	"Proxy-Authenticate",
	"Proxy-Authorization",
	"Te",
	"Trailer",
	"Transfer-Encoding",
	"Upgrade",
}

func removeHopByHopHeaders(h http.Header) {
	for _, hdr := range hopByHopHeaders {
		h.Del(hdr)
	}
}
