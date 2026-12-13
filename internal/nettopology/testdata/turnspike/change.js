'use strict';

class RestartDecode {
  observe(now, pair, point) {
    if (!pair || pair !== this.pair) {
      this.pair = pair;
      this.since = now;
      this.base = this.middle = undefined;
    }
    if (!pair || now - this.since < 500 || !Object.values(point).every(Number.isFinite)) return false;
    if (!this.base) {
      this.base = {...point, now};
      return false;
    }
    const advances = (next, prev) => ['audio', 'video', 'audioPackets', 'videoPackets'].every(key => next[key] > prev[key]);
    const previous = this.middle ?? this.base;
    if (now - previous.now < 500) return false;
    if (!advances(point, previous)) {
      this.base = {...point, now};
      this.middle = undefined;
      return false;
    }
    const qualified = !!this.middle && point.audio - this.base.audio >= point.rate / 10;
    this.base = previous;
    this.middle = {...point, now};
    return qualified;
  }
}

class DecodeGaps {
  constructor() { this.last = {}; this.max = {}; }
  observe(now, point, phase) {
    const window = this.max[phase] ??= {};
    for (const kind of ['audio', 'video']) {
      const value = point[kind];
      if (!Number.isFinite(value)) continue;
      const prev = this.last[kind];
      if (prev && value < prev.value) throw Error('decode counter reset on ' + kind);
      if (prev && prev.value === value) continue;
      if (prev) window[kind] = Math.max(window[kind] ?? 0, now - prev.now);
      this.last[kind] = {now, value};
    }
  }
}

function oldPairResult(trial) {
  if (!trial.oldPair || !trial.old && !trial.absent && !trial.other) return 'unobserved';
  if (!trial.old) return 'absent';
  return trial.absent || trial.other ? 'intermittent' : 'retained-in-samples';
}

async function applyChange(pc, path, mids, params, generation, onOffer) {
  pc.restartIce();
  await pc.setLocalDescription(await pc.createOffer());
  onOffer();
  const deadline = performance.now() + 1000;
  while (pc.iceGatheringState !== 'complete' && performance.now() < deadline &&
      !pc.localDescription.sdp.includes(' typ srflx')) await delay(10);
  const response = await fetch(path + '/ice-restart?generation=' + generation,
    {method:'POST', headers:{'Content-Type':'application/sdp'}, body:pc.localDescription.sdp});
  if (!response.ok) throw Error('restart refused ' + response.status + ' ' + await response.text());
  const required = JSON.parse(response.headers.get('Relais-Required-Mids'));
  if (response.headers.get('Relais-Relay-Confirmation') !== 'decode' ||
      Number(response.headers.get('Relais-Relay-Generation')) !== generation ||
      required?.length !== 2 || !required.includes(mids.audio) || !required.includes(mids.video)) throw Error('restart A contract');
  const answer = await response.text();
  for (const attribute of ['ice-ufrag','ice-pwd']) {
    const pattern = new RegExp('^a=' + attribute + ':([^\\r\\n]+)', 'm');
    const before = pattern.exec(pc.currentRemoteDescription.sdp)?.[1];
    const after = pattern.exec(answer)?.[1];
    if (!before || !after || before === after) throw Error('restart did not replace ' + attribute);
  }
  const lite = generation === 1;
  const endpoint = lite ? '192.0.2.12:45486' : params.get('allocation');
  const candidates = answer.split(/\r?\n/).filter(line => line.startsWith('a=candidate:'));
  const fields = candidates[0]?.split(/\s+/) ?? [];
  if (answer.includes('a=ice-lite') !== lite || candidates.length !== 1 || fields[7] !== (lite ? 'host' : 'relay') ||
      fields[4] + ':' + fields[5] !== endpoint) throw Error('unexpected restart answer for generation ' + generation);
  await pc.setRemoteDescription({type:'answer', sdp:answer});
  return {generation, endpoint, type:fields[7], required, decode:new RestartDecode()};
}

async function changeCall(gate, pc, path, mids, params, initialPair) {
  const dtls = pc.getReceivers()[0].transport;
  let dtlsChanged = false;
  const onState = () => { if (dtls.state !== 'connected') dtlsChanged = true; };
  dtls.addEventListener('statechange', onState);
  const events = new EventSource(path + '/events');
  const ids = new Map(), gaps = new DecodeGaps();
  const pending = [];
  let applying = Promise.resolve(), attempt, error, requested = 0, confirmed, began, committed, afterRelease;
  let previousPair = initialPair, lastSnapshot = -Infinity, pollAt = 0;
  const start = performance.now();
  events.addEventListener('relay-change', event => {
    const {generation} = JSON.parse(event.data);
    if (generation <= requested) return;
    if (generation !== requested + 1 || generation > 2) { error = Error('unexpected restart sequence'); return; }
    requested = generation;
    const observation = {generation, eventMs:performance.now()-start, oldPair:previousPair, old:0, absent:0, other:0, oldReceiving:0};
    pending.push(observation);
    attempt = undefined;
    applying = applying.then(async () => {
      const next = await applyChange(pc, path, mids, params, generation, () => { observation.offerMs = performance.now()-start; });
      observation.appliedMs = performance.now()-start;
      if (requested === generation) attempt = next;
    }).catch(err => { error = err; });
  });
  events.addEventListener('ended', () => { error = Error('control ended call'); });
  try {
    while (performance.now() - start < 45000) {
      if (error) throw error;
      const stats = await pc.getStats();
      const now = performance.now();
      const rows = [...stats.values()];
      const transport = rows.find(row => row.type === 'transport' && row.selectedCandidatePairId);
      const pair = stats.get(transport?.selectedCandidatePairId);
      previousPair = pair?.id;
      const audio = rows.find(row => row.type === 'inbound-rtp' && row.mid === mids.audio);
      const video = rows.find(row => row.type === 'inbound-rtp' && row.mid === mids.video);
      const point = {audio:decoded(stats,'audio',mids.audio), video:decoded(stats,'video',mids.video),
        audioPackets:audio?.packetsReceived, videoPackets:video?.packetsReceived, rate:stats.get(audio?.codecId)?.clockRate};
      gaps.observe(now, point, began === undefined ? 'baseline' : 'change');
      if (now-lastSnapshot >= 100) {
        gate.samples.push({now, generation:requested, rows:artifactRows(stats,ids)});
        lastSnapshot = now;
      }
      if (dtlsChanged || dtls.state !== 'connected' || pc.getReceivers().some(r => r.transport !== dtls))
        throw Error('Chrome DTLS association changed');
      if (began === undefined && now-start >= 2000) {
        began = now;
        fetch('/change',{method:'POST'}).then(async response => {
          if (!response.ok) throw Error(await response.text());
          confirmed = Number(await response.text());
        }).catch(err => { error = err; });
      }
      const trial = pending.at(-1);
      if (trial?.offerMs !== undefined && trial.commitMs === undefined) {
        if (attempt && now >= pollAt) {
          pollAt = now + 50;
          const response = await fetch('/committed/' + path.split('/').pop(), {cache:'no-store'});
          if (!response.ok) throw Error('cannot read committed generation');
          committed = await response.text();
        }
        if (trial !== pending.at(-1)) continue;
        if (committed === requested + ' ' + (requested === 1 ? 'r1' : 'turn:cold')) {
          trial.commitMs = performance.now()-start;
        } else if (!pair) trial.absent++;
        else if (pair.id === trial.oldPair) {
          trial.old++;
          if (pair.bytesReceived > trial.bytes) trial.oldReceiving++;
          trial.bytes = pair.bytesReceived;
        } else trial.other++;
      }
      if (attempt && trial.commitMs && !attempt.ack) {
        const target = selected(stats, attempt.endpoint, attempt.type);
        if (attempt.decode.observe(now, target?.id, point)) {
          const report = {generation:attempt.generation, decoded_mids:attempt.required};
          await new ProgressReporter(attempt.generation,attempt.required).post(path,report);
          attempt.ack = true;
          trial.ackMs = performance.now()-start;
        }
      }
      if (confirmed && confirmed === attempt?.generation && attempt.ack) {
        if (confirmed === 1) {
          afterRelease ??= new RestartDecode();
          if (!afterRelease.observe(now, selected(stats,attempt.endpoint,attempt.type)?.id, point)) {
            await delay(25);
            continue;
          }
        }
        for (const phase of ['baseline','change'])
          if (!gaps.max[phase]?.audio || !gaps.max[phase]?.video) throw Error('missing per-track gap measurements');
        return;
      }
      await delay(25);
    }
    throw Error('change trial did not finish');
  } finally {
    events.close();
    dtls.removeEventListener('statechange', onState);
    gate.samples.push({event:'change-measurement', scenario:params.get('scenario'), baselineMs:began-start,
      maxDecodeGapMs:gaps.max, pending:pending.map(trial => {
        const {oldPair, bytes, ...summary} = trial;
        return {...summary, oldPairWhilePending:oldPairResult(trial)};
      }), confirmed});
  }
}

if (typeof module !== 'undefined') module.exports = {RestartDecode, DecodeGaps, oldPairResult, applyChange};
