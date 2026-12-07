// WebTransport support probe: what the browser exposes and what the path to
// this server carries. The wire format is documented in probe.go.
'use strict';

const PROTOCOL = 'demo1-v1';
const CMD = { echo: 0x00, burst: 0x01, burstData: 0x02 };
const PATTERN_MUL = 131;
const PATTERN_ADD = 7;
const CONNECT_TIMEOUT_MS = 10000;
const IO_TIMEOUT_MS = 5000;
const BULK_BYTES = 16 << 20; // one throughput test moves at most this much...
const BULK_TIME_MS = 3000; // ...and lasts at most this long
const CHUNK = 64 << 10;

const tbody = document.querySelector('#results tbody');
const summary = document.getElementById('summary');
const intro = document.getElementById('intro');
const encoder = new TextEncoder();
const decoder = new TextDecoder();
let tally = { pass: 0, fail: 0 };

async function main() {
  const button = document.getElementById('rerun');
  button.disabled = true;
  tbody.replaceChildren();
  summary.hidden = true;
  tally = { pass: 0, fail: 0 };
  try {
    await run();
  } catch (error) {
    check('检测脚本').fail('异常', describe(error));
  }
  button.disabled = false;
}

async function run() {
  environment();
  if (typeof WebTransport !== 'function') {
    verdict([window.isSecureContext ? '浏览器没有实现 WebTransport。' : INSECURE_HINT], '不支持');
    return;
  }
  const info = await fetch('/api/info', { cache: 'no-store' }).then(response => response.json());
  intro.textContent = `会话地址 ${info.webtransport_url}；服务器证书指纹（sha-256）${info.certificate_sha256}，有效期至 ${info.certificate_valid_until}。`;

  const { primary, results } = await connect(info);
  if (!primary) {
  verdict([UNREACHABLE_HINT, otherAddresses(info)], '无法建立会话');
    return;
  }
  const notes = [];
  const [pinned, browser] = results;
  if (pinned.error) {
    notes.push(`浏览器未接受 serverCertificateHashes（${describe(pinned.error)}），会话靠浏览器自身的证书校验建立。`);
  } else if (browser.error) {
    notes.push(`不带指纹的连接被拒绝（${describe(browser.error)}）：浏览器没有接受本服务器的证书，会话依靠 serverCertificateHashes 建立。`);
  }

  let stats = null;
  if ('getStats' in WebTransport.prototype) {
    await report('getStats()', () => primary.wt.getStats(), (s, c) => {
      stats = s;
      const notes = Object.entries(s)
        .filter(([, v]) => typeof v === 'number' || typeof v === 'bigint')
        .map(([k, v]) => `${k}=${v}`)
        .join('  ');
      c.pass(Number.isInteger(s.maxDatagramSize) ? `maxDatagramSize ${s.maxDatagramSize} B` : '可用', notes);
    });
  } else {
    check('getStats()').skip('API 无 getStats()', '');
  }
  await report('应用层协议协商', async () => primary.wt.protocol, (protocol, c) => {
    if (!('protocol' in WebTransport.prototype)) c.skip('API 无 protocol 属性', '浏览器没有实现 protocols 选项。');
    else if (protocol === PROTOCOL) c.pass(PROTOCOL);
    else c.skip('未协商', '会话建立，但 protocol 为空：浏览器忽略了 protocols 选项。');
  });

  const io = attach(primary.wt);
  await streamTests(io);
  await datagramTests(io, stats);
  await closeTests(io);

  if (tally.fail === 0) notes.unshift('浏览器与到本服务器的网络路径支持 WebTransport：datagram 与两种流的双向收发均通过。');
  verdict(notes);
}

const INSECURE_HINT =
  '浏览器没有把本页判定为安全上下文：页面未经 HTTPS 载入，或浏览器不信任本服务器的自签证书。' +
  'WebTransport 只在安全上下文中暴露。Chromium 系浏览器可以用独立的配置目录启动并忽略证书错误，再打开本页：' +
  'chrome --user-data-dir=<新目录> --ignore-certificate-errors';

const UNREACHABLE_HINT =
  '页面经 HTTPS（TCP）可达，浏览器到服务器的 QUIC（UDP）连接没有建成。' +
  '检查浏览器与服务器之间是否放行了本端口的 UDP（防火墙、NAT、VPN、代理）。' +
  '经 localhost 转发访问虚拟机或容器里的服务器时，转发的常常只有 TCP；改用服务器的实际地址打开本页：';

function otherAddresses(info) {
  const list = document.createElement('ul');
  for (const page of info.pages) {
    if (new URL(page).origin === location.origin) continue;
    const li = document.createElement('li');
    const a = document.createElement('a');
    a.href = page;
    a.textContent = page;
    li.append(a);
    list.append(li);
  }
  return list;
}

// One check. Its state is final once set.
function check(title) {
  const tr = tbody.insertRow();
  tr.insertCell().textContent = title;
  const badge = tr.insertCell();
  const value = tr.insertCell();
  const detail = tr.insertCell();
  badge.className = 'badge pending';
  badge.textContent = '进行中';
  const labels = { pass: '通过', fail: '失败', skip: '不支持', info: '信息' };
  const c = {
    set(state, text, notes) {
      badge.className = `badge ${state}`;
      badge.textContent = labels[state];
      value.textContent = text;
      detail.textContent = notes ?? '';
      if (state in tally) tally[state]++;
    },
  };
  for (const state of Object.keys(labels)) c[state] = (text, notes) => c.set(state, text, notes);
  return c;
}

function group(title) {
  const tr = tbody.insertRow();
  tr.className = 'group';
  tr.insertCell().colSpan = 4;
  tr.cells[0].textContent = title;
}

// report runs one test and files its outcome under title.
async function report(title, test, render) {
  const c = check(title);
  try {
    render(await test(), c);
  } catch (error) {
    c.fail('异常', describe(error));
  }
}

// verdict states the outcome. An established session is judged by the tally;
// label replaces that judgement when the run stopped before any session.
function verdict(notes, label = tally.fail ? '部分支持' : '支持') {
  const title = document.createElement('p');
  title.className = label === '支持' ? 'pass' : 'fail';
  title.textContent = `结论：${label}。通过 ${tally.pass} 项，失败 ${tally.fail} 项。`;
  const list = document.createElement('ul');
  for (const note of notes) {
    const li = document.createElement('li');
    li.append(note);
    list.append(li);
  }
  summary.replaceChildren(title, list);
  summary.hidden = false;
}

function environment() {
  group('环境');
  const secure = check('安全上下文');
  if (window.isSecureContext) secure.pass('是');
  else secure.fail('否', 'WebTransport 只在安全上下文中暴露，本页不在其中。');

  const ctor = globalThis.WebTransport;
  const api = check('WebTransport API');
  if (!ctor) {
    api.fail('缺失', 'window.WebTransport 不存在。');
  } else {
    const members = [
      'ready',
      'closed',
      'datagrams',
      'createBidirectionalStream',
      'createUnidirectionalStream',
      'incomingBidirectionalStreams',
      'incomingUnidirectionalStreams',
    ];
    const missing = members.filter(name => !(name in ctor.prototype));
    if (missing.length) api.fail('不完整', `缺少 ${missing.join(', ')}`);
    else api.pass('完整', '双向流、单向流、datagram 的读写入口齐全。');
  }

  // Option dictionaries are not exposed as globals, so only prototype members
  // are probed here; the options themselves are judged by their effect below.
  const features = ctor
    ? [
        ['getStats()', 'getStats'],
        ['protocols', 'protocol'],
        ['draining', 'draining'],
        ['congestionControl', 'congestionControl'],
      ].map(([name, member]) => [name, member in ctor.prototype])
    : [];
  const optional = check('可选能力');
  const yes = features.filter(([, has]) => has).map(([name]) => name);
  const no = features.filter(([, has]) => !has).map(([name]) => name);
  if (!ctor) optional.skip('—', '没有 WebTransport。');
  else optional.info(yes.join('、') || '无', no.length ? `未暴露：${no.join('、')}` : '');

  check('浏览器').info(navigator.userAgent, location.href);
}

// connect opens two sessions at once: one pinned to the server's certificate
// hash, one leaving the certificate to the browser. The first that connects
// is used and the other is closed; both outcomes are reported.
async function connect(info) {
  group('会话');
  const attempts = [
    ['连接：带 serverCertificateHashes', { protocols: [PROTOCOL], serverCertificateHashes: [certHash(info.certificate_sha256)] }],
    ['连接：不带指纹，证书交由浏览器校验', { protocols: [PROTOCOL] }],
  ];
  const results = await Promise.all(
    attempts.map(([title, options]) => {
      let session;
      try {
        session = open(info.webtransport_url, options);
      } catch (error) {
        return Promise.resolve({ title, error });
      }
      return withTimeout(session.ready, CONNECT_TIMEOUT_MS, '连接超时').then(
        ready => ({ title, ...ready }),
        error => ({ title, error, wt: session.wt }),
      );
    }),
  );
  // The first session that connects carries the tests; a rejected attempt is
  // only a failure when no path to the server was left.
  const primary = results.find(result => !result.error);
  for (const result of results) {
    const c = check(result.title);
    if (!result.error) {
      c.pass(`${result.ms.toFixed(1)} ms`);
      if (result !== primary) result.wt.close({ closeCode: 0, reason: 'demo1: redundant session' });
    } else if (primary) {
      c.info('被拒绝', describe(result.error));
    } else {
      c.fail('失败', describe(result.error));
    }
  }
  return { primary, results };
}

// open starts a session; ready settles with the connect time once connected.
function open(url, options) {
  const wt = new WebTransport(url, options);
  const started = performance.now();
  return { wt, ready: wt.ready.then(() => ({ wt, ms: performance.now() - started })) };
}

// The spec typed WebTransportHash.value as a base64 string until 2023 and as
// a BufferSource since; the dictionary constructor tells which one this
// browser expects.
function certHash(base64) {
  const bytes = { algorithm: 'sha-256', value: base64ToBytes(base64) };
  if (typeof WebTransportHash !== 'function') return bytes;
  try {
    new WebTransportHash({ algorithm: 'sha-256', value: '' });
    return { algorithm: 'sha-256', value: base64 };
  } catch (error) {
    return bytes;
  }
}

function base64ToBytes(base64) {
  return Uint8Array.from(atob(base64), char => char.charCodeAt(0));
}

// attach shares one session's datagrams and incoming unidirectional streams
// between every test instead of letting one test lock them.
function attach(wt) {
  const listeners = new Set();
  const queued = [];
  const waiting = [];
  let uniError = null;

  (async () => {
    const reader = wt.datagrams.readable.getReader();
    let failure = null;
    try {
      for (;;) {
        const { value, done } = await reader.read();
        if (done) break;
        for (const fn of listeners) fn(value);
      }
    } catch (error) {
      failure = error;
    }
    for (const fn of listeners) fn(null, failure);
  })();

  (async () => {
    let failure = null;
    try {
      for await (const stream of wt.incomingUnidirectionalStreams) {
        const waiter = waiting.shift();
        if (waiter) {
          clearTimeout(waiter.timer);
          waiter.resolve(stream);
        } else {
          queued.push(stream);
        }
      }
    } catch (error) {
      failure = error;
    }
    uniError = failure ?? new Error('incomingUnidirectionalStreams 已关闭');
    for (const waiter of waiting.splice(0)) {
      clearTimeout(waiter.timer);
      waiter.reject(uniError);
    }
  })();

  return {
    wt,
    onDatagram(fn) {
      listeners.add(fn);
      return () => listeners.delete(fn);
    },
    async sendDatagram(bytes) {
      const writer = wt.datagrams.writable.getWriter();
      try {
        await writer.write(bytes);
      } finally {
        writer.releaseLock();
      }
    },
    // nextUni resolves with the next server-opened unidirectional stream.
    nextUni(timeoutMs) {
      const stream = queued.shift();
      if (stream) return Promise.resolve(stream);
      if (uniError) return Promise.reject(uniError);
      return new Promise((resolve, reject) => {
        const waiter = { resolve, reject };
        // A waiter that gives up leaves the queue, or it would swallow the next stream.
        waiter.timer = setTimeout(() => {
          const at = waiting.indexOf(waiter);
          if (at >= 0) waiting.splice(at, 1);
          reject(new Error(`服务器发起的单向流 ${timeoutMs} ms 内未到达`));
        }, timeoutMs);
        waiting.push(waiter);
      });
    },
  };
}

async function streamTests(io) {
  group('流');
  await report(
    '服务器发起的第一个单向流（hello）',
    async () => readLine(await io.nextUni(IO_TIMEOUT_MS)),
    (hello, c) => c.pass(`QUIC ${hello.quic_version}，${hello.tls_version}，${hello.cipher_suite}`, `会话 ${hello.session}，客户端 datagram=${hello.client_datagrams}`),
  );

  // Every sample includes opening the stream: the latency of a protocol that
  // gives each message a stream of its own.
  await report('往返时延（每次新建双向流）', () => streamRoundTrips(io, 20), (r, c) => {
    if (r.failure) c.fail(`${r.samples.length} 次后中断`, describe(r.failure));
    else c.pass(timing(r.samples), `${r.samples.length} 次，每次 32 B；writer.sendOrder ${r.sendOrder ? '已暴露' : '未暴露'}`);
  });

  await report('双向流回显吞吐（上行与下行同时进行）', () => echoBulk(io), (r, c) => {
    const text = `上行 ${throughput(r.sent, r.ms)}，下行 ${throughput(r.received, r.ms)}`;
    const notes = `上行 ${mib(r.sent)}、下行 ${mib(r.received)}，${seconds(r.ms)}`;
    if (r.failure || r.received !== r.sent) c.fail(text, r.failure ? describe(r.failure) : notes);
    else c.pass(text, notes);
  });

  await report('上行：客户端发起的单向流', () => upload(io), (r, c) => {
    const text = throughput(r.sent, r.ms);
    const notes = `${mib(r.sent)}，${seconds(r.ms)}，含一次往返`;
    if (r.received !== r.sent) c.fail(text, `服务器收到 ${mib(r.received)}`);
    else c.pass(text, notes);
  });

  await report('下行：服务器发起的单向流', () => download(io), (r, c) => {
    const notes = `${mib(r.received)}，${seconds(r.ms)}，抽样校验${r.corrupt ? ` ${r.corrupt} 处不符` : '无误'}`;
    c[r.corrupt ? 'fail' : 'pass'](throughput(r.received, r.ms), notes);
  });
}

async function streamRoundTrips(io, count) {
  const samples = [];
  const payload = new Uint8Array(32);
  let sendOrder = null;
  for (let i = 0; i < count; i++) {
    try {
      const started = performance.now();
      const stream = await io.wt.createBidirectionalStream();
      const writer = stream.writable.getWriter();
      // sendOrder is checked on a live writer: the option dictionary itself
      // has no global to probe.
      sendOrder ??= 'sendOrder' in writer;
      await writer.write(encoder.encode('{"op":"echo"}\n'));
      await writer.write(payload);
      await writer.close();
      const echoed = await readAll(stream.readable);
      if (echoed.length !== payload.length || echoed.some((byte, at) => byte !== payload[at])) {
        throw new Error('回显内容与发出的不一致');
      }
      samples.push(performance.now() - started);
    } catch (error) {
      return { samples, failure: error };
    }
  }
  return { samples, sendOrder };
}

// echoBulk uploads while the server streams the same bytes back, for at most
// BULK_TIME_MS or BULK_BYTES. Either side ending early cancels the other.
async function echoBulk(io) {
  const stream = await io.wt.createBidirectionalStream();
  const writer = stream.writable.getWriter();
  const reader = stream.readable.getReader();
  const deadline = performance.now() + BULK_TIME_MS;
  const block = new Uint8Array(CHUNK);
  const r = { sent: 0, received: 0, failure: null };
  const upload = async () => {
    try {
      await writer.write(encoder.encode('{"op":"echo"}\n'));
      while (r.sent < BULK_BYTES && performance.now() < deadline) {
        await writer.write(block);
        r.sent += block.length;
      }
      await writer.close();
    } catch (error) {
      r.failure ??= error;
      await reader.cancel(error).catch(() => {});
    }
  };
  const download = async () => {
    try {
      for (;;) {
        const { value, done } = await reader.read();
        if (done) return;
        r.received += value.length;
      }
    } catch (error) {
      r.failure ??= error;
      await writer.abort(error).catch(() => {});
    }
  };
  const started = performance.now();
  await Promise.all([upload(), download()]);
  return { ...r, ms: performance.now() - started };
}

async function upload(io) {
  const stream = await io.wt.createUnidirectionalStream();
  const writer = stream.getWriter();
  const deadline = performance.now() + BULK_TIME_MS;
  const block = new Uint8Array(CHUNK);
  const started = performance.now();
  let sent = 0;
  while (sent < BULK_BYTES && performance.now() < deadline) {
    await writer.write(block);
    sent += block.length;
  }
  await writer.close();
  const report = await io.nextUni(IO_TIMEOUT_MS).then(readLine);
  return { sent, received: report.bytes, ms: performance.now() - started };
}

async function download(io) {
  const stream = await io.wt.createBidirectionalStream();
  const writer = stream.writable.getWriter();
  await writer.write(encoder.encode(`{"op":"download","bytes":${BULK_BYTES}}\n`));
  await writer.close();
  const body = await io.nextUni(IO_TIMEOUT_MS);
  const reader = body.getReader();
  const timer = setTimeout(() => reader.cancel('demo1: 下行测试到时').catch(() => {}), BULK_TIME_MS);
  const r = { received: 0, corrupt: 0 };
  const started = performance.now();
  try {
    for (;;) {
      const { value, done } = await reader.read();
      if (done) break;
      r.corrupt += patternErrors(value, r.received);
      r.received += value.length;
    }
  } finally {
    clearTimeout(timer);
  }
  return { ...r, ms: performance.now() - started };
}

// Byte i of a download is (i * PATTERN_MUL + PATTERN_ADD) mod 256. Every 64th
// byte is compared, so the check stays far cheaper than the transfer.
function patternErrors(bytes, offset) {
  let bad = 0;
  for (let i = 0; i < bytes.length; i += 64) {
    if (bytes[i] !== (((offset + i) * PATTERN_MUL + PATTERN_ADD) & 255)) bad++;
  }
  return bad;
}

async function datagramTests(io, stats) {
  group('datagram');
  const reported = Number.isInteger(stats?.maxDatagramSize) && stats.maxDatagramSize > 0 ? stats.maxDatagramSize : 0;

  await report('往返时延（上行 1024 B，下行 7 B）', () => echoRound(io, 1024, 50, 20, 1000), (r, c) => {
    const lost = r.sent - r.received;
    const notes = `${r.received}/${r.sent} 回显，间隔 20 ms`;
    if (r.received === 0) c.fail('0/50', r.failure ? describe(r.failure) : notes);
    else c.pass(timing(r.rtts), lost ? `${notes}，丢失 ${lost}` : notes);
  });

  await report('下行突发（服务器 → 浏览器）', () => burstRound(io, 200, reported || 1200, 2000), (r, c) => {
    const text = `收到 ${r.received}/${r.count}`;
    const notes = [
      `每包 ${r.size} B（请求 ${r.requested} B）`,
      r.received ? `首尾相隔 ${ms(r.durationMs)}` : '',
    ]
      .filter(Boolean)
      .join('，');
    if (r.received === 0) c.fail(text, r.failure ? describe(r.failure) : notes);
    else c[r.received < r.count ? 'info' : 'pass'](text, notes);
  });

  await report('上行 datagram 载荷上限', () => largestDatagram(io), (r, c) => {
    const notes = r.rounds.map(x => `${x.size} B：${x.received}/${x.sent}`).join('；');
    c[r.largest ? 'pass' : 'fail'](r.largest ? `${r.largest} B` : '0 B', reported ? `${notes}；getStats 上报 ${reported} B` : notes);
  });
}

// largestDatagram bisects between a size that passes and one that is dropped.
// A browser discards an oversized datagram without telling the writer, so the
// only observable is the missing reply.
async function largestDatagram(io) {
  const rounds = [];
  const passes = async size => {
    const r = await echoRound(io, size, 12, 5, 200);
    rounds.push(r);
    return r.received >= r.sent * 0.9;
  };
  if (!(await passes(512))) return { rounds, largest: 0 };
  let low = 512;
  let high = 2048;
  if (await passes(high)) return { rounds, largest: high };
  while (high - low > 1) {
    const size = (low + high) >> 1;
    if (await passes(size)) low = size;
    else high = size;
  }
  return { rounds, largest: low };
}

// echoRound sends count datagrams of size bytes, gapMs apart, and resolves
// with the round-trip times of those answered within waitMs of the last send.
function echoRound(io, size, count, gapMs, waitMs) {
  return new Promise(resolve => {
    const sentAt = new Float64Array(count).fill(NaN);
    const rtts = new Float64Array(count).fill(NaN);
    let failure = null;
    let finished = false;
    const finish = () => {
      if (finished) return;
      finished = true;
      clearTimeout(timer);
      off();
      const answered = [];
      let sent = 0;
      for (let i = 0; i < count; i++) {
        if (Number.isNaN(sentAt[i])) continue;
        sent++;
        if (!Number.isNaN(rtts[i])) answered.push(rtts[i]);
      }
      resolve({ size, sent, received: answered.length, rtts: answered, failure });
    };
    const off = io.onDatagram((data, error) => {
      if (!data) {
        failure ??= error ?? new Error('datagram 通道已关闭');
        finish();
        return;
      }
      if (data[0] !== CMD.echo) return;
      const seq = u32(data, 1);
      if (seq < count && Number.isNaN(rtts[seq])) rtts[seq] = performance.now() - sentAt[seq];
    });
    const timer = setTimeout(finish, count * gapMs + waitMs + IO_TIMEOUT_MS);
    (async () => {
      const payload = new Uint8Array(size);
      payload[0] = CMD.echo;
      const view = new DataView(payload.buffer);
      const writer = io.wt.datagrams.writable.getWriter();
      try {
        for (let seq = 0; seq < count; seq++) {
          view.setUint32(1, seq);
          sentAt[seq] = performance.now();
          await writer.write(payload);
          if (gapMs) await sleep(gapMs);
        }
        await sleep(waitMs);
      } catch (error) {
        failure = error;
      } finally {
        writer.releaseLock();
        finish();
      }
    })();
  });
}

// burstRound asks for count datagrams of size bytes and collects what arrives
// within waitMs. The request is a datagram itself, so it is repeated until
// the first reply shows up.
async function burstRound(io, count, size, waitMs) {
  const seen = new Uint8Array(count);
  const all = deferred();
  let received = 0;
  let packetSize = 0;
  let first = 0;
  let last = 0;
  const off = io.onDatagram(data => {
    if (!data) {
      all.resolve();
      return;
    }
    if (data[0] !== CMD.burstData) return;
    const seq = u32(data, 1);
    if (seq >= count || seen[seq]) return;
    seen[seq] = 1;
    received++;
    packetSize = data.byteLength;
    const now = performance.now();
    if (!first) first = now;
    last = now;
    if (received === count) all.resolve();
  });
  const timer = setTimeout(() => all.resolve(), waitMs);
  const request = new Uint8Array([CMD.burst, count >> 8, count & 255, size >> 8, size & 255]);
  let failure = null;
  try {
    for (let tries = 0; received === 0 && tries < 3; tries++) {
      await io.sendDatagram(request);
      if (received === 0) await sleep(300);
    }
    await all.promise;
  } catch (error) {
    failure = error;
  } finally {
    clearTimeout(timer);
    off();
  }
  return { count, requested: size, size: packetSize, received, durationMs: last - first, failure };
}

async function closeTests(io) {
  group('关闭');
  await report(
    '服务器关闭会话',
    async () => {
      const stream = await io.wt.createBidirectionalStream();
      await stream.writable.getWriter().write(encoder.encode('{"op":"kick"}\n'));
      // closed settles once the server's close reaches the browser.
      return withTimeout(io.wt.closed, IO_TIMEOUT_MS, '会话仍未结束').then(
        info => ({ info }),
        error => ({ error }),
      );
    },
    (r, c) => {
      if (r.info) c.pass(`closeCode ${r.info.closeCode}`, `closed 已兑现：${r.info.reason || '（无原因）'}`);
      else if (r.error instanceof WebTransportError && r.error.source === 'session') c.pass('会话已结束', `closed 被拒绝：${describe(r.error)}`);
      else c.fail('未结束', r.error ? describe(r.error) : '');
    },
  );
}

// readAll drains a stream into one buffer.
async function readAll(stream) {
  const reader = stream.getReader();
  const parts = [];
  let length = 0;
  for (;;) {
    const { value, done } = await reader.read();
    if (done) break;
    parts.push(value);
    length += value.length;
  }
  const bytes = new Uint8Array(length);
  let at = 0;
  for (const part of parts) {
    bytes.set(part, at);
    at += part.length;
  }
  return bytes;
}

const readLine = async stream => JSON.parse(decoder.decode(await readAll(stream)));

// withTimeout rejects with a labelled error if promise outlives ms.
function withTimeout(promise, ms, label) {
  let timer;
  const timeout = new Promise((_, reject) => {
    timer = setTimeout(() => reject(new Error(`${label}（${ms} ms）`)), ms);
  });
  return Promise.race([promise, timeout]).finally(() => clearTimeout(timer));
}

function deferred() {
  let resolve;
  let reject;
  const promise = new Promise((yes, no) => {
    resolve = yes;
    reject = no;
  });
  return { promise, resolve, reject };
}

const sleep = ms => new Promise(resolve => setTimeout(resolve, ms));

function u32(bytes, at) {
  return ((bytes[at] << 24) | (bytes[at + 1] << 16) | (bytes[at + 2] << 8) | bytes[at + 3]) >>> 0;
}

function describe(error) {
  if (typeof WebTransportError !== 'undefined' && error instanceof WebTransportError) {
    return `WebTransportError source=${error.source} code=${error.code}：${error.message}`;
  }
  return `${error?.name ?? 'Error'}：${error?.message ?? error}`;
}

function quantiles(values) {
  const sorted = [...values].sort((a, b) => a - b);
  const at = q => sorted[Math.min(sorted.length - 1, Math.floor(q * sorted.length))];
  return { min: sorted[0], median: at(0.5), p95: at(0.95) };
}

const ms = value => `${value.toFixed(2)} ms`;
const timing = values => {
  const q = quantiles(values);
  return `最小 ${ms(q.min)}，中位 ${ms(q.median)}，p95 ${ms(q.p95)}`;
};
const mib = bytes => `${(bytes / (1 << 20)).toFixed(2)} MiB`;
const seconds = value => `${(value / 1000).toFixed(2)} s`;
const throughput = (bytes, value) => `${((bytes * 1000) / value / (1 << 20)).toFixed(2)} MiB/s`;

document.getElementById('rerun').addEventListener('click', main);
main();
