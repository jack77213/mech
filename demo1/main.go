// Command demo1 is a WebTransport probe server.
//
// One port carries two services: HTTPS over TCP serves the embedded static
// page, HTTP/3 over UDP carries the WebTransport session that page opens back
// to this origin. The page reports what the browser and the network path allow.
//
//	go run . [-addr :37887]
package main

import (
	"context"
	"crypto/tls"
	"embed"
	"encoding/json"
	"flag"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"
	"github.com/quic-go/quic-go/qlog"
	"github.com/quic-go/webtransport-go"
)

//go:embed static
var static embed.FS

// applicationProtocol is the one protocol the page offers; the server selects
// it, so an empty session protocol means the browser dropped the option.
const applicationProtocol = "demo1-v1"

func main() {
	addr := flag.String("addr", ":37887", "TCP and UDP listen address")
	flag.Parse()
	if err := run(*addr); err != nil {
		log.Fatalf("demo1: %v", err)
	}
}

func run(addr string) error {
	cert, fingerprint, notAfter, err := selfSignedCert()
	if err != nil {
		return err
	}
	// Both sockets are bound before anything is served, so a taken port fails once.
	tcpLn, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	udpAddr, err := net.ResolveUDPAddr("udp", addr)
	if err != nil {
		tcpLn.Close()
		return err
	}
	udpLn, err := net.ListenUDP("udp", udpAddr)
	if err != nil {
		tcpLn.Close()
		return err
	}

	tlsConf := &tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS13,
	}
	site, err := fs.Sub(static, "static")
	if err != nil {
		return err
	}
	listenHost, port, _ := net.SplitHostPort(tcpLn.Addr().String())
	pages := pageURLs(listenHost, port)

	p := &probe{}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/info", func(w http.ResponseWriter, r *http.Request) {
		serveInfo(w, r, fingerprint, notAfter, pages)
	})
	mux.Handle("/webtransport", p)
	mux.Handle("/", noCache(http.FileServerFS(site)))

	tcp := &http.Server{
		Handler:           mux,
		TLSConfig:         tlsConf,
		ReadHeaderTimeout: 10 * time.Second,
	}
	// The tracer writes one qlog per connection when QLOGDIR names a directory.
	h3 := &http3.Server{
		TLSConfig:  http3.ConfigureTLSConfig(tlsConf),
		QUICConfig: &quic.Config{Tracer: qlog.DefaultConnectionTracer},
		Handler:    mux,
	}
	p.wt = &webtransport.Server{
		H3:                   h3,
		ApplicationProtocols: []string{applicationProtocol},
		CheckOrigin:          sameOrigin,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	serveErr := make(chan error, 2)
	go func() { serveErr <- tcp.ServeTLS(tcpLn, "", "") }()
	go func() { serveErr <- p.wt.Serve(udpLn) }()

	for _, u := range pages {
		log.Printf("demo1: page          %s", u)
	}
	log.Printf("demo1: WebTransport  /webtransport on the same hosts, HTTP/3 over UDP port %s", port)
	log.Printf("demo1: certificate   sha-256 %s, valid until %s", fingerprint, notAfter.Format(time.RFC3339))

	select {
	case err := <-serveErr:
		p.wt.Close()
		tcp.Close()
		return fmt.Errorf("listener exited: %w", err)
	case <-ctx.Done():
	}
	log.Printf("demo1: shutting down")
	p.wt.Close()
	tcp.Close()
	return nil
}

type info struct {
	WebTransportURL       string   `json:"webtransport_url"`
	ApplicationProtocol   string   `json:"application_protocol"`
	CertificateSHA256     string   `json:"certificate_sha256"`
	CertificateValidUntil string   `json:"certificate_valid_until"`
	Pages                 []string `json:"pages"`
}

// serveInfo hands the page what it cannot read off the document: the
// certificate hash for serverCertificateHashes and every address this server
// answers on.
func serveInfo(w http.ResponseWriter, r *http.Request, fingerprint string, notAfter time.Time, pages []string) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(info{
		WebTransportURL:       "https://" + r.Host + "/webtransport",
		ApplicationProtocol:   applicationProtocol,
		CertificateSHA256:     fingerprint,
		CertificateValidUntil: notAfter.Format(time.RFC3339),
		Pages:                 pages,
	})
}

// pageURLs lists the page's address on every host the listener covers.
func pageURLs(listenHost, port string) []string {
	var urls []string
	for _, h := range pageHosts(listenHost) {
		urls = append(urls, "https://"+net.JoinHostPort(h, port)+"/")
	}
	return urls
}

func noCache(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-cache")
		next.ServeHTTP(w, r)
	})
}
