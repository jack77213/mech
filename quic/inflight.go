package main

import (
	"sync"

	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/qlog"
	"github.com/quic-go/quic-go/qlogwriter"
)

// inflight is what the peer has acknowledged, stream by stream, read off the
// QUIC connection's own record of its packets.
//
// quic-go hands its tracer every packet it sends, every acknowledgment it
// receives and every packet it declares lost. A stream's bytes are in flight
// from the packet that carried them until that packet is acknowledged, so the
// account keeps, per watched stream, the bytes in the packets the peer has not
// acknowledged yet. A packet declared lost leaves the books: the stream data it
// carried comes back in another packet, and that packet is counted when it is
// sent, so every byte is counted once. A stream is done once its final size (the
// offset its FIN ends at) is known and acknowledged in full, and the session
// takes it out of the books then.
//
// The tracer's callbacks run on the connection's own goroutines. The account
// only keeps the books and wakes the session; it never calls back into QUIC.
type inflight struct {
	mu      sync.Mutex
	streams map[quic.StreamID]*streamBytes
	packets map[qlog.PacketNumber][]span
	wake    func() // called once an acknowledgment moved a watched stream
}

// streamBytes is one watched stream's books. `frame` is the payload the
// session put on it, `atLeast` that plus the byte tagging the stream: the size
// the writer knows of before the FIN goes out, without the stream's own
// header. `size` is the final size once the FIN has been sent, zero until
// then.
type streamBytes struct {
	frame, atLeast, size, acked int64
}

// span is what one packet carried for one stream.
type span struct {
	id quic.StreamID
	n  int64
}

func newInflight() *inflight {
	return &inflight{
		streams: make(map[quic.StreamID]*streamBytes),
		packets: make(map[qlog.PacketNumber][]span),
	}
}

// AddProducer hands the connection its recorder. Every producer of the
// connection (QUIC, HTTP/3) sees the same books.
func (a *inflight) AddProducer() qlogwriter.Recorder { return recorder{a} }

type recorder struct{ a *inflight }

func (r recorder) RecordEvent(ev qlogwriter.Event) { r.a.record(ev) }
func (r recorder) Close() error                    { return nil }

// watch starts counting a stream the session is about to write `frame` payload bytes to.
func (a *inflight) watch(id quic.StreamID, frame int64) {
	a.mu.Lock()
	a.streams[id] = &streamBytes{frame: frame, atLeast: frame + 1}
	a.mu.Unlock()
}

// forget stops counting a stream: a reset one has nothing left to wait for, and
// one the browser acknowledged in full nothing left to count.
func (a *inflight) forget(id quic.StreamID) {
	a.mu.Lock()
	delete(a.streams, id)
	a.mu.Unlock()
}

// outstanding is how many of the stream's payload bytes the peer has not
// acknowledged. The stream's own header is not counted: two frames of the same
// length compare equal whether or not the header has been sent yet.
func (a *inflight) outstanding(id quic.StreamID) int64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	sb := a.streams[id]
	if sb == nil {
		return 0
	}
	return min(max(sb.size, sb.atLeast)-sb.acked, sb.frame)
}

// done reports whether the peer acknowledged the whole stream.
func (a *inflight) done(id quic.StreamID) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	sb := a.streams[id]
	return sb != nil && sb.size > 0 && sb.acked >= sb.size
}

// setWake names the function to call after an acknowledgment freed bytes.
func (a *inflight) setWake(wake func()) {
	a.mu.Lock()
	a.wake = wake
	a.mu.Unlock()
}

func (a *inflight) record(ev qlogwriter.Event) {
	var freed bool
	a.mu.Lock()
	switch e := ev.(type) {
	case qlog.PacketSent:
		for _, f := range e.Frames {
			sf, ok := f.Frame.(*qlog.StreamFrame)
			if !ok {
				continue
			}
			sb := a.streams[sf.StreamID]
			if sb == nil {
				continue
			}
			if sf.Fin {
				sb.size = max(sb.size, sf.Offset+sf.Length)
			}
			a.packets[e.Header.PacketNumber] = append(a.packets[e.Header.PacketNumber], span{sf.StreamID, sf.Length})
		}
	case qlog.PacketReceived:
		for _, f := range e.Frames {
			af, ok := f.Frame.(*qlog.AckFrame)
			if !ok {
				continue
			}
			freed = a.acknowledge(af.AckRanges) || freed
		}
	case qlog.PacketLost:
		delete(a.packets, e.Header.PacketNumber)
	}
	wake := a.wake
	a.mu.Unlock()
	if freed && wake != nil {
		wake()
	}
}

// acknowledge credits the streams carried by the acknowledged packets. An
// acknowledgment names packet numbers, including ones already credited or
// given up for lost: both have left the books, so a second credit cannot happen.
func (a *inflight) acknowledge(ranges []qlog.AckRange) bool {
	var freed bool
	for _, r := range ranges {
		for pn := r.Smallest; pn <= r.Largest; pn++ {
			for _, s := range a.packets[pn] {
				if sb := a.streams[s.id]; sb != nil {
					sb.acked += s.n
					freed = true
				}
			}
			delete(a.packets, pn)
		}
	}
	return freed
}
