// The session and the clock: connect, dispatch every frame the server sends,
// measure the round trip, and hand the picture to the view.
//
// No bytes are decoded here - `wire` reads the envelope, `rows` the layouts,
// `view` owns the state - so this file is the object the app talks to: the JSON
// messages, the ack that goes back on the input, and the smoothed RTT / TPS / loss
// the HUD draws.
//
// The server is reached through a WebTransport session (`docs/dev/webtransport.md`):
// a proxy on the far end turns the server's websocket into datagrams and streams.
// What rides what is the proxy's choice; this file only reads the first byte of
// every stream to know which of the two kinds it is.

import { TICK_HZ } from '../core/config.js';
import { CLOCK, decodeFx, isFxFrame, isPingFrame, readClock, setBuffer } from './wire.js';
import { View } from './view.js';

// The first byte of every stream from the proxy: one binary frame that ends
// with its stream, or the one long stream of JSON messages, each behind a
// 4-byte big-endian length.
const STREAM_FRAME = 1;
const STREAM_TEXT = 2;

// A pull of hot smoke is an edge on the input (`q`), and the input is a
// datagram: one that is lost takes the edge with it. The pull is therefore
// repeated on this many inputs in a row; the server latches the edge and eats
// it on the tick it is seen, and a repeated one meets the cooldown.
const SMOKE_REPEAT = 3;

const encoder = new TextEncoder();
const decoder = new TextDecoder();
const EMPTY = new Uint8Array(0);

// Towns travel as changes - `{ i, owner, progress }`, indexed by the town's place in
// the init payload's own list - because the places and the names never change and
// only a town being fought over moves its bar (`Netcode.meta_payload`).  The merged
// list is what the HUD and the minimap read, so they read it as they always have.
function mergeTowns(client, msg) {
  if (!Array.isArray(msg.towns)) return;
  for (const t of msg.towns) {
    const home = client.init?.towns?.[t.i] || {};
    client.towns[t.i] = {
      x: home.x, z: home.z, name: home.name, owner: t.owner, progress: t.progress,
    };
  }
  msg.towns = client.towns;
}

export class Client {
  constructor(url) {
    this.url = url;
    this.wt = null;             // the WebTransport session
    this.view = new View();
    this.meta = null;
    this.towns = [];            // the town list, merged out of the changes meta carries
    this.init = null;
    this.onFx = null;
    this.onMessage = null;
    this.echo = -1;             // the `st` the server last echoed: RTT is timed
                                // from the moment that value first went out
    this.lastAckSent = -1;
    this.ackSentAt = 0;
    this.rttMs = NaN;           // smoothed round trip, ms (see `_clock`)
    this.tps = 0;               // the server's own tick rate, last second
    this.loss = 0;              // % of this pilot's snapshots that did not
                                // reach him, last second (a hold reads 100)
    this.lastSnap = -1;         // tick of the newest snapshot: a clock block
                                // arriving well after one means a hold
    this.held = false;          // the server is only sending clock blocks
    this.ready = false;
    this.over = false;          // the session has ended: every read fails from here,
                                // and `closed` is what reports it
    this.opened = null;         // resolves `connect` on `init`
    this.datagrams = null;      // the session's datagram writer, held for its life
    this.inputWriting = false;  // the datagram writer has an input it has not confirmed...
    this.inputWaiting = null;   // ...and the newest input held until it does
    this.inputsDead = false;    // the datagram writer failed: the session is over
    this.smokeLeft = 0;         // inputs still to send the smoke edge on
    this.leftOut = false;       // a snapshot came before `init` could be applied
  }

  // The picture, by the names the rest of the client already reads.
  get entities() { return this.view.entities; }
  get projectiles() { return this.view.projectiles; }
  get smoke() { return this.view.smoke; }
  get smokeBy() { return this.view.smokeBy; }
  get contacts() { return this.view.contacts; }
  get seq() { return this.view.seq; }
  get tick() { return this.view.tick; }

  connect() {
    return new Promise((resolve, reject) => {
      this.opened = resolve;
      const wt = new WebTransport(this.url);
      this.wt = wt;
      // however the session ends, the client is off the wire; a session that
      // ends before `init` arrived is a connection that failed
      wt.closed.then(
        () => { this.over = true; this.ready = false; reject(new Error('WebTransport session closed')); },
        (e) => { this.over = true; this.ready = false; reject(e); },
      );
      // a page that goes away takes its session with it: the proxy takes the
      // pilot off the field when it sees the session close
      if (typeof addEventListener === 'function') {
        addEventListener('pagehide', (e) => {
          if (e.persisted) return; // parked in the back/forward cache, to come back
          this.over = true;
          this.ready = false;
          wt.close().catch(() => { /* the session was over already */ });
        });
      }
      wt.ready.then(() => {
        this.datagrams = wt.datagrams.writable.getWriter();
        this.readDatagrams();
        this.readStreams();
      }, reject);
    });
  }

  /// The `st` to put in this frame's input: the newest tick seen. The input
  /// is stamped with it as it leaves (`writeInput`), which is the moment the
  /// round trip starts.
  ack() {
    return this.tick;
  }

  send(obj) {
    if (!this.ready) return;
    if (obj.t !== 'in') {
      this.sendReliable(encoder.encode(JSON.stringify(obj)));
      return;
    }
    if (this.inputsDead) return;
    // The input is level state and goes as a datagram, one write at a time:
    // while the writer has one, the next input replaces the one waiting
    // rather than queueing behind it.
    if (this.inputWriting) {
      // The input is level state, so the one waiting stands in for this one -
      // except the smoke edge, which is an event: a pull still waiting rides
      // this input out.
      this.inputWaiting = obj.q || !this.inputWaiting?.q ? obj : { ...obj, q: true };
      return;
    }
    this.writeInput(obj);
  }

  // Everything but the input is rare and has to arrive: a stream of its own,
  // which the proxy hands to the server as one message.
  sendReliable(bytes) {
    this.wt.createUnidirectionalStream()
      .then(async (stream) => {
        const writer = stream.getWriter();
        await writer.write(bytes);
        await writer.close();
      })
      .catch(() => { /* the session ended: `closed` has let the client off the wire */ });
  }

  // resync tells the server a snapshot it built was never applied here, so the
  // rows its next one is measured against are not what this client holds: the
  // server sends whole rows next (`Net/Server.cs`, `SnapshotView.resync`).
  resync() {
    this.send({ t: 'resync' });
  }

  // writeInput hands one input to the datagram writer. An input carries the
  // tick of the moment it leaves, and a tick is timestamped the first time it
  // leaves: that is when its round trip starts, whatever held the input back.
  // A pull of hot smoke is repeated on the next inputs, counted as they leave:
  // one that never left is no repeat.
  writeInput(obj) {
    if (obj.q) {
      this.smokeLeft = SMOKE_REPEAT - 1;
    } else if (this.smokeLeft > 0) {
      this.smokeLeft -= 1;
      obj = { ...obj, q: true };
    }
    obj.st = this.tick;
    if (obj.st !== this.lastAckSent) {
      this.lastAckSent = obj.st;
      this.ackSentAt = performance.now();
    }
    this.inputWriting = true;
    this.datagrams.write(encoder.encode(JSON.stringify(obj)))
      .then(() => {
        // the writer is free: the newest input that was held back goes out
        this.inputWriting = false;
        if (!this.inputWaiting) return;
        const next = this.inputWaiting;
        this.inputWaiting = null;
        this.writeInput(next);
      }, () => { this.inputsDead = true; });
  }

  async readDatagrams() {
    const reader = this.wt.datagrams.readable.getReader();
    for (;;) {
      const { value, done } = await reader.read().catch(() => ({ done: true }));
      if (done) return;
      this._frame(value);
    }
  }

  // Every stream is read on its own: the text stream never ends, and a
  // snapshot must not wait behind it.
  async readStreams() {
    try {
      for await (const stream of this.wt.incomingUnidirectionalStreams) {
        this.readStream(stream.getReader()).catch((e) => {
          // Every read fails once the session is over, and `closed` reports that.
          // Before it, a frame this client could not read is an error: it leaves
          // here uncaught, and the page puts it on its error line (`index.html`).
          if (!this.over) throw e;
        });
      }
    } catch {
      // the session ended
    }
  }

  // readStream files one stream by the byte it opens with.
  async readStream(reader) {
    const first = await reader.read().catch(() => null);
    if (!first || first.done) return;
    const [tag] = first.value;
    const rest = first.value.subarray(1);
    if (tag === STREAM_TEXT) await this.readText(reader, rest);
    else if (tag === STREAM_FRAME) await this.readFrame(reader, rest);
  }

  // readFrame collects one binary frame, which ends with its stream. A stream
  // the proxy reset carried no frame: that snapshot was dropped, and the proxy
  // has told the server, so the bytes that did arrive stay with the stream.
  async readFrame(reader, head) {
    const parts = [head];
    let size = head.byteLength;
    for (;;) {
      const next = await reader.read().catch(() => null);
      if (next === null) return;
      if (next.done) break;
      parts.push(next.value);
      size += next.value.byteLength;
    }
    const buf = new Uint8Array(size);
    let at = 0;
    for (const part of parts) {
      buf.set(part, at);
      at += part.byteLength;
    }
    this._frame(buf);
  }

  // readText splits the text stream into messages, each behind a 4-byte
  // big-endian length. `pending` is what was read and not parsed yet.
  async readText(reader, pending) {
    const take = async (n) => {
      const parts = [];
      let have = 0;
      while (have < n) {
        if (pending.byteLength === 0) {
          const { value, done } = await reader.read();
          if (done) throw new Error('text stream ended');
          pending = value;
        }
        const want = Math.min(n - have, pending.byteLength);
        parts.push(want === pending.byteLength ? pending : pending.subarray(0, want));
        pending = want === pending.byteLength ? EMPTY : pending.subarray(want);
        have += want;
      }
      if (parts.length === 1) return parts[0];
      const joined = new Uint8Array(n);
      let at = 0;
      for (const part of parts) {
        joined.set(part, at);
        at += part.byteLength;
      }
      return joined;
    };
    for (;;) {
      const head = await take(4);
      const len = new DataView(head.buffer, head.byteOffset, 4).getUint32(0);
      this._text(decoder.decode(await take(len)));
    }
  }

  // smooth the render state towards the last snapshot, and carry the rounds on
  interpolate(alpha, dt) {
    this.view.interpolate(alpha, dt);
  }

  // One JSON message off the text stream.
  _text(text) {
    const msg = JSON.parse(text);
    if (msg.t === 'init') {
      this.init = msg;
      // Older servers omit the declaration; their high flag bits stay
      // ordinary direct-only rows.
      this.view.datalink = msg.datalink === 1;
      this.ready = true;
      // a snapshot that came before this was left out: its rows, and the rows of
      // every frame behind it, are measured against frames this client never
      // applied
      if (this.leftOut) {
        this.leftOut = false;
        this.resync();
      }
      if (this.opened) {
        const opened = this.opened;
        this.opened = null;
        opened(msg);
      }
    } else if (msg.t === 'meta') {
      mergeTowns(this, msg);
      this.meta = msg;
    } else if (msg.t === 'fx') {
      if (this.onFx) this.onFx(msg.events);
    } else if (this.onMessage) {
      this.onMessage(msg);
    }
  }

  // One binary frame, whichever way it arrived. A datagram can be there before
  // `init` is. A snapshot rides a stream of its own and may complete behind a
  // newer one; a clock block rides a datagram and may land behind either. What
  // is older than what was applied last is left out, and a snapshot left out is
  // reported (`resync`): the rows of every later frame are measured against it.
  _frame(view) {
    // a datagram and a stream both hand over a typed array; the frames are
    // decoded off the buffer behind it
    let buf = view.buffer;
    if (view.byteOffset !== 0 || buf.byteLength !== view.byteLength) buf = view.slice().buffer;
    if (buf.byteLength < CLOCK) return;
    if (!this.ready) {
      if (!isFxFrame(buf) && !isPingFrame(buf)) this.leftOut = true;
      return;
    }
    if (isFxFrame(buf)) {
      const evs = decodeFx(buf);
      if (this.onFx) this.onFx(evs);
      return;
    }
    const tick = setBuffer(buf).getUint32(4, true);
    const ping = isPingFrame(buf);
    if (ping ? tick < this.tick : tick <= this.lastSnap) {
      // the snapshot of an earlier tick completed behind a newer one, whose
      // rows were measured against it
      if (!ping) this.resync();
      return;
    }
    this._snapshot(buf);
  }

  _snapshot(buf) {
    const dv = setBuffer(buf);
    this._clock(dv);
    // A clock block (16 B) is what every non-snapshot tick carries, and the only
    // thing a jammed connection gets: the clock moves, the field does not.
    // Everything the client had - entities, projectiles, smoke, contacts - stays
    // exactly as it was, and the ack it sends back is how the server learns it can
    // resume.  A *run* of them with no snapshot in between is a hold - the server
    // is skipping snapshots on purpose - and that is what the HUD colours.  A
    // healthy link gets one every second tick, so four clocks in a row is already
    // past the cadence.
    if (isPingFrame(buf)) {
      if (this.lastSnap >= 0 && this.tick - this.lastSnap > 4) this.held = true;
      return;
    }
    // A snapshot measured against a frame this client never applied carries
    // delta rows with no row here to land on: it is left out whole - the clock
    // above still moved - and reported, so the next one is whole rows. One whose
    // rows all land is a frame behind at most, and goes in as it is.
    if (!this.view.appliable(buf)) {
      this.resync();
      return;
    }
    this.held = false;
    this.lastSnap = this.tick;
    this.view.absorb(buf);
  }

  // The clock block every binary frame starts with: tick, the echo of our own
  // ack, the server's tick rate and this pilot's loss.  Reading it is also where
  // the round trip is measured.
  _clock(dv) {
    const c = readClock(dv);
    this.view.tick = c.tick;
    this.echo = c.echo;
    this.tps = c.tps;
    this.loss = c.loss;
    if (this.echo === this.lastAckSent && this.echo >= 0) {
      // `(the moment that ack first went out -> now)` is the round trip plus one
      // quantization: the server reads the ack as it arrives but can only echo
      // it on its *next* frame, i.e. a wait uniform over one tick, half of it on
      // average (our own side adds nothing - the stamp is taken as the input goes
      // out).  So half a tick comes back off.  The sample may still be slightly
      // negative on a link faster than that, which is fine: it is smoothed signed
      // and clamped where it is drawn.
      const sample = performance.now() - this.ackSentAt - 500 / TICK_HZ;
      if (Number.isNaN(this.rttMs)) this.rttMs = sample;
      else this.rttMs += (sample - this.rttMs) * 0.15;
    }
  }
}
