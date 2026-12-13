package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/gorilla/websocket"
	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/qlog"
	"github.com/quic-go/webtransport-go"
)

// ------------------------------------------------------------------
// the snapshot policy, without a network
// ------------------------------------------------------------------

// fakeStream stands in for a stream to the browser.
type fakeStream struct {
	id     quic.StreamID
	buf    bytes.Buffer
	reset  bool
	closed bool
}

func (f *fakeStream) Write(p []byte) (int, error)              { return f.buf.Write(p) }
func (f *fakeStream) Close() error                             { f.closed = true; return nil }
func (f *fakeStream) CancelWrite(webtransport.StreamErrorCode) { f.reset = true }
func (f *fakeStream) StreamID() quic.StreamID                  { return f.id }

// bench drives the snapshot policy with fake streams: the pump is run by hand
// and the acknowledgments are the tracer's own events.
type bench struct {
	s      *session
	acc    *inflight
	opened []*fakeStream
	packet qlog.PacketNumber
	wire   map[*fakeStream]qlog.PacketNumber // each stream's packet, as the tracer numbers it
}

func newBench() *bench {
	b := &bench{acc: newInflight(), wire: make(map[*fakeStream]qlog.PacketNumber)}
	b.s = &session{
		acc:    b.acc,
		wake:   make(chan struct{}, 1),
		closed: make(chan struct{}),
	}
	b.acc.setWake(b.s.poke)
	b.s.open = func() (sendStream, error) {
		str := &fakeStream{id: quic.StreamID(4*len(b.opened) + 2)}
		b.opened = append(b.opened, str)
		return str, nil
	}
	return b
}

// offer hands the session a snapshot: `n` bytes, every one after the magic equal to `fill`.
func (b *bench) offer(fill byte, n int) {
	frame := bytes.Repeat([]byte{fill}, n)
	binary.LittleEndian.PutUint32(frame, netcodeSnapshot)
	b.s.offer(frame)
	b.s.flush()
}

func (b *bench) last() *fakeStream { return b.opened[len(b.opened)-1] }

// onWire is the tracer seeing the stream's packet go out, ending the stream: `n` bytes of snapshot, the tag and the stream header besides.
func (b *bench) onWire(str *fakeStream, n int) {
	b.packet++
	b.wire[str] = b.packet
	b.acc.record(sentOn(b.packet, str.id, 0, int64(n)+4, true))
}

// acknowledge is the browser acknowledging all of the stream.
func (b *bench) acknowledge(str *fakeStream) {
	b.acc.record(acknowledged(b.wire[str], b.wire[str]))
	b.s.flush()
}

// carried is the byte every row of the snapshot on the stream was filled with.
func carried(t *testing.T, str *fakeStream) byte {
	t.Helper()
	b := str.buf.Bytes()
	if len(b) < 6 || b[0] != streamFrame {
		t.Fatalf("a stream on the wire is %d bytes and starts with %d, want a tag then a frame", len(b), b[0])
	}
	return b[5]
}

func TestSnapshotsKeepTheNewestWithinTheBudget(t *testing.T) {
	b := newBench()
	tally := func() (snapshots, dropped, resets int) {
		b.s.mu.Lock()
		defer b.s.mu.Unlock()
		return b.s.tally.snapshots, b.s.tally.dropped, b.s.tally.resets
	}

	// nothing on the wire: the first one goes at once, however large it is
	b.offer(1, 40_000)
	first := b.last()
	if !first.closed || first.reset {
		t.Fatalf("the first snapshot: closed = %t, reset = %t", first.closed, first.reset)
	}
	if got := carried(t, first); got != 1 {
		t.Fatalf("the first stream carries snapshot %d", got)
	}
	b.onWire(first, 40_000)

	// a waiting frame that lands sooner than the oldest one on the wire replaces
	// it: 3000 bytes against the 40000 the browser still owes
	b.offer(2, 3000)
	if !first.reset {
		t.Fatal("the oldest stream needs 40000 bytes and 3000 are waiting: it should have been reset")
	}
	if len(b.opened) != 2 || carried(t, b.last()) != 2 {
		t.Fatalf("%d streams opened, the last carrying snapshot %d: want 2 and 2", len(b.opened), carried(t, b.last()))
	}
	if s, d, r := tally(); s != 2 || d != 1 || r != 1 {
		t.Fatalf("snapshots %d, dropped %d, resets %d: want 2, 1, 1", s, d, r)
	}
	second := b.last()
	b.onWire(second, 3000)

	// two of these fit side by side; a third does not, and a fourth replaces it while it waits
	b.offer(3, 3000)
	third := b.last()
	b.onWire(third, 3000)
	b.offer(4, 3000)
	b.offer(5, 3000)
	if len(b.opened) != 3 {
		t.Fatalf("%d streams opened, want 3: %d bytes on the wire and %d in the slot is over the %d budget",
			len(b.opened), 6000, 3000, budget)
	}
	if s, d, r := tally(); s != 3 || d != 2 || r != 1 {
		t.Fatalf("snapshots %d, dropped %d, resets %d: want 3, 2, 1", s, d, r)
	}

	// acknowledged: the newest one waiting goes, the older one never does
	b.acknowledge(second)
	if len(b.opened) != 4 || carried(t, b.last()) != 5 {
		t.Fatalf("%d streams opened, the last carrying snapshot %d: want 4 and 5", len(b.opened), carried(t, b.last()))
	}
	fifth := b.last()
	b.onWire(fifth, 3000)

	// a frame the size of what is on the wire lands no sooner than it: it waits
	// for the budget, and nothing is reset for it
	b.offer(6, 3000)
	if len(b.opened) != 4 || third.reset {
		t.Fatalf("%d streams opened, the oldest reset = %t: want 4 and false", len(b.opened), third.reset)
	}
	b.acknowledge(third)
	if len(b.opened) != 5 || carried(t, b.last()) != 6 || fifth.reset {
		t.Fatalf("%d streams opened, the last carrying snapshot %d, the stream before it reset = %t: want 5, 6, false",
			len(b.opened), carried(t, b.last()), fifth.reset)
	}
	if s, d, r := tally(); s != 5 || d != 2 || r != 1 {
		t.Fatalf("snapshots %d, dropped %d, resets %d: want 5, 2, 1", s, d, r)
	}
	if b.s.slot != nil {
		t.Fatal("a snapshot is still waiting after the wire had room for it")
	}
}

func TestLossMeterReportsTheWindowThatClosed(t *testing.T) {
	var m lossMeter
	for range windowTicks - 1 {
		if got := m.read(0); got != 0 {
			t.Fatalf("an empty window reads %d in 0.01 %%, want 0", got)
		}
	}
	// two of the window's snapshots were dropped
	m.drop()
	m.drop()
	const two = uint16(10000 * 2 / snapsPerWindow)
	if got := m.read(0); got != two {
		t.Fatalf("the frame that closes the window reads %d, want %d (2 of %d)", got, two, snapsPerWindow)
	}
	// the window that closed stays on the field, and the server's own share is added to it
	if got := m.read(4667); got != 4667+two {
		t.Fatalf("the next frame reads %d with the server at 4667, want %d", got, 4667+two)
	}
	// a window that lost every snapshot reads 100 %, and never more
	for range windowTicks - 2 {
		m.read(0)
	}
	for range snapsPerWindow + 5 {
		m.drop()
	}
	if got := m.read(0); got != 10000 {
		t.Fatalf("a window with every snapshot dropped reads %d, want 10000", got)
	}
	if got := m.read(65535); got != 10000 {
		t.Fatalf("the server's share on top reads %d, want 10000: the field is a u16", got)
	}
	// the next window starts clean
	for range windowTicks - 1 {
		m.read(0)
	}
	if got := m.read(0); got != 0 {
		t.Fatalf("a clean window after a lost one reads %d, want 0", got)
	}
}

func TestSameOrigin(t *testing.T) {
	for _, c := range []struct {
		origin, host string
		ok           bool
	}{
		{"https://mech.example:6802", "mech.example:6802", true},
		{"https://MECH.example:6802", "mech.example:6802", true},
		{"", "mech.example:6802", true}, // not a browser
		{"https://evil.example", "mech.example:6802", false},
		{"https://mech.example", "mech.example:6802", false}, // another port is another origin
	} {
		r := httptest.NewRequest(http.MethodConnect, "https://"+c.host+"/wt", nil)
		r.Host = c.host
		if c.origin != "" {
			r.Header.Set("Origin", c.origin)
		}
		if got := sameOrigin(r); got != c.ok {
			t.Errorf("origin %q on host %q: accepted = %t, want %t", c.origin, c.host, got, c.ok)
		}
	}
}

// ------------------------------------------------------------------
// the proxy against a WebTransport client and a stand-in for the server
// ------------------------------------------------------------------

const page = "<!doctype html><title>MECH</title>"

// syncBuffer is the proxy's log while a test runs.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

// testCert is a certificate for 127.0.0.1 that only the test client ever sees.
func testCert(t *testing.T) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "mech-wt test"},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.IPv4(127, 0, 0, 1)},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// startProxy serves the test page and sessions on a free port of the loopback, until the test ends.
func startProxy(t *testing.T, up *url.URL) string {
	t.Helper()
	site := fstest.MapFS{
		"index.html": &fstest.MapFile{Data: []byte(page)},
		"bundle.js":  &fstest.MapFile{Data: []byte("console.log('MECH')")},
	}
	tcpLn, udpLn, err := listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go newProxy(up, &certs{pair: testCert(t)}, site).run(ctx, tcpLn, udpLn)
	return tcpLn.Addr().String()
}

// upstream stands in for the game server: the pilot's websocket at /ws, the kill stream at /events/kills.
type upstream struct {
	url  *url.URL             // the websocket's
	ws   chan *websocket.Conn // hands the pilot's websocket over, once the proxy dials it
	once sync.Once
	conn *websocket.Conn // that websocket, kept from the first send on
	got  chan []byte     // what the browser sent, in the order it arrived
	gone chan struct{}   // closed once the proxy takes the websocket down
	kill chan struct{}   // lets the kill stream's second event go
}

func newUpstream(t *testing.T) *upstream {
	t.Helper()
	u := &upstream{
		ws:   make(chan *websocket.Conn, 1),
		got:  make(chan []byte, 256),
		gone: make(chan struct{}),
		kill: make(chan struct{}),
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		ws, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		u.ws <- ws
		for {
			_, b, err := ws.ReadMessage()
			if err != nil {
				close(u.gone)
				return
			}
			u.got <- b
		}
	})
	mux.HandleFunc("/events/kills", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("X-Accel-Buffering", "no")
		fmt.Fprint(w, ": mech kills\n\n")
		w.(http.Flusher).Flush()
		<-u.kill
		fmt.Fprint(w, "data: {\"type\":\"killed\"}\n\n")
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	u.url, _ = url.Parse("ws" + strings.TrimPrefix(srv.URL, "http") + "/ws")
	return u
}

// pilot is the websocket the proxy opened for the pilot, waited for on the first call.
func (u *upstream) pilot(t *testing.T) *websocket.Conn {
	t.Helper()
	u.once.Do(func() { u.conn = recv(t, u.ws, "the websocket the proxy opens for the pilot") })
	return u.conn
}

// send is the server sending one frame to the pilot.
func (u *upstream) send(t *testing.T, kind int, b []byte) {
	t.Helper()
	if err := u.pilot(t).WriteMessage(kind, b); err != nil {
		t.Fatalf("the server cannot send: %v", err)
	}
}

// gate is the test browser's socket. While it is shut nothing the browser sends reaches the proxy, so the proxy sees no acknowledgment.
type gate struct {
	net.PacketConn
	shut atomic.Bool
}

func (g *gate) WriteTo(p []byte, addr net.Addr) (int, error) {
	if g.shut.Load() {
		return len(p), nil
	}
	return g.PacketConn.WriteTo(p, addr)
}

// browser is a WebTransport client collecting what the proxy sends it.
type browser struct {
	sess   *webtransport.Session
	gate   *gate
	texts  chan []byte // JSON messages, in the server's order
	frames chan []byte // binary frames that rode a stream
	dgrams chan []byte // datagrams
}

func openBrowser(t *testing.T, addr string) *browser {
	t.Helper()
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	n, err := strconv.Atoi(port)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	b := &browser{
		gate:   &gate{PacketConn: conn},
		texts:  make(chan []byte, 64),
		frames: make(chan []byte, 256),
		dgrams: make(chan []byte, 256),
	}
	tr := &webtransport.Transport{
		QUICConfig:      &quic.Config{EnableDatagrams: true, EnableStreamResetPartialDelivery: true},
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, // the test's own certificate
		DialAddr: func(ctx context.Context, _ string, tlsCfg *tls.Config, cfg *quic.Config) (*quic.Conn, error) {
			return quic.DialEarly(ctx, b.gate, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: n}, tlsCfg, cfg)
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, sess, err := tr.Dial(ctx, "https://"+addr+"/wt", nil)
	if err != nil {
		t.Fatalf("session: %v", err)
	}
	b.sess = sess
	t.Cleanup(func() { sess.CloseWithError(0, "test over") })
	go b.readDatagrams()
	go b.readStreams()
	return b
}

func (b *browser) readDatagrams() {
	for {
		dg, err := b.sess.ReceiveDatagram(b.sess.Context())
		if err != nil {
			return
		}
		b.dgrams <- dg
	}
}

// readStreams files every stream as it comes in, each on its own: the text
// stream never ends, and the frames must not wait behind it.
func (b *browser) readStreams() {
	for {
		str, err := b.sess.AcceptUniStream(b.sess.Context())
		if err != nil {
			return
		}
		go b.readStream(str)
	}
}

// readStream files one stream by the tag it opens with. A read that fails is the session closing.
func (b *browser) readStream(str *webtransport.ReceiveStream) {
	var tag [1]byte
	if _, err := io.ReadFull(str, tag[:]); err != nil {
		return // a stream the proxy never got to write: the session is closing
	}
	switch tag[0] {
	case streamFrame:
		buf, err := io.ReadAll(str)
		if err != nil {
			return
		}
		b.frames <- buf
	case streamText:
		for {
			var head [4]byte
			if _, err := io.ReadFull(str, head[:]); err != nil {
				return
			}
			msg := make([]byte, binary.BigEndian.Uint32(head[:]))
			if _, err := io.ReadFull(str, msg); err != nil {
				return
			}
			b.texts <- msg
		}
	}
}

// recv waits for the next value of a channel.
func recv[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
		return *new(T)
	}
}

// quiet reports that nothing arrived on the channel in the meantime.
func quiet[T any](t *testing.T, ch <-chan T, what string) {
	t.Helper()
	select {
	case v := <-ch:
		t.Fatalf("%s arrived while the wire was full: %v", what, v)
	case <-time.After(300 * time.Millisecond):
	}
}

// The magics as `Net/Netcode.cs` writes them, spelled out here rather than
// taken from the proxy: a proxy looking for the wrong number would otherwise
// pass a test that shares its constants.
const (
	netcodeSnapshot = 0x4d454348 // "MECH"
	netcodeClock    = 0x4d454350 // "MECP"
	netcodeFx       = 0x4d454346 // "MECF"
)

// clockFrame is a clock block (`MECP`) as the server writes it.
func clockFrame(tick uint32, loss uint16) []byte {
	b := make([]byte, clockBytes)
	binary.LittleEndian.PutUint32(b, netcodeClock)
	binary.LittleEndian.PutUint32(b[4:], tick)
	binary.LittleEndian.PutUint16(b[12:], 3000)
	binary.LittleEndian.PutUint16(b[lossOffset:], loss)
	return b
}

// snapshotFrame is a snapshot frame (`MECH`) of `n` bytes, its tick and its
// loss written where the proxy and the client read them.
func snapshotFrame(tick uint32, n int) []byte {
	b := bytes.Repeat([]byte{0x5a}, n)
	binary.LittleEndian.PutUint32(b, netcodeSnapshot)
	binary.LittleEndian.PutUint32(b[4:], tick)
	binary.LittleEndian.PutUint16(b[lossOffset:], 0)
	return b
}

// fxFrame is a frame of round events (`MECF`), 6 bytes of header and rows behind.
func fxFrame(n int) []byte {
	b := bytes.Repeat([]byte{0xa5}, 6+n)
	binary.LittleEndian.PutUint32(b, netcodeFx)
	return b
}

func tickOf(b []byte) uint32 { return binary.LittleEndian.Uint32(b[4:]) }
func lossOf(b []byte) uint16 { return binary.LittleEndian.Uint16(b[lossOffset:]) }
func equal(t *testing.T, got, want []byte, what string) {
	t.Helper()
	if !bytes.Equal(got, want) {
		t.Fatalf("%s: got %d bytes starting % x, want %d bytes starting % x",
			what, len(got), got[:min(8, len(got))], len(want), want[:min(8, len(want))])
	}
}

func TestSessionCarriesTheWire(t *testing.T) {
	log := &syncBuffer{}
	std.SetOutput(log)
	t.Cleanup(func() { std.SetOutput(os.Stdout) })

	up := newUpstream(t)
	b := openBrowser(t, startProxy(t, up.url))

	// JSON rides the one text stream
	init := []byte(`{"t":"init","pid":1}`)
	up.send(t, websocket.TextMessage, init)
	equal(t, recv(t, b.texts, "init"), init, "init")

	// a snapshot rides a stream of its own, whole
	up.send(t, websocket.BinaryMessage, snapshotFrame(1, 2000))
	equal(t, recv(t, b.frames, "the first snapshot"), snapshotFrame(1, 2000), "a snapshot")

	// the clock block rides a datagram, and its `loss` is the server's own when nothing was dropped
	for _, loss := range []uint16{0, 4667} {
		up.send(t, websocket.BinaryMessage, clockFrame(2, loss))
		equal(t, recv(t, b.dgrams, "a clock block"), clockFrame(2, loss), "a clock block")
	}

	// round events: a small burst as a datagram, one too large for a datagram on a stream
	up.send(t, websocket.BinaryMessage, fxFrame(100))
	equal(t, recv(t, b.dgrams, "a small fx frame"), fxFrame(100), "a small fx frame")
	up.send(t, websocket.BinaryMessage, fxFrame(2000))
	equal(t, recv(t, b.frames, "a large fx frame"), fxFrame(2000), "a large fx frame")

	// every JSON message lands on the text stream, in the server's order
	up.send(t, websocket.TextMessage, []byte(`{"t":"meta","money":1}`))
	up.send(t, websocket.TextMessage, []byte(`{"t":"info","msg":"SHOP DENIED"}`))
	equal(t, recv(t, b.texts, "meta"), []byte(`{"t":"meta","money":1}`), "meta")
	equal(t, recv(t, b.texts, "info"), []byte(`{"t":"info","msg":"SHOP DENIED"}`), "info")

	// upstream, byte for byte: the input as a datagram, the rest on streams
	in := []byte(`{"t":"in","yaw":0.5,"st":2}`)
	if err := b.sess.SendDatagram(in); err != nil {
		t.Fatal(err)
	}
	equal(t, recv(t, up.got, "the input"), in, "the input")
	for _, msg := range []string{`{"t":"join","name":"test"}`, `{"t":"respawn"}`} {
		str, err := b.sess.OpenUniStreamSync(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		str.Write([]byte(msg))
		str.Close()
		equal(t, recv(t, up.got, msg), []byte(msg), "a message from the browser")
	}

	// snapshots sent at the server's cadence all arrive, in order
	for i := uint32(3); i < 15; i++ {
		up.send(t, websocket.BinaryMessage, snapshotFrame(i, 1500))
		time.Sleep(30 * time.Millisecond)
	}
	for i := uint32(3); i < 15; i++ {
		if got := tickOf(recv(t, b.frames, "a snapshot")); got != i {
			t.Fatalf("snapshots arrive out of order or lost: got tick %d, want %d", got, i)
		}
	}

	// the browser goes quiet on its way back: the proxy sees no acknowledgment
	b.gate.shut.Store(true)
	up.send(t, websocket.BinaryMessage, snapshotFrame(15, 4000))
	if got := tickOf(recv(t, b.frames, "the first snapshot of the burst")); got != 15 {
		t.Fatalf("the first snapshot of the burst is tick %d, want 15", got)
	}
	time.Sleep(200 * time.Millisecond) // it is on the wire now, and nothing acknowledges it
	for i := uint32(16); i < 25; i++ {
		up.send(t, websocket.BinaryMessage, snapshotFrame(i, 4000))
	}
	// each of them replaced the last one waiting: 8 of a window's 15 snapshots were dropped,
	// and each of the eight is the proxy asking the server for whole rows next
	quiet(t, b.frames, "a snapshot")
	for range 8 {
		equal(t, recv(t, up.got, "the resync a dropped snapshot asks for"),
			[]byte(resyncMessage), "the proxy's own message")
	}
	const dropped = uint16(10000 * 8 / snapsPerWindow)

	// clock sends `n` clock blocks and reads what each says in `loss`: `before`
	// until the window closes on the `closeAt`-th clock-bearing frame, `after`
	// from then on
	tick := 25 // every frame the server sent counts, the dropped ones too
	clock := func(n, closeAt int, before, after uint16) {
		t.Helper()
		for range n {
			tick++
			want := before
			if tick >= closeAt {
				want = after
			}
			up.send(t, websocket.BinaryMessage, clockFrame(uint32(tick), 0))
			if got := lossOf(recv(t, b.dgrams, "a clock block")); got != want {
				t.Fatalf("clock-bearing frame %d reads loss %d, want %d", tick, got, want)
			}
		}
	}
	// the 30th frame closes the window that lost 8
	clock(17, windowTicks, 0, dropped)
	quiet(t, b.frames, "a snapshot")

	// the browser is heard again: the newest one goes once the first is acknowledged
	b.gate.shut.Store(false)
	if got := tickOf(recv(t, b.frames, "the newest snapshot")); got != 24 {
		t.Fatalf("after the burst the snapshot that went out is tick %d, want the newest (24)", got)
	}
	quiet(t, b.frames, "another snapshot")

	// the next window closes clean
	clock(21, 2*windowTicks, dropped, 0)

	// the browser leaves: the websocket goes down with the session
	b.sess.CloseWithError(0, "test over")
	select {
	case <-up.gone:
	case <-time.After(10 * time.Second):
		t.Fatal("the websocket is still open 10 s after the session closed")
	}
	// and the session's line says what became of its snapshots
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(log.String(), "15 snapshots, 8 dropped (0 reset), 8 resyncs") {
		if time.Now().After(deadline) {
			t.Fatalf("no session line with the tally; the log reads:\n%s", log)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// A snapshot the proxy drops was built by the server, and the server's rows
// are measured against the frame before them: unless it is told, every frame it
// builds next is a delta against a state the pilot does not hold. Both ways of
// dropping tell it - a reset, and a waiting frame giving way to a newer one -
// and a snapshot that goes out tells nothing.
func TestADroppedSnapshotAsksTheServerForWholeRows(t *testing.T) {
	log := &syncBuffer{}
	std.SetOutput(log)
	t.Cleanup(func() { std.SetOutput(os.Stdout) })

	up := newUpstream(t)
	b := openBrowser(t, startProxy(t, up.url))
	resync := []byte(resyncMessage)

	// the browser acknowledges nothing from here on
	b.gate.shut.Store(true)
	up.send(t, websocket.BinaryMessage, snapshotFrame(1, 40_000))
	if got := tickOf(recv(t, b.frames, "the first snapshot")); got != 1 {
		t.Fatalf("the first snapshot is tick %d, want 1", got)
	}
	time.Sleep(200 * time.Millisecond) // it is on the wire, and nothing acknowledges it

	// a smaller frame behind it lands sooner: the one on the wire is reset
	up.send(t, websocket.BinaryMessage, snapshotFrame(2, 3000))
	equal(t, recv(t, up.got, "the resync a reset asks for"), resync, "the proxy's own message")
	if got := tickOf(recv(t, b.frames, "the snapshot behind the reset")); got != 2 {
		t.Fatalf("the snapshot behind the reset is tick %d, want 2", got)
	}
	time.Sleep(200 * time.Millisecond)

	// one more of that size fits beside it
	up.send(t, websocket.BinaryMessage, snapshotFrame(3, 3000))
	if got := tickOf(recv(t, b.frames, "the third snapshot")); got != 3 {
		t.Fatalf("the third snapshot is tick %d, want 3", got)
	}
	time.Sleep(200 * time.Millisecond)

	// a third does not: it waits, and each frame behind it takes its place
	up.send(t, websocket.BinaryMessage, snapshotFrame(4, 3000))
	up.send(t, websocket.BinaryMessage, snapshotFrame(5, 3000))
	up.send(t, websocket.BinaryMessage, snapshotFrame(6, 3000))
	equal(t, recv(t, up.got, "the resync for the frame 5 replaced"), resync, "the proxy's own message")
	equal(t, recv(t, up.got, "the resync for the frame 6 replaced"), resync, "the proxy's own message")
	quiet(t, b.frames, "a snapshot")

	// the browser is heard again: the newest one goes, and nothing is asked for it
	b.gate.shut.Store(false)
	if got := tickOf(recv(t, b.frames, "the newest snapshot")); got != 6 {
		t.Fatalf("the snapshot that went out is tick %d, want the newest (6)", got)
	}
	quiet(t, b.frames, "another snapshot")
	quiet(t, up.got, "a resync")

	// and the session's line counts the two ways of dropping and what each asked
	b.sess.CloseWithError(0, "test over")
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(log.String(), "4 snapshots, 3 dropped (1 reset), 3 resyncs") {
		if time.Now().After(deadline) {
			t.Fatalf("no session line with the tally; the log reads:\n%s", log)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// Two snapshots on the wire can both owe more than the frame waiting behind them,
// and the policy gives up on the pair in one pass. Each is a frame the server built
// and the pilot will never decode, so each is asked for on its own.
func TestEachResetSnapshotIsItsOwnResync(t *testing.T) {
	log := &syncBuffer{}
	std.SetOutput(log)
	t.Cleanup(func() { std.SetOutput(os.Stdout) })

	up := newUpstream(t)
	b := openBrowser(t, startProxy(t, up.url))
	resync := []byte(resyncMessage)

	// the browser acknowledges nothing from here on
	b.gate.shut.Store(true)
	up.send(t, websocket.BinaryMessage, snapshotFrame(1, 3000))
	if got := tickOf(recv(t, b.frames, "the first snapshot")); got != 1 {
		t.Fatalf("the first snapshot is tick %d, want 1", got)
	}
	time.Sleep(200 * time.Millisecond)
	// the second fits beside the first, within the budget
	up.send(t, websocket.BinaryMessage, snapshotFrame(2, 3000))
	if got := tickOf(recv(t, b.frames, "the second snapshot")); got != 2 {
		t.Fatalf("the second snapshot is tick %d, want 2", got)
	}
	time.Sleep(200 * time.Millisecond)

	// a smaller frame behind the pair: each of them still owes more than it
	up.send(t, websocket.BinaryMessage, snapshotFrame(3, 2000))
	equal(t, recv(t, up.got, "the resync for the first reset"), resync, "the proxy's own message")
	equal(t, recv(t, up.got, "the resync for the second reset"), resync, "the proxy's own message")
	if got := tickOf(recv(t, b.frames, "the snapshot behind the two resets")); got != 3 {
		t.Fatalf("the snapshot behind the two resets is tick %d, want 3", got)
	}
	quiet(t, up.got, "a resync for the frame that went out")

	// and the session's line counts the pair twice over. The browser is heard
	// again first: while the gate is shut its goodbye is dropped with the rest
	b.gate.shut.Store(false)
	b.sess.CloseWithError(0, "test over")
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(log.String(), "3 snapshots, 2 dropped (2 reset), 2 resyncs") {
		if time.Now().After(deadline) {
			t.Fatalf("no session line with the tally; the log reads:\n%s", log)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestSiteAndKillStream(t *testing.T) {
	up := newUpstream(t)
	addr := startProxy(t, up.url)
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}
	get := func(path string) (*http.Response, string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+addr+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		return resp, string(body)
	}

	// the page and its files, each to be revalidated rather than cached
	resp, body := get("/")
	if resp.StatusCode != http.StatusOK || body != page {
		t.Fatalf("the page: %d, %q", resp.StatusCode, body)
	}
	if got := resp.Header.Get("Cache-Control"); got != "no-cache" {
		t.Fatalf("the page is cached `%s`, want `no-cache`", got)
	}
	resp, body = get("/static/bundle.js")
	if resp.StatusCode != http.StatusOK || body != "console.log('MECH')" {
		t.Fatalf("the bundle: %d, %q", resp.StatusCode, body)
	}
	if got := resp.Header.Get("Cache-Control"); got != "no-cache" {
		t.Fatalf("the bundle is cached `%s`, want `no-cache`", got)
	}
	if resp, _ := get("/static/missing.js"); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("a file that is not there reads %d, want 404", resp.StatusCode)
	}

	// the kill stream passes through event by event
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+addr+"/events/kills", nil)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if got := resp.Header.Get("Content-Type"); got != "text/event-stream" {
		t.Fatalf("the kill stream is `%s`, want `text/event-stream`", got)
	}
	if got := resp.Header.Get("X-Accel-Buffering"); got != "no" {
		t.Fatalf("X-Accel-Buffering is %q, want `no`", got)
	}
	// the first event is on the wire while the server still holds the second
	lines := bufio.NewReader(resp.Body)
	first, err := lines.ReadString('\n')
	if err != nil || first != ": mech kills\n" {
		t.Fatalf("the kill stream's first line is %q (%v), want the comment that says it is open", first, err)
	}
	close(up.kill)
	blank, err := lines.ReadString('\n')
	if err != nil || blank != "\n" {
		t.Fatalf("the end of the comment is %q (%v), want an empty line", blank, err)
	}
	second, err := lines.ReadString('\n')
	if err != nil || second != "data: {\"type\":\"killed\"}\n" {
		t.Fatalf("the kill stream's kill is %q (%v)", second, err)
	}
}
