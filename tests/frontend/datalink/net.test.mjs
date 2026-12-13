import test from 'node:test';
import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';

import { Client } from '../../../frontend/src/net/client.js';
import { CLASSES, PROJ_TARGET_LINK, ROUND, ROWS, TARGET_LINK } from '../../../frontend/src/net/rows.js';
import { View } from '../../../frontend/src/net/view.js';
import { BANK_STEPS, CLOCK, HEADER, preamble, PROJ_STRIDE } from '../../../frontend/src/net/wire.js';

const SIZE = { u8: 1, u16: 2, u32: 4, f32: 4 };

function fieldOffset(cls, name) {
  let off = 0;
  for (const f of CLASSES[cls].fields) {
    if (f[0] === name) return off;
    off += SIZE[f[1]] * (f[2] || 1);
  }
  throw new Error(`missing field ${name}`);
}

// One class block, every row whole: the preamble (the key count and one scale per
// column - unused by a key row), then the whole rows behind it.
function writeBlock(dv, off, cls, rows, seed = {}) {
  // an empty class has no block at all: the header's count alone says so, and the
  // reader skips it without looking for a preamble
  if (rows.length === 0) return off;
  const table = CLASSES[cls];
  dv.setUint16(off, rows.length, true);
  off += 2;
  for (let c = 0; c < table.cols; c++, off += 4) dv.setFloat32(off, 0, true);
  for (const row of rows) off = writeRow(dv, off, cls, row, seed);
  return off;
}

// One whole row: the `id`, then the class's fields in their order.
function writeRow(dv, off, cls, row, seed = {}) {
  const table = CLASSES[cls];
  dv.setUint32(off, row.id, true);
  off += 4;
  for (const f of table.fields) {
    const size = SIZE[f[1]];
    const count = f[2] || 1;
    for (let k = 0; k < count; k++) {
      const value = row[f[0]] ?? seed[f[0]];
      const v = Array.isArray(value) ? value[k] : value;
      if (v === undefined) continue;
      const at = off + k * size;
      if (f[1] === 'u8') dv.setUint8(at, v);
      else if (f[1] === 'i8') dv.setInt8(at, v);
      else if (f[1] === 'u16') dv.setUint16(at, v, true);
      else if (f[1] === 'u32') dv.setUint32(at, v, true);
      else dv.setFloat32(at, v, true);
    }
    off += size * count;
  }
  return off;
}

// an empty block writes nothing at all, not even a preamble
const blockBytes = (n, cls) => (n === 0 ? 0
  : preamble(cls.cols) + n * cls.bytes);

function snapshot({ mech = [], apc = [], projectiles = [], tick = 30 } = {}) {
  // every row in these frames is a key row, so a block is its preamble plus whole
  // rows (`Net/RowCodec.cs`)
  const bytes = HEADER + blockBytes(mech.length, CLASSES[0]) + blockBytes(apc.length, CLASSES[1])
    + blockBytes(projectiles.length, ROUND);
  const buf = new ArrayBuffer(bytes);
  const dv = new DataView(buf);
  dv.setUint32(0, 0x4d454348, true); // MECH, as Netcode.cs writes it
  dv.setUint32(4, tick, true);
  dv.setUint16(CLOCK, mech.length, true);
  dv.setUint16(CLOCK + 2, apc.length, true);
  dv.setUint16(CLOCK + 10, projectiles.length, true);
  let off = HEADER;
  off = writeBlock(dv, off, 0, mech, { etype: 3, faction: 1 });
  off = writeBlock(dv, off, 1, apc, { etype: 4, faction: 1 });
  if (projectiles.length > 0) {
    dv.setUint16(off, projectiles.length, true);   // every round row is a key
    dv.setFloat32(off + 2, 0, true);               // pos column scale
    dv.setFloat32(off + 6, 0, true);               // vel column scale
    off += preamble(ROUND.cols);
  }
  for (const p of projectiles) {
    dv.setUint32(off, p.id, true);
    dv.setUint8(off + 4, p.kind ?? 2);
    dv.setUint8(off + 5, p.wid ?? 9);
    dv.setUint8(off + 6, p.faction ?? 1);
    dv.setUint8(off + 7, p.flags ?? 0);
    dv.setFloat32(off + 8, p.x ?? 0, true);
    dv.setFloat32(off + 12, p.y ?? 0, true);
    dv.setFloat32(off + 16, p.z ?? 0, true);
    dv.setFloat32(off + 20, p.vx ?? 0, true);
    dv.setFloat32(off + 24, p.vy ?? 0, true);
    dv.setFloat32(off + 28, p.vz ?? 0, true);
    dv.setInt8(off + 32, p.roll ?? 0);
    off += PROJ_STRIDE;
  }
  assert.equal(off, buf.byteLength);
  return buf;
}

// A frame of residual rows (`Net/RowCodec.cs`): what the server writes for a pilot
// it has already shown something to.  The mech block carries a delta row for each
// id in `deltas` - the id behind a mask that names no field, so the row is the
// width of the mask alone - then the whole rows in `keys`; the round block, behind
// the classes, a delta row for each id in `rounds`.
function residual({ tick = 30, deltas = [], keys = [], rounds = [] } = {}) {
  const table = CLASSES[0];
  const mask = (fields) => (fields.length + 7) >> 3;
  const units = deltas.length + keys.length;
  const bytes = HEADER
    + (units > 0 ? preamble(table.cols) + deltas.length * (4 + mask(table.fields))
      + keys.length * table.bytes : 0)
    + (rounds.length > 0 ? preamble(ROUND.cols) + rounds.length * (4 + mask(ROUND.fields)) : 0);
  const dv = new DataView(new ArrayBuffer(bytes));
  dv.setUint32(0, 0x4d454348, true); // MECH, as Netcode.cs writes it
  dv.setUint32(4, tick, true);
  dv.setUint16(CLOCK, units, true);
  dv.setUint16(CLOCK + 10, rounds.length, true);
  let off = HEADER;
  if (units > 0) {
    dv.setUint16(off, keys.length, true);        // the whole rows are the last of the block
    off += preamble(table.cols);
    for (const id of deltas) {
      dv.setUint32(off, id, true);
      off += 4 + mask(table.fields);             // the mask is noughts: nothing changed
    }
    for (const row of keys) off = writeRow(dv, off, 0, row, { etype: 3, faction: 1 });
  }
  if (rounds.length > 0) {
    dv.setUint16(off, 0, true);
    off += preamble(ROUND.cols);
    for (const id of rounds) {
      dv.setUint32(off, id, true);
      off += 4 + mask(ROUND.fields);
    }
  }
  assert.equal(off, bytes);
  return dv.buffer;
}

test('row widths stay fixed and entity link follows the init capability', () => {
  assert.deepEqual(ROWS, [80, 52, 32, 27, 22]);
  assert.equal(PROJ_STRIDE, 33);
  const view = new View();
  const frame = snapshot({
    mech: [{ id: 10, flags: TARGET_LINK }],
    apc: [{ id: 11, flags: TARGET_LINK }],
  });
  view.absorb(frame);
  assert.equal(view.entities.get(10).link, false);
  assert.equal(view.entities.get(11).link, false);

  view.datalink = true;
  view.absorb(frame);
  assert.equal(view.entities.get(10).link, true);
  assert.equal(view.entities.get(11).link, true);

  view.absorb(snapshot({ mech: [{ id: 10, flags: 0 }] }));
  assert.equal(view.entities.get(10).link, false, 'a cleared bit must not inherit an old link');
});

test('a round\'s bank arrives as a signed byte of 1.4 degrees', () => {
  // a round is drawn facing the track its own velocity gives, leaning the bank the
  // byte carries (`net/rounds.js`), so a row needs a velocity to have an attitude
  const frame = snapshot({
    projectiles: [
      { id: 30, kind: 4, roll: 51, vx: 300 },   // a wing 64 deg over
      { id: 31, kind: 4, roll: -32, vx: 300 },  // and one 45 deg the other way
      { id: 32, kind: 1, roll: 0, vx: 300 },    // a rocket has no aileron to lean with
    ],
  });
  const view = new View();
  view.absorb(frame);
  const [hot, cold, rocket] = view.projectiles;
  // the byte is a step of the bank, and the bank is read back off the drawn
  // attitude, so the two agree to well inside a step (1.4 deg)
  assert.ok(Math.abs(hot.roll - 51 * BANK_STEPS) < 1e-4, `bank ${hot.roll}`);
  assert.ok(Math.abs(cold.roll - (-32 * BANK_STEPS)) < 1e-4, `bank ${cold.roll}`);
  assert.ok(Math.abs(hot.roll - 72 * Math.PI / 180) < 0.02, `bank ${hot.roll}`);
  assert.equal(rocket.roll, 0);
});

test('projectile +7 bit0 decodes without touching position or velocity', () => {
  assert.equal(PROJ_TARGET_LINK, 1);
  const frame = snapshot({
    projectiles: [
      { id: 20, flags: 1, x: 10, y: 20, z: 30, vx: 40, vy: 50, vz: 60 },
      { id: 21, flags: 0xfe, x: 70, y: 80, z: 90 },
    ],
  });
  const view = new View();
  view.absorb(frame);
  assert.equal(view.projectiles[0].link, false);
  view.datalink = true;
  view.absorb(frame);
  assert.deepEqual(view.projectiles.map((p) => p.link), [true, false]);
  assert.deepEqual(
    [view.projectiles[0].x, view.projectiles[0].y, view.projectiles[0].z,
      view.projectiles[0].vx, view.projectiles[0].vy, view.projectiles[0].vz],
    [10, 20, 30, 40, 50, 60]);
  assert.deepEqual(
    [view.projectiles[1].x, view.projectiles[1].y, view.projectiles[1].z],
    [70, 80, 90]);
});

test('an id past 65535 stays its own row: ids are minted once and never recycled', () => {
  const big = 70000, twin = big + 65536;
  const view = new View();
  view.absorb(snapshot({ mech: [{ id: big, pos: [1, 0, 0] }, { id: twin, pos: [2, 0, 0] }] }));
  assert.equal(view.entities.size, 2);
  assert.equal(view.entities.get(big).tx, 1);
  assert.equal(view.entities.get(twin).tx, 2);
});

// --------------------------------------------------------------- the session
// A WebTransport session with the proxy's side fed by hand. The wire is the
// one `docs/dev/webtransport.md` describes: every stream opens with a byte
// saying whether it is one binary frame or the text channel, where each
// message sits behind a 4-byte big-endian length.
const encoder = new TextEncoder();
const decoder = new TextDecoder();
const STREAM_FRAME = 1;
const STREAM_TEXT = 2;

function textStream(messages) {
  const chunks = [new Uint8Array([STREAM_TEXT])];
  for (const m of messages) {
    const body = encoder.encode(JSON.stringify(m));
    const head = new Uint8Array(4);
    new DataView(head.buffer).setUint32(0, body.length);
    chunks.push(head, body);
  }
  return chunks;
}

function frameStream(frame) {
  return [new Uint8Array([STREAM_FRAME]), new Uint8Array(frame)];
}

function clockBlock(tick) {
  const dv = new DataView(new ArrayBuffer(CLOCK));
  dv.setUint32(0, 0x4d454350, true); // MECP
  dv.setUint32(4, tick, true);
  return new Uint8Array(dv.buffer);
}

class FakeTransport {
  constructor() {
    this.ready = Promise.resolve();
    let end;
    this.closed = new Promise((_, reject) => { end = reject; });
    this.end = end;
    this.inDatagrams = new ReadableStream({ start: (c) => { this.inDatagramsCtrl = c; } });
    this.outDatagrams = [];
    this.inStreams = new ReadableStream({ start: (c) => { this.inStreamsCtrl = c; } });
    this.outStreams = [];
    // A datagram is on the wire the moment the client hands it to the writer.
    // While `hold` is set, the writer confirms nothing until it resolves, as a
    // slow browser does.
    const writable = new WritableStream({ write: async () => { if (this.hold) await this.hold; } });
    const getWriter = writable.getWriter.bind(writable);
    writable.getWriter = () => {
      const writer = getWriter();
      const write = writer.write.bind(writer);
      writer.write = (chunk) => {
        this.outDatagrams.push(chunk);
        return write(chunk);
      };
      return writer;
    };
    this.datagrams = { readable: this.inDatagrams, writable };
    this.incomingUnidirectionalStreams = this.inStreams;
  }

  createUnidirectionalStream() {
    const chunks = [];
    this.outStreams.push(chunks);
    return Promise.resolve(new WritableStream({ write: (chunk) => chunks.push(chunk) }));
  }

  pushDatagram(frame) { this.inDatagramsCtrl.enqueue(frame); }

  // pushStream feeds one stream; `open` keeps it going, the way the text channel is.
  pushStream(chunks, open = false) {
    this.inStreamsCtrl.enqueue(new ReadableStream({
      start: (c) => {
        for (const chunk of chunks) c.enqueue(chunk);
        if (!open) c.close();
      },
    }));
  }

  // pushResetStream feeds the start of a stream and then fails it, the way the
  // proxy leaves a snapshot it reset (`session.flush` in `quic/proxy.go`).
  pushResetStream(chunks) {
    this.inStreamsCtrl.enqueue(new ReadableStream({
      start: (c) => {
        for (const chunk of chunks) c.enqueue(chunk);
        setTimeout(() => c.error(new Error('the stream was reset')), 0);
      },
    }));
  }
}

function session(t) {
  const transport = new FakeTransport();
  globalThis.WebTransport = function () { return transport; };
  t.after(() => { delete globalThis.WebTransport; });
  const client = new Client('https://test/wt');
  const connected = client.connect();
  return { transport, client, connected };
}

// what the session has had time to read
const settle = () => new Promise((resolve) => setTimeout(resolve, 0));

// the messages the client put on streams of its own, decoded
const asked = (transport) => transport.outStreams.map((chunks) => decoder.decode(chunks[0]));

test('init datalink is optional and only the value 1 enables decoding', async (t) => {
  for (const [payload, expected] of [[{ t: 'init' }, false], [{ t: 'init', datalink: 1 }, true]]) {
    const { transport, client, connected } = session(t);
    await Promise.resolve(); // `ready` settles and the readers start
    transport.pushStream(textStream([payload]), true);
    await connected;
    assert.equal(client.view.datalink, expected);
  }
});

test('a session that ends before init is a connection that failed', async (t) => {
  const { transport, connected } = session(t);
  transport.end(new Error('session over'));
  await assert.rejects(connected, /session over/);
});

test('what is older than the last snapshot applied is left out, and so is everything before init; each one left out is reported', async (t) => {
  const { transport, client, connected } = session(t);
  await Promise.resolve();
  // a frame can be there before `init` is
  transport.pushStream(frameStream(snapshot({ tick: 30, mech: [{ id: 10 }] })));
  await settle();
  assert.equal(client.ready, false);
  assert.equal(client.view.entities.size, 0);
  assert.deepEqual(asked(transport), []); // nothing is said before `init`

  transport.pushStream(textStream([{ t: 'init', datalink: 1 }]), true);
  await connected;
  await settle();
  // the one that came before `init` is reported once `init` is in: the rows of
  // every later frame are measured against frames this client never applied
  assert.deepEqual(asked(transport), ['{"t":"resync"}']);

  transport.pushStream(frameStream(snapshot({ tick: 32, mech: [{ id: 10 }] })));
  await settle();
  assert.equal(client.tick, 32);
  assert.equal(client.view.seq, 1);

  // the snapshot of the tick before completes behind the newer one, and a
  // clock block can land behind either
  transport.pushStream(frameStream(snapshot({ tick: 30, mech: [{ id: 11 }] })));
  transport.pushDatagram(clockBlock(33));
  transport.pushDatagram(clockBlock(31));
  await settle();
  assert.equal(client.tick, 33);
  assert.equal(client.view.seq, 1);
  assert.equal(client.view.entities.has(11), false);
  // the newer one was measured against it: that is reported too
  assert.deepEqual(asked(transport), ['{"t":"resync"}', '{"t":"resync"}']);

  // one newer than a clock block already applied still goes in, and nothing is
  // said for it
  transport.pushStream(frameStream(snapshot({ tick: 34, mech: [{ id: 12 }] })));
  await settle();
  assert.equal(client.tick, 34);
  assert.equal(client.view.entities.has(12), true);
  assert.equal(client.view.entities.has(10), false);
  assert.deepEqual(asked(transport), ['{"t":"resync"}', '{"t":"resync"}']);
});

test('a stream the proxy reset is no frame: its bytes stay out and the tick stays where it was', async (t) => {
  const { transport, client, connected } = session(t);
  await Promise.resolve();
  transport.pushStream(textStream([{ t: 'init', datalink: 1 }]), true);
  await connected;
  // the proxy resets a snapshot that owes more bytes than the frame waiting
  // behind it: half of it has arrived when the stream fails
  const [tag, bytes] = frameStream(snapshot({ tick: 30, mech: [{ id: 10 }] }));
  transport.pushResetStream([tag, bytes.subarray(0, bytes.byteLength / 2)]);
  await settle();
  assert.equal(client.lastSnap, -1);
  assert.equal(client.view.seq, 0);
  assert.equal(client.view.entities.size, 0);

  // the next frame arrives whole and goes in
  transport.pushStream(frameStream(snapshot({ tick: 32, mech: [{ id: 10 }] })));
  await settle();
  assert.equal(client.lastSnap, 32);
  assert.equal(client.view.entities.has(10), true);
});

test('a snapshot whose delta rows have no rows here is left out whole and reported; the clock still moves', async (t) => {
  const { transport, client, connected } = session(t);
  await Promise.resolve();
  transport.pushStream(textStream([{ t: 'init', datalink: 1 }]), true);
  await connected;
  transport.pushStream(frameStream(snapshot({ tick: 30, mech: [{ id: 10 }] })));
  await settle();
  assert.deepEqual(asked(transport), []);

  // the proxy dropped the frame in front of this one: its rows are measured against
  // a frame this client never applied, and one of them names a hull it never saw
  transport.pushStream(frameStream(residual({ tick: 32, deltas: [10, 11] })));
  await settle();
  assert.equal(client.tick, 32);
  assert.equal(client.view.seq, 1);
  assert.equal(client.lastSnap, 30);
  assert.equal(client.view.entities.size, 1);
  assert.deepEqual(asked(transport), ['{"t":"resync"}']);

  // one whose delta rows all have a row here lands like any other, and nothing is said
  transport.pushStream(frameStream(residual({ tick: 34, deltas: [10] })));
  await settle();
  assert.equal(client.view.seq, 2);
  assert.equal(client.lastSnap, 34);
  assert.deepEqual(asked(transport), ['{"t":"resync"}']);

  // a round the client was never shown is the same case in the round block
  transport.pushStream(frameStream(residual({ tick: 36, rounds: [50] })));
  await settle();
  assert.equal(client.tick, 36);
  assert.equal(client.view.seq, 2);
  assert.equal(client.lastSnap, 34);
  assert.deepEqual(asked(transport), ['{"t":"resync"}', '{"t":"resync"}']);

  // the whole rows the server answers with go in
  transport.pushStream(frameStream(snapshot({
    tick: 38, mech: [{ id: 10 }, { id: 11 }], projectiles: [{ id: 50 }],
  })));
  await settle();
  assert.equal(client.view.seq, 3);
  assert.equal(client.view.entities.size, 2);
  assert.equal(client.view.projectiles.length, 1);
});

test('a pull of smoke waiting behind an input on the wire rides the next input out', async (t) => {
  const { transport, client } = session(t);
  await Promise.resolve();
  transport.pushStream(textStream([{ t: 'init' }]), true);
  await settle();
  const sent = () => transport.outDatagrams.map((chunk) => JSON.parse(decoder.decode(chunk)));

  // the writer is still busy with one input when the pull comes, and when the
  // input behind the pull does: the input is level state and the newest stands in,
  // the pull is an event and only the wire can take it
  transport.hold = new Promise((resolve) => { transport.release = resolve; });
  client.send({ t: 'in', yaw: 1 });
  await settle();
  client.send({ t: 'in', yaw: 2, q: true });
  client.send({ t: 'in', yaw: 3 });
  transport.release();
  await settle();
  await settle();
  assert.deepEqual(sent(), [{ t: 'in', yaw: 1, st: 0 }, { t: 'in', yaw: 3, q: true, st: 0 }]);
});

// A snapshot whose header names one whole mech row and whose block carries the
// preamble of one, with no row behind it: no reader walks this frame to its end.
function truncated() {
  const dv = new DataView(new ArrayBuffer(HEADER + preamble(CLASSES[0].cols)));
  dv.setUint32(0, 0x4d454348, true);
  dv.setUint32(4, 30, true);
  dv.setUint16(CLOCK, 1, true);
  dv.setUint16(HEADER, 1, true);
  return Buffer.from(dv.buffer).toString('base64');
}

test('a frame this client cannot read is thrown out of the session while it is up, and is nothing once the session has ended', () => {
  // The throw has to stay uncaught for the page to show it, and node:test counts
  // an unhandled rejection as a failure of the run - so this half runs in a
  // process of its own, where the throw is the difference between exiting 0 and
  // exiting on the error.
  const client = new URL('../../../frontend/src/net/client.js', import.meta.url).href;
  const script = `
    import { Client } from ${JSON.stringify(client)};
    const { FRAME, STATE } = process.env;
    const client = new Client('https://test/wt');
    client.wt = { incomingUnidirectionalStreams: new ReadableStream({
      start: (c) => {
        c.enqueue(new ReadableStream({
          start: (s) => {
            s.enqueue(new Uint8Array([1]));
            s.enqueue(Buffer.from(FRAME, 'base64'));
            s.close();
          },
        }));
        c.close();
      },
    }) };
    client.ready = true;
    client.over = STATE === 'over';
    client.readStreams();
    setTimeout(() => process.exit(0), 100);
  `;
  const run = (state) => spawnSync(process.execPath, ['--input-type=module', '-e', script],
    { encoding: 'utf8', env: { ...process.env, FRAME: truncated(), STATE: state } });
  const live = run('live');
  assert.notEqual(live.status, 0, 'a frame that cannot be read left the loop in silence');
  assert.match(live.stderr, /outside the bounds|out of range|the frame is/);
  // every read fails once the session is over, and the page is not told so
  const over = run('over');
  assert.equal(over.status, 0, over.stderr);
});

test('the input is a datagram, stamped and repeating the smoke edge as it leaves; the rest ride streams', async (t) => {
  const { transport, client } = session(t);
  await Promise.resolve();
  transport.pushStream(textStream([{ t: 'init' }]), true);
  await settle();
  const sent = () => transport.outDatagrams.map((chunk) => JSON.parse(decoder.decode(chunk)));

  // one write at a time: the inputs behind it replace each other, and the one
  // that leaves when the writer frees up carries the tick of that moment, not
  // of its own
  transport.hold = new Promise((resolve) => { transport.release = resolve; });
  transport.pushDatagram(clockBlock(10));
  await settle();
  client.send({ t: 'in', q: true });
  client.send({ t: 'in' });
  client.send({ t: 'in' });
  client.send({ t: 'in' });
  assert.deepEqual(sent(), [{ t: 'in', st: 10, q: true }]);
  transport.pushDatagram(clockBlock(12));
  await settle();
  transport.release();
  await settle();
  await settle();
  assert.deepEqual(sent(), [
    { t: 'in', st: 10, q: true },
    { t: 'in', st: 12, q: true },
  ]);

  // the smoke edge is on three inputs that left; a tick is stamped the first time it leaves
  for (const tick of [13, 14, 14]) {
    transport.pushDatagram(clockBlock(tick));
    await settle();
    client.send({ t: 'in' });
    await settle();
  }
  assert.deepEqual(sent(), [
    { t: 'in', st: 10, q: true },
    { t: 'in', st: 12, q: true },
    { t: 'in', st: 13, q: true },
    { t: 'in', st: 14 },
    { t: 'in', st: 14 },
  ]);
  assert.equal(client.lastAckSent, 14);

  client.send({ t: 'join', name: 'test' });
  await settle();
  assert.deepEqual(transport.outStreams, [[encoder.encode(JSON.stringify({ t: 'join', name: 'test' }))]]);
});
