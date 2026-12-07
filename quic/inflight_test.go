package main

import (
	"testing"

	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/qlog"
)

// sent is the tracer's record of a packet going out.
func sent(pn qlog.PacketNumber, frames ...*qlog.StreamFrame) qlog.PacketSent {
	ev := qlog.PacketSent{Header: qlog.PacketHeader{PacketNumber: pn}}
	for _, f := range frames {
		ev.Frames = append(ev.Frames, qlog.Frame{Frame: f})
	}
	return ev
}

// sentOn is one packet carrying a stream's bytes from `offset` on, ending the stream if `fin`.
func sentOn(pn qlog.PacketNumber, id quic.StreamID, offset int64, n int64, fin bool) qlog.PacketSent {
	return sent(pn, &qlog.StreamFrame{StreamID: id, Offset: offset, Length: n, Fin: fin})
}

// acknowledged is the tracer's record of the peer acknowledging a range of packets.
func acknowledged(from, to qlog.PacketNumber) qlog.PacketReceived {
	return qlog.PacketReceived{Frames: []qlog.Frame{{Frame: &qlog.AckFrame{
		AckRanges: []qlog.AckRange{{Smallest: from, Largest: to}},
	}}}}
}

func lost(pn qlog.PacketNumber) qlog.PacketLost {
	return qlog.PacketLost{Header: qlog.PacketHeader{PacketNumber: pn}}
}

func TestInflightFollowsThePackets(t *testing.T) {
	acc := newInflight()
	woken := 0
	acc.setWake(func() { woken++ })
	const id = 6
	acc.watch(id, 1000)
	if got := acc.outstanding(id); got != 1000 {
		t.Fatalf("before anything is sent: outstanding = %d, want the 1000 bytes the writer knows of", got)
	}

	// two packets carry the stream; the second one ends it
	acc.record(sentOn(10, id, 0, 600, false))
	acc.record(sentOn(11, id, 600, 410, true))
	if got := acc.outstanding(id); got != 1000 {
		t.Fatalf("both packets out: outstanding = %d, want the 1000 bytes of payload (the 10 of header are not counted)", got)
	}
	if acc.done(id) {
		t.Fatal("done before anything was acknowledged")
	}

	// the first packet acknowledged
	acc.record(acknowledged(10, 10))
	if got := acc.outstanding(id); got != 410 {
		t.Fatalf("first packet acknowledged: outstanding = %d, want 410", got)
	}
	if woken != 1 {
		t.Fatalf("woken %d times, want once per acknowledgment", woken)
	}

	// the second packet is lost: its bytes stay in flight until the copy that
	// replaces them is acknowledged
	acc.record(lost(11))
	if got := acc.outstanding(id); got != 410 {
		t.Fatalf("second packet lost: outstanding = %d, want 410", got)
	}
	acc.record(sentOn(12, id, 600, 410, true))

	// an acknowledgment that reaches the lost packet credits nothing: its bytes left the books when it was lost
	acc.record(acknowledged(10, 11))
	if got := acc.outstanding(id); got != 410 {
		t.Fatalf("lost packet acknowledged late: outstanding = %d, want 410", got)
	}
	if woken != 1 {
		t.Fatalf("woken %d times, want 1: nothing moved", woken)
	}

	// the retransmission acknowledged: the stream is done
	acc.record(acknowledged(12, 12))
	if got := acc.outstanding(id); got != 0 || !acc.done(id) {
		t.Fatalf("retransmission acknowledged: outstanding = %d, done = %t", got, acc.done(id))
	}

	// a stream nobody watches is not counted
	acc.record(sentOn(13, 8, 0, 50, true))
	if got := acc.outstanding(8); got != 0 {
		t.Fatalf("unwatched stream: outstanding = %d, want 0", got)
	}

	// a reset stream is forgotten whole
	acc.watch(10, 900)
	acc.record(sentOn(14, 10, 0, 900, true))
	acc.forget(10)
	if got := acc.outstanding(10); got != 0 || acc.done(10) {
		t.Fatalf("forgotten stream: outstanding = %d, done = %t", got, acc.done(10))
	}
	acc.record(acknowledged(14, 14))
	if woken != 2 {
		t.Fatalf("woken %d times, want 2: a forgotten stream moves nothing", woken)
	}
}
