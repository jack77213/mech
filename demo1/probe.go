package main

import (
	"bufio"
	"crypto/tls"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"

	"github.com/quic-go/quic-go"
	"github.com/quic-go/webtransport-go"
)

// Wire format of the probe; static/app.js is the other end.
//
// The first byte of a datagram is its command:
//
//	0x00 seq:u32 payload     answered by 0x00 seq:u32 length:u16
//	0x01 count:u16 size:u16  answered by count datagrams 0x02 seq:u32 payload, size bytes each
//
// A bidirectional stream carries one JSON request line, then a body that ends
// at the client's FIN:
//
//	{"op":"echo"}                the body is streamed back as it arrives
//	{"op":"upload"}              {"type":"upload","bytes":N} after the body
//	{"op":"download","bytes":N}  N bytes on a new unidirectional stream
//	{"op":"kick"}                the session is closed with code 42
//
// A unidirectional stream from the client is drained and answered on a new
// unidirectional stream with {"type":"uni","bytes":N}. Byte i of a download is
// (i*131+7) mod 256.
const (
	cmdEcho      = 0x00
	cmdBurst     = 0x01
	cmdBurstData = 0x02

	kickCode = 42 // session close code of {"op":"kick"}
	badCode  = 1  // stream reset code for a request that cannot be served

	maxBurstSize = 1200
	maxDownload  = 1 << 30
)

// chunk holds one period of the download pattern. The pattern repeats every
// 256 bytes and the period is a multiple of that, so repeating chunk yields
// the pattern at any offset.
var chunk = func() []byte {
	b := make([]byte, 64<<10)
	for i := range b {
		b[i] = byte(i*131 + 7)
	}
	return b
}()

// probe answers CONNECT requests at the WebTransport path.
type probe struct {
	wt       *webtransport.Server
	sessions atomic.Uint64
}

// sameOrigin accepts a session request whose Origin names the addressed host;
// a request without an Origin (a non-browser client) is accepted.
func sameOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	return err == nil && strings.EqualFold(u.Host, r.Host)
}

// closedBy names the side that ended a session; other errors read as they are.
func closedBy(err error) string {
	var sessErr *webtransport.SessionError
	if errors.As(err, &sessErr) {
		by := "the page"
		if !sessErr.Remote {
			by = "the server"
		}
		return fmt.Sprintf("by %s, code %d, reason %q", by, sessErr.ErrorCode, sessErr.Message)
	}
	return err.Error()
}

func (p *probe) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodConnect {
		http.Error(w, "this path is a WebTransport endpoint; open / instead", http.StatusMethodNotAllowed)
		return
	}
	if !sameOrigin(r) {
		log.Printf("webtransport: session request from %s rejected: origin %q does not match host %q", r.RemoteAddr, r.Header.Get("Origin"), r.Host)
		http.Error(w, "WebTransport session origin does not match the host", http.StatusForbidden)
		return
	}
	sess, err := p.wt.Upgrade(w, r)
	if err != nil {
		log.Printf("webtransport: session request from %s rejected: %v", r.RemoteAddr, err)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	go p.serve(p.sessions.Add(1), sess)
}

func (p *probe) serve(id uint64, sess *webtransport.Session) {
	ctx := sess.Context()
	state := sess.SessionState().ConnectionState
	log.Printf("webtransport: session %d from %s: quic %#x, %s %s, datagrams=%t",
		id, sess.RemoteAddr(), state.Version, tls.VersionName(state.TLS.Version),
		tls.CipherSuiteName(state.TLS.CipherSuite), state.SupportsDatagrams.Remote)

	if err := sendHello(sess, id); err != nil {
		log.Printf("webtransport: session %d: hello stream: %v", id, err)
		return
	}
	go p.serveDatagrams(id, sess)
	go p.serveUniStreams(id, sess)
	for {
		str, err := sess.AcceptStream(ctx)
		if err != nil {
			log.Printf("webtransport: session %d closed: %s", id, closedBy(err))
			return
		}
		go p.serveBidi(id, sess, str)
	}
}

type hello struct {
	Type            string `json:"type"`
	Session         uint64 `json:"session"`
	Protocol        string `json:"protocol"`
	QUICVersion     string `json:"quic_version"`
	TLSVersion      string `json:"tls_version"`
	CipherSuite     string `json:"cipher_suite"`
	ClientDatagrams bool   `json:"client_datagrams"`
}

// sendHello opens the session's first server-initiated stream.
func sendHello(sess *webtransport.Session, id uint64) error {
	str, err := sess.OpenUniStreamSync(sess.Context())
	if err != nil {
		return err
	}
	state := sess.SessionState()
	msg := hello{
		Type:            "hello",
		Session:         id,
		Protocol:        state.ApplicationProtocol,
		QUICVersion:     fmt.Sprintf("%#x", state.ConnectionState.Version),
		TLSVersion:      tls.VersionName(state.ConnectionState.TLS.Version),
		CipherSuite:     tls.CipherSuiteName(state.ConnectionState.TLS.CipherSuite),
		ClientDatagrams: state.ConnectionState.SupportsDatagrams.Remote,
	}
	if err := json.NewEncoder(str).Encode(msg); err != nil {
		str.CancelWrite(badCode)
		return err
	}
	return str.Close()
}

type request struct {
	Op    string `json:"op"`
	Bytes int64  `json:"bytes"`
}

func (p *probe) serveBidi(id uint64, sess *webtransport.Session, str *webtransport.Stream) {
	br := bufio.NewReader(str)
	line, err := br.ReadString('\n')
	var req request
	if err != nil || json.Unmarshal([]byte(line), &req) != nil {
		abort(str)
		return
	}
	switch req.Op {
	case "echo":
		_, err = io.Copy(str, br)
	case "upload":
		var n int64
		n, err = io.Copy(io.Discard, br)
		if err == nil {
			_, err = fmt.Fprintf(str, "{\"type\":\"upload\",\"bytes\":%d}\n", n)
		}
	case "download":
		err = download(sess, min(max(req.Bytes, 0), maxDownload))
	case "kick":
		log.Printf("webtransport: session %d: kicked by the page", id)
		sess.CloseWithError(kickCode, "demo1: the page asked for a close")
		return
	default:
		abort(str)
		return
	}
	if err != nil {
		abort(str)
		return
	}
	str.Close()
}

// download writes n pattern bytes on a new unidirectional stream.
func download(sess *webtransport.Session, n int64) error {
	body, err := sess.OpenUniStreamSync(sess.Context())
	if err != nil {
		return err
	}
	if _, err := writePattern(body, n); err != nil {
		body.CancelWrite(badCode)
		return err
	}
	return body.Close()
}

func writePattern(w io.Writer, n int64) (int64, error) {
	var written int64
	for written < n {
		c := chunk
		if rest := n - written; rest < int64(len(c)) {
			c = c[:rest]
		}
		m, err := w.Write(c)
		written += int64(m)
		if err != nil {
			return written, err
		}
	}
	return written, nil
}

func (p *probe) serveUniStreams(id uint64, sess *webtransport.Session) {
	ctx := sess.Context()
	for {
		str, err := sess.AcceptUniStream(ctx)
		if err != nil {
			return
		}
		go func() {
			n, err := io.Copy(io.Discard, str)
			if err != nil {
				return // reset by the client
			}
			report, err := sess.OpenUniStreamSync(ctx)
			if err != nil {
				log.Printf("webtransport: session %d: report stream: %v", id, err)
				return
			}
			if _, err := fmt.Fprintf(report, "{\"type\":\"uni\",\"bytes\":%d}\n", n); err == nil {
				report.Close()
			}
		}()
	}
}

func (p *probe) serveDatagrams(id uint64, sess *webtransport.Session) {
	ctx := sess.Context()
	for {
		dg, err := sess.ReceiveDatagram(ctx)
		if err != nil {
			return
		}
		if len(dg) == 0 {
			continue
		}
		switch dg[0] {
		case cmdEcho:
			if len(dg) < 5 {
				continue
			}
			reply := []byte{cmdEcho, dg[1], dg[2], dg[3], dg[4], byte(len(dg) >> 8), byte(len(dg))}
			if err := sess.SendDatagram(reply); err != nil {
				log.Printf("webtransport: session %d: echo reply: %v", id, err)
			}
		case cmdBurst:
			if len(dg) < 5 {
				continue
			}
			count := int(binary.BigEndian.Uint16(dg[1:3]))
			size := int(binary.BigEndian.Uint16(dg[3:5]))
			go sendBurst(sess, count, size)
		}
	}
}

// sendBurst sends count datagrams of size bytes back to back. A size the
// connection cannot carry yet is lowered to what it can; the page reads the
// size off the datagrams it receives.
func sendBurst(sess *webtransport.Session, count, size int) {
	size = min(max(size, 7), maxBurstSize)
	dg := make([]byte, size)
	dg[0] = cmdBurstData
	for seq := 0; seq < count; {
		binary.BigEndian.PutUint32(dg[1:5], uint32(seq))
		err := sess.SendDatagram(dg)
		var tooLarge *quic.DatagramTooLargeError
		switch {
		case err == nil:
			seq++
		case errors.As(err, &tooLarge):
			size = min(size, int(tooLarge.MaxDatagramPayloadSize))
			if size < 7 {
				return
			}
			dg = dg[:size]
		default:
			return
		}
	}
}

func abort(str *webtransport.Stream) {
	str.CancelRead(badCode)
	str.CancelWrite(badCode)
}
