package main

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/http/httputil"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/qlogwriter"
	"github.com/quic-go/webtransport-go"
)

// The game's wire as the proxy reads it. The first four bytes of every binary
// frame are its magic, read little-endian (`Netcode.MAGIC`, `MAGIC_FX` and
// `MAGIC_PING` in `Net/Netcode.cs`); what follows them is the server's.
const (
	magicSnapshot = 0x4d454348 // "MECH": a snapshot
	magicFx       = 0x4d454346 // "MECF": the round events
	magicClock    = 0x4d454350 // "MECP": the clock block alone

	clockBytes  = 16       // the block every snapshot and every clock frame opens with
	lossOffset  = 14       // in it, the `u16 at 14`: the pilot's loss over the last second, in 0.01 %
	maxMessage  = 64 << 10 // the longest message the browser may put on a stream
	maxFrame    = 8 << 20  // the longest frame the server may send
	dialTimeout = 5 * time.Second
)

// How the proxy paces the snapshots and reports what it dropped.
const (
	windowTicks    = 30               // clock-bearing frames in a loss window: one second
	snapsPerWindow = windowTicks / 2  // the snapshots a window holds at 15 Hz: `loss` is a share of them
	budget         = 6 << 10          // snapshot bytes that may be unacknowledged at once: about two frames
	keepAlive      = 20 * time.Second // shorter than a NAT's UDP timeout (NixOS defaults to 30 s)

	// the code the proxy closes a session with once its websocket is gone
	sessionGone = 1
)

// The first byte of every stream the proxy opens says what the stream carries.
const (
	streamFrame byte = 1 // one binary frame, and the stream ends with it
	streamText  byte = 2 // JSON messages, each behind a 4-byte big-endian length
)

// sendStream is what the proxy does with a stream it opens to the browser.
type sendStream interface {
	io.Writer
	io.Closer
	CancelWrite(webtransport.StreamErrorCode)
	StreamID() quic.StreamID
}

// snapshot is one snapshot on a stream of its own.
type snapshot struct {
	str sendStream
	id  quic.StreamID
}

// proxy is the listener pair and what every session shares.
type proxy struct {
	upstream *url.URL
	pair     *certs
	site     fs.FS
	wt       *webtransport.Server
	kills    *httputil.ReverseProxy
	sessions atomic.Uint64

	mu       sync.Mutex
	accounts map[context.Context]*inflight // each connection's books, from its creation to its end
}

// accountKey is where `connContext` leaves a connection's books for the session handler.
type accountKey struct{}

func newProxy(up *url.URL, pair *certs, site fs.FS) *proxy {
	// the kill stream is the server's own HTTP endpoint, on the authority the
	// websocket names
	base := *up
	base.Scheme = "http"
	if up.Scheme == "wss" {
		base.Scheme = "https"
	}
	base.Path, base.RawQuery, base.Fragment = "", "", ""
	kills := httputil.NewSingleHostReverseProxy(&base)
	// a kill stream goes out event by event: every frame leaves as soon as it is written
	kills.FlushInterval = -1
	kills.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
		info("kill stream: %v", err)
		http.Error(w, "kill stream unavailable", http.StatusBadGateway)
	}
	return &proxy{
		upstream: up,
		pair:     pair,
		site:     site,
		kills:    kills,
		accounts: make(map[context.Context]*inflight),
	}
}

// tracer opens the books of one QUIC connection. The context is the
// connection's own: it ends when the connection does.
func (p *proxy) tracer(ctx context.Context, _ bool, _ quic.ConnectionID) qlogwriter.Trace {
	acc := newInflight()
	p.mu.Lock()
	p.accounts[ctx] = acc
	p.mu.Unlock()
	go func() {
		<-ctx.Done()
		p.mu.Lock()
		delete(p.accounts, ctx)
		p.mu.Unlock()
	}()
	return acc
}

// connContext hands the HTTP/3 side of a connection its books: the session
// handler finds them on the request's context.
func (p *proxy) connContext(ctx context.Context, conn *quic.Conn) context.Context {
	p.mu.Lock()
	acc := p.accounts[conn.Context()]
	p.mu.Unlock()
	return context.WithValue(ctx, accountKey{}, acc)
}

// ServeHTTP opens a session: one WebTransport session, one websocket.
func (p *proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodConnect {
		http.Error(w, "this path is a WebTransport session; open / instead", http.StatusMethodNotAllowed)
		return
	}
	if !sameOrigin(r) {
		info("session request from %s refused: origin %q is not this host",
			r.RemoteAddr, r.Header.Get("Origin"))
		http.Error(w, "WebTransport session origin does not match the host", http.StatusForbidden)
		return
	}
	acc, _ := r.Context().Value(accountKey{}).(*inflight)
	if acc == nil {
		http.Error(w, "the connection keeps no books", http.StatusInternalServerError)
		return
	}
	sess, err := p.wt.Upgrade(w, r)
	if err != nil {
		info("session request from %s refused: %v", r.RemoteAddr, err)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	go newSession(p.sessions.Add(1), p, sess, acc).serve()
}

// sameOrigin accepts a session request whose Origin names the addressed host;
// a request without one (a non-browser client) is accepted.
func sameOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	return err == nil && strings.EqualFold(u.Host, r.Host)
}

// tally is a session's count, for the line it closes on.
type tally struct {
	snapshots, dropped, resets int
	resyncs                    int
	datagrams, texts, messages int
}

// session is one pilot's WebTransport session and the websocket it stands for.
//
// Downstream, the server's messages leave by what they are: JSON on one
// long-lived stream, every snapshot on a stream of its own, the clock block as
// a datagram, the round events as a datagram when one carries them. Upstream,
// every datagram and every stream of the browser is one websocket text message,
// byte for byte, in the order they arrive; the one message of the proxy's own is
// `resyncMessage`, once per snapshot it drops.
type session struct {
	id   uint64
	p    *proxy
	sess *webtransport.Session
	acc  *inflight
	open func() (sendStream, error) // a new stream to the browser
	ws   *websocket.Conn

	wsMu sync.Mutex // one writer at a time on the websocket
	mu   sync.Mutex // the slot, the streams on the wire, the loss window, the tally

	text    sendStream  // the JSON stream, opened on the first JSON message; the upstream reader is its one writer
	slot    []byte      // the newest snapshot that is not on the wire yet
	streams []*snapshot // snapshots on the wire, oldest first
	meter   lossMeter   // the proxy's share of `loss`
	dgMax   int         // the largest datagram the browser took; 0 until it took one
	tally   tally

	wake   chan struct{} // the snapshot pump's door
	closed chan struct{} // closed by `finish`, once
	once   sync.Once
	opened time.Time
}

func newSession(id uint64, p *proxy, sess *webtransport.Session, acc *inflight) *session {
	return &session{
		id:     id,
		p:      p,
		sess:   sess,
		acc:    acc,
		wake:   make(chan struct{}, 1),
		closed: make(chan struct{}),
		opened: time.Now(),
	}
}

// serve bridges the two sides until one of them ends.
func (s *session) serve() {
	s.acc.setWake(s.poke)
	ws, err := s.dial()
	if err != nil {
		info("session %d from %s: websocket to %s: %v",
			s.id, s.sess.RemoteAddr(), s.p.upstream, err)
		s.finish("the server is not answering")
		return
	}
	s.ws = ws
	s.open = func() (sendStream, error) { return s.sess.OpenUniStreamSync(s.sess.Context()) }
	info("session %d from %s open", s.id, s.sess.RemoteAddr())
	go s.pump()
	go s.readDatagrams()
	go s.readStreams()
	go func() {
		<-s.sess.Context().Done()
		s.finish("the browser closed the session")
	}()
	s.readUpstream()
	s.finish("the server closed the websocket")
}

// dial opens the pilot's websocket: the server adds the pilot on it, and the
// init payload is the first thing it sends.
func (s *session) dial() (*websocket.Conn, error) {
	d := websocket.Dialer{HandshakeTimeout: dialTimeout}
	ctx, cancel := context.WithTimeout(context.Background(), dialTimeout)
	defer cancel()
	conn, _, err := d.DialContext(ctx, s.p.upstream.String(), nil)
	if err != nil {
		return nil, err
	}
	conn.SetReadLimit(maxFrame)
	return conn, nil
}

// finish tears the session down, once, whichever side ended it. The websocket
// goes first: the server takes the pilot off the field when it closes, and an
// empty server is a paused server.
func (s *session) finish(reason string) {
	s.once.Do(func() {
		close(s.closed)
		s.poke()
		if s.ws != nil {
			s.ws.Close()
		}
		s.sess.CloseWithError(sessionGone, "mech-wt: "+reason)
		s.mu.Lock()
		t := s.tally
		s.mu.Unlock()
		info("session %d closed, %s, %s open: %d snapshots, %d dropped (%d reset), "+
			"%d resyncs, %d datagrams, %d texts, %d messages from the browser",
			s.id, reason, time.Since(s.opened).Round(time.Millisecond),
			t.snapshots, t.dropped, t.resets, t.resyncs, t.datagrams, t.texts, t.messages)
	})
}

// count adds one to the tally, under its lock.
func (s *session) count(f func(*tally)) {
	s.mu.Lock()
	f(&s.tally)
	s.mu.Unlock()
}

// ------------------------------------------------------------------
// downstream: the server's messages
// ------------------------------------------------------------------

// readUpstream is the one reader of the server. It runs until the websocket
// ends, whichever side ended it.
func (s *session) readUpstream() {
	for {
		kind, b, err := s.ws.ReadMessage()
		if err != nil {
			return
		}
		if kind == websocket.TextMessage {
			s.sendText(b)
			continue
		}
		switch {
		case len(b) >= clockBytes && magic(b) == magicSnapshot:
			s.addLoss(b)
			if s.offer(b) {
				s.resync()
			}
		case len(b) >= clockBytes && magic(b) == magicClock:
			s.addLoss(b)
			if s.sess.SendDatagram(b) == nil {
				s.count(func(t *tally) { t.datagrams++ })
			}
		case len(b) >= 6 && magic(b) == magicFx:
			s.sendFx(b)
		default:
			s.sendFrame(b)
		}
	}
}

// addLoss counts a clock-bearing frame into the loss window and writes what
// the pilot reads into the frame's clock block. A snapshot carries the block
// as well, so it is rewritten too: a pilot reading one number off the
// datagrams and another off the snapshots would see `LOSS` flicker.
func (s *session) addLoss(b []byte) {
	s.mu.Lock()
	loss := s.meter.read(binary.LittleEndian.Uint16(b[lossOffset:]))
	s.mu.Unlock()
	binary.LittleEndian.PutUint16(b[lossOffset:], loss)
}

// magic is a binary frame's kind, zero for anything shorter than the four bytes it is written in.
func magic(b []byte) uint32 {
	if len(b) < 4 {
		return 0
	}
	return binary.LittleEndian.Uint32(b)
}

// sendText writes one JSON message on the text stream, opening the stream on
// the first: one stream keeps the messages in the server's order, so `init`
// is applied before anything that depends on it.
func (s *session) sendText(b []byte) {
	if s.text == nil {
		str, err := s.open()
		if err != nil {
			return
		}
		if _, err := str.Write([]byte{streamText}); err != nil {
			return
		}
		s.text = str
	}
	var head [4]byte
	binary.BigEndian.PutUint32(head[:], uint32(len(b)))
	if _, err := s.text.Write(head[:]); err != nil {
		return
	}
	s.text.Write(b)
	s.count(func(t *tally) { t.texts++ })
}

// sendFx sends the round events as a datagram when one carries them, and on a
// stream when one does not.
func (s *session) sendFx(b []byte) {
	if s.dgMax == 0 || len(b) <= s.dgMax {
		err := s.sess.SendDatagram(b)
		if err == nil {
			s.dgMax = max(s.dgMax, len(b))
			s.count(func(t *tally) { t.datagrams++ })
			return
		}
		var tooLarge *quic.DatagramTooLargeError
		if !errors.As(err, &tooLarge) {
			return // the session is over, and `finish` is on its way
		}
		s.dgMax = int(tooLarge.MaxDatagramPayloadSize)
	}
	s.sendFrame(b)
}

// sendFrame puts one binary frame on a stream of its own, which ends with it.
func (s *session) sendFrame(b []byte) {
	str, err := s.open()
	if err != nil {
		return
	}
	if _, err := str.Write([]byte{streamFrame}); err != nil {
		return
	}
	if _, err := str.Write(b); err != nil {
		return
	}
	str.Close()
}

// ------------------------------------------------------------------
// snapshots: the newest one wins, within a budget of unacknowledged bytes
// ------------------------------------------------------------------

// offer puts a snapshot in the slot and says whether the one waiting there was
// dropped for it: it is not the newest one any more.
func (s *session) offer(b []byte) bool {
	s.mu.Lock()
	dropped := s.slot != nil
	if dropped {
		s.drop()
	}
	s.slot = b
	s.mu.Unlock()
	s.poke()
	return dropped
}

// drop counts a snapshot the pilot will not see. Called with `mu` held; the
// caller reports it to the server (`resync`).
func (s *session) drop() {
	s.tally.dropped++
	s.meter.drop()
}

// poke wakes the snapshot pump; a pump that is already awake looks again.
func (s *session) poke() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// pump puts waiting snapshots on the wire whenever there is a reason to look:
// one arrived, or the browser acknowledged one.
func (s *session) pump() {
	for {
		select {
		case <-s.closed:
			return
		case <-s.wake:
		}
		// one resync for each snapshot the wire gave up on (`flush`)
		for range s.flush() {
			s.resync()
		}
	}
}

// flush is the snapshot policy.
//
// One slot holds the newest snapshot that is not on the wire. While snapshots
// are on the wire, the slot goes out only if the bytes the browser has not
// acknowledged yet stay within `budget`: a slow link gets the newest picture
// at the rate it can take it, instead of a queue of stale ones. A snapshot on
// the wire that still needs more bytes than the whole one waiting is reset:
// the waiting one is newer and lands sooner. With nothing on the wire the slot
// always goes, however large it is: a snapshot is never refused for its size.
//
// It returns how many snapshots on the wire it reset.
func (s *session) flush() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	resets := 0
	// a stream the browser acknowledged in whole is off the wire and out of the
	// books: the account lives as long as the connection, and would otherwise
	// carry every snapshot the connection ever sent
	s.streams = slices.DeleteFunc(s.streams, func(sn *snapshot) bool {
		if !s.acc.done(sn.id) {
			return false
		}
		s.acc.forget(sn.id)
		return true
	})
	for s.slot != nil {
		if len(s.streams) > 0 {
			oldest := s.streams[0]
			if s.acc.outstanding(oldest.id) > int64(len(s.slot)) {
				oldest.str.CancelWrite(0)
				s.acc.forget(oldest.id)
				s.streams = s.streams[1:]
				s.drop()
				s.tally.resets++
				resets++
				continue
			}
			if s.unacked()+int64(len(s.slot)) > budget {
				return resets // the browser has to acknowledge some of it first
			}
		}
		s.start(s.slot)
		s.slot = nil
	}
	return resets
}

// unacked is the snapshot bytes on the wire the browser has not acknowledged.
// Called with `mu` held.
func (s *session) unacked() int64 {
	var n int64
	for _, sn := range s.streams {
		n += s.acc.outstanding(sn.id)
	}
	return n
}

// start puts one snapshot on a stream of its own. Called with `mu` held.
func (s *session) start(b []byte) {
	str, err := s.open()
	if err != nil {
		return
	}
	sn := &snapshot{str: str, id: str.StreamID()}
	s.acc.watch(sn.id, int64(len(b)))
	_, err = str.Write([]byte{streamFrame})
	if err == nil {
		_, err = str.Write(b)
	}
	if err == nil {
		err = str.Close()
	}
	if err != nil {
		s.acc.forget(sn.id)
		return
	}
	s.streams = append(s.streams, sn)
	s.tally.snapshots++
}

// ------------------------------------------------------------------
// upstream: the browser's messages, byte for byte, and the proxy's own one
// ------------------------------------------------------------------

// resyncMessage is the one message of the proxy's own on the pilot's websocket.
const resyncMessage = `{"t":"resync"}`

// toServer hands one message of the browser to the server as it is.
func (s *session) toServer(b []byte) {
	if s.write(b) {
		s.count(func(t *tally) { t.messages++ })
	}
}

// resync tells the server a snapshot it built will never be decoded here. The
// server's rows are measured against the frame before them, and it forgets a
// pilot's baseline only for a frame its own queue refused: a frame the slot or
// a reset dropped would leave every row after it one frame behind for good. The
// next snapshot the server builds for the pilot is whole rows.
func (s *session) resync() {
	if s.write([]byte(resyncMessage)) {
		s.count(func(t *tally) { t.resyncs++ })
	}
}

// write puts one text message on the server's websocket, the browser's and the
// proxy's own alike. A write that fails ends the session.
func (s *session) write(b []byte) bool {
	s.wsMu.Lock()
	err := s.ws.WriteMessage(websocket.TextMessage, b)
	s.wsMu.Unlock()
	if err != nil {
		s.finish("the websocket to the server broke")
		return false
	}
	return true
}

// readDatagrams forwards the browser's datagrams: the pilot's input, one a tick.
func (s *session) readDatagrams() {
	ctx := s.sess.Context()
	for {
		b, err := s.sess.ReceiveDatagram(ctx)
		if err != nil {
			return
		}
		s.toServer(b)
	}
}

// readStreams forwards the browser's streams one at a time, in the order it
// opened them.
func (s *session) readStreams() {
	ctx := s.sess.Context()
	for {
		str, err := s.sess.AcceptUniStream(ctx)
		if err != nil {
			return
		}
		b, err := io.ReadAll(io.LimitReader(str, maxMessage))
		if err != nil {
			return // the browser reset the stream: the session is being torn down
		}
		s.toServer(b)
	}
}

// ------------------------------------------------------------------
// `loss`: the proxy's share of the clock block's field
// ------------------------------------------------------------------

// lossMeter is the proxy's share of `loss`: the snapshots it did not deliver,
// as a share of the snapshots a window holds. The server counts the snapshots
// it skipped into the same field, and the pilot reads the sum: what he did not
// get, whoever held it back.
type lossMeter struct {
	ticks   int // clock-bearing frames seen in the window
	dropped int // snapshots not delivered in it
	last    int // the window that closed last, in 0.01 %
}

// drop counts a snapshot the pilot will not see.
func (m *lossMeter) drop() { m.dropped++ }

// read counts one clock-bearing frame into the window and returns what the
// pilot reads in its `loss` field, given what the server wrote there.
func (m *lossMeter) read(server uint16) uint16 {
	m.ticks++
	if m.ticks == windowTicks {
		m.last = min(10000, 10000*m.dropped/snapsPerWindow)
		m.ticks, m.dropped = 0, 0
	}
	return uint16(min(10000, int(server)+m.last))
}
