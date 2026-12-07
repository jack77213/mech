// Command mech-wt is the game's public face: the page over HTTPS, the wire over
// WebTransport.
//
// The browser opens one WebTransport session (HTTP/3 over UDP) to this process;
// the process opens one WebSocket to the C# server on loopback and serves the
// compiled client from files embedded at build time. One port carries both, TCP
// for the page and UDP for the session the page opens back to the same origin:
//
//	./mech-wt --listen :6802 --upstream ws://127.0.0.1:8010/ws \
//	          --cert /etc/mech-wt/fullchain.pem --key /etc/mech-wt/privkey.pem
//
// How the frames travel between the two sides is `proxy.go`; the handbook is
// docs/dev/webtransport.md.
package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"embed"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"
	"github.com/quic-go/webtransport-go"
)

// The client, as `./go.sh build` copied it in. `all:` is what makes the
// placeholder (`static/.keep`, the one file a fresh checkout carries) count,
// so the module builds before the client does; a binary without the page
// refuses to start (`main`).
//
//go:embed all:static
var static embed.FS

// std writes in the server's own shape, `2026-01-01 12:00:00,123 INFO mech.wt: ...`
// (`Net/Server.cs::LineLoggerProvider`), so a `tail -f` over the two processes
// reads as one log.
var std = log.New(os.Stdout, "", 0)

func info(format string, a ...any) {
	std.Output(2, time.Now().Format("2006-01-02 15:04:05,000")+" INFO mech.wt: "+fmt.Sprintf(format, a...))
}

func fatalf(format string, a ...any) {
	std.Output(2, time.Now().Format("2006-01-02 15:04:05,000")+" ERROR mech.wt: "+fmt.Sprintf(format, a...))
	os.Exit(1)
}

// shaped is a log.Logger's output in the server's shape. The standard library
// reports on it what a client did to a TLS handshake it then walked away from.
type shaped struct{ level string }

func (s shaped) Write(p []byte) (int, error) {
	std.Output(2, time.Now().Format("2006-01-02 15:04:05,000")+" "+s.level+" mech.wt: "+
		string(bytes.TrimRight(p, "\n")))
	return len(p), nil
}

func main() {
	addr := flag.String("listen", ":6802", "TCP and UDP listen address")
	upstream := flag.String("upstream", "ws://127.0.0.1:8010/ws", "the game server's websocket")
	certFile := flag.String("cert", "", "TLS certificate chain, PEM")
	keyFile := flag.String("key", "", "the certificate's private key, PEM")
	flag.Parse()

	up, err := url.Parse(*upstream)
	if err != nil || (up.Scheme != "ws" && up.Scheme != "wss") {
		fatalf("unknown upstream %q: it is a ws:// or wss:// URL", *upstream)
	}
	if *certFile == "" || *keyFile == "" {
		fatalf("--cert and --key name the certificate both listeners present")
	}
	site, err := fs.Sub(static, "static")
	if err != nil {
		fatalf("%v", err)
	}
	if _, err := fs.Stat(site, "index.html"); err != nil {
		fatalf("no client is embedded in this binary: build the client first (./dev.sh build), then the proxy (./go.sh build)")
	}
	pair, err := newCerts(*certFile, *keyFile)
	if err != nil {
		fatalf("certificate: %v", err)
	}
	tcpLn, udpLn, err := listen(*addr)
	if err != nil {
		fatalf("listen: %v", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	go func() {
		for range hup {
			if err := pair.reload(); err != nil {
				info("certificate reload: %v", err)
			} else {
				info("certificate reloaded")
			}
		}
	}()

	if err := newProxy(up, pair, site).run(ctx, tcpLn, udpLn); err != nil {
		fatalf("%v", err)
	}
}

// certs is the pair both listeners present. It is loaded once at start and
// again on every SIGHUP: a renewed certificate then serves every connection
// opened from then on, while the sessions already open keep theirs.
type certs struct {
	certFile, keyFile string

	mu   sync.RWMutex
	pair tls.Certificate
}

func newCerts(certFile, keyFile string) (*certs, error) {
	c := &certs{certFile: certFile, keyFile: keyFile}
	return c, c.reload()
}

func (c *certs) reload() error {
	pair, err := tls.LoadX509KeyPair(c.certFile, c.keyFile)
	if err != nil {
		return err
	}
	c.mu.Lock()
	c.pair = pair
	c.mu.Unlock()
	return nil
}

func (c *certs) get(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return &c.pair, nil
}

// listen binds one address over TCP and over UDP. A zero port asks the system
// for a free one and gives the same number to both sockets: the page's origin
// is the TCP port, and the session opens on that number over UDP.
func listen(addr string) (net.Listener, *net.UDPConn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, nil, err
	}
	if port != "0" {
		return bind(host, port)
	}
	for range 20 {
		probe, err := net.ListenUDP("udp", &net.UDPAddr{Port: 0})
		if err != nil {
			return nil, nil, err
		}
		free := probe.LocalAddr().(*net.UDPAddr).Port
		probe.Close()
		tcpLn, udpLn, err := bind(host, strconv.Itoa(free))
		if err == nil {
			return tcpLn, udpLn, nil
		}
	}
	return nil, nil, errors.New("no port was free for both TCP and UDP")
}

// bind listens on one port over both protocols. Both sockets are bound before
// anything is served, so a taken port fails once.
func bind(host, port string) (net.Listener, *net.UDPConn, error) {
	addr := net.JoinHostPort(host, port)
	tcpLn, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, nil, err
	}
	udpAddr, err := net.ResolveUDPAddr("udp", addr)
	if err != nil {
		tcpLn.Close()
		return nil, nil, err
	}
	udpLn, err := net.ListenUDP("udp", udpAddr)
	if err != nil {
		tcpLn.Close()
		return nil, nil, err
	}
	return tcpLn, udpLn, nil
}

// run serves the site on the TCP listener and the sessions on the UDP one,
// until one listener fails or the context ends.
func (p *proxy) run(ctx context.Context, tcpLn net.Listener, udpLn *net.UDPConn) error {
	mux := http.NewServeMux()
	mux.Handle("GET /{$}", noCache(http.HandlerFunc(p.index)))
	mux.Handle("GET /static/", http.StripPrefix("/static/", noCache(http.FileServerFS(p.site))))
	mux.Handle("/events/kills", p.kills)
	mux.Handle("/wt", p)

	tlsConf := &tls.Config{
		MinVersion:     tls.VersionTLS13,
		GetCertificate: p.pair.get,
	}
	tcp := &http.Server{
		Handler:           mux,
		TLSConfig:         tlsConf,
		ReadHeaderTimeout: 10 * time.Second,
		ErrorLog:          log.New(shaped{"WARNING"}, "", 0),
	}
	h3 := &http3.Server{
		TLSConfig:   http3.ConfigureTLSConfig(tlsConf),
		QUICConfig:  &quic.Config{KeepAlivePeriod: keepAlive, Tracer: p.tracer},
		ConnContext: p.connContext,
		Handler:     mux,
	}
	p.wt = &webtransport.Server{H3: h3}

	errc := make(chan error, 2)
	go func() { errc <- tcp.ServeTLS(tcpLn, "", "") }()
	go func() { errc <- p.wt.Serve(udpLn) }()
	info("listening on %s: the page over tcp, sessions at /wt over udp, upstream %s",
		tcpLn.Addr(), p.upstream)

	select {
	case err := <-errc:
		p.wt.Close()
		tcp.Close()
		return fmt.Errorf("listener exited: %w", err)
	case <-ctx.Done():
	}
	info("shutting down")
	// closing the server ends every session, and each session takes its own
	// websocket down (`session.finish`), so the server drops its pilots
	p.wt.Close()
	tcp.Close()
	return nil
}

// index serves the page. The client's bundle is addressed as `/static/...`
// (`publicPath` in `frontend/webpack.config.js`), the page itself as `/`.
func (p *proxy) index(w http.ResponseWriter, r *http.Request) {
	http.ServeFileFS(w, r, p.site, "index.html")
}

// noCache makes the browser revalidate a file instead of caching it
// heuristically, as `Net/Server.cs::configure` does: a rebuild changes the file
// but not its URL, and an old bundle reading a new frame layout is a broken
// game rather than a failed request.
func noCache(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-cache")
		next.ServeHTTP(w, r)
	})
}
