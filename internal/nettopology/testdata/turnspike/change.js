'use strict';

// Only the raw counters are cumulative within one inbound-rtp object.
// Non-concealed audio is a difference of independently sampled counters.
function newStream(previous, point, kind) {
  if (!previous || previous[kind + 'Id'] !== point[kind + 'Id']) return true;
  const counters = kind === 'audio' ? ['audioTotal','audioConcealed','audioPackets'] : ['video','videoPackets'];
  return counters.some(key => point[key] < previous[key]);
}

class RestartDecode {
  observe(now, pair, point) {
    const valid = ['audio','video','audioPackets','videoPackets','rate'].every(key => Number.isFinite(point[key])) && point.rate > 0;
    if (!pair || !valid || pair !== this.pair || ['audio','video'].some(kind => newStream(this.last,point,kind))) {
      this.pair = pair;
      this.since = now;
      this.base = this.middle = undefined;
      this.audioHigh = point.audio;
    }
    this.last = valid ? point : undefined;
    if (!valid || !pair) return false;
    this.audioHigh = Math.max(this.audioHigh,point.audio);
    point = {...point, audio:this.audioHigh};
    if (now - this.since < 500) return false;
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
      const prev = this.last[kind];
      // Count the open interval through this sample even if the stream
      // disappears or the trial ends before another frame decodes.
      if (prev) window[kind] = Math.max(window[kind] ?? 0, now - prev.now);
      const value = point[kind];
      if (!Number.isFinite(value)) continue;
      if (newStream(prev?.point,point,kind)) {
        this.last[kind] = {point, high:value, now:prev?.now ?? now};
      } else {
        prev.point = point;
        if (value <= prev.high) continue;
        prev.high = value;
        prev.now = now;
      }
    }
  }
}

function oldPairResult(trial) {
  if (!trial.oldPair || !trial.old && !trial.absent && !trial.other) return 'unobserved';
  if (!trial.old) return 'absent';
  return trial.absent || trial.other ? 'intermittent' : 'retained-in-samples';
}

// A retired SSRC may still have a stats row for the same MID. Select the
// stream that most recently received a packet; an ID change resets the witness.
function inboundTrack(rows, kind, mid) {
  let newest;
  for (const row of rows) {
    if (row.type !== 'inbound-rtp' || row.mid !== mid || row.kind !== kind) continue;
    if (!newest || (row.lastPacketReceivedTimestamp ?? -Infinity) > (newest.lastPacketReceivedTimestamp ?? -Infinity)) newest = row;
  }
  return newest;
}

async function applyChange(pc, path, mids, params, generation, onOffer) {
  pc.restartIce();
  await pc.setLocalDescription(await pc.createOffer());
  const offeredAt = performance.now();
  const deadline = offeredAt + 1000;
  while (pc.iceGatheringState !== 'complete' && performance.now() < deadline &&
      !pc.localDescription.sdp.includes(' typ srflx')) await delay(10);
  const posted = pc.localDescription.sdp;
  onOffer(offeredAt, posted);
  const response = await fetch(path + '/ice-restart?generation=' + generation,
    {method:'POST', headers:{'Content-Type':'application/sdp'}, body:posted});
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
  const lite = generation % 2 === 1;
  const endpoint = lite ? '192.0.2.12:45486' : params.get('allocation');
  const candidates = answer.split(/\r?\n/).filter(line => line.startsWith('a=candidate:'));
  const fields = candidates[0]?.split(/\s+/) ?? [];
  if (answer.includes('a=ice-lite') !== lite || candidates.length !== 1 || fields[7] !== (lite ? 'host' : 'relay') ||
      fields[4] + ':' + fields[5] !== endpoint) throw Error('unexpected restart answer for generation ' + generation);
  const previous = /^a=candidate:\S+ 1 udp (\d+) /im.exec(pc.currentRemoteDescription.sdp);
  if (!previous || !(Number(fields[3]) > Number(previous[1]))) throw Error('candidate priority did not rise on restart');
  await pc.setRemoteDescription({type:'answer', sdp:answer});
  return {generation, endpoint, type:fields[7], required, decode:new RestartDecode()};
}

async function changeCall(gate, pc, path, mids, params, initialPair, ids) {
  const dtls = pc.getReceivers()[0].transport;
  let dtlsChanged = false;
  const onState = () => { if (dtls.state !== 'connected') dtlsChanged = true; };
  dtls.addEventListener('statechange', onState);
  const events = new EventSource(path + '/events');
  const gaps = new DecodeGaps();
  const pending = [];
  let applying = Promise.resolve(), attempt, error, requested = 0, confirmed, began, committed, afterRelease;
  let previousPair = initialPair, lastSnapshot = -Infinity, pollAt = 0;
  let latest;
  const scenario = params.get('scenario');
  const start = performance.now();
  events.addEventListener('relay-change', event => {
    const {generation} = JSON.parse(event.data);
    if (generation <= requested) return;
    if (generation !== requested + 1 || generation > (scenario === 'drop-return' ? 3 : 2)) { error = Error('unexpected restart sequence'); return; }
    requested = generation;
    const observation = {generation, eventMs:performance.now()-start, oldPair:previousPair, old:0, absent:0, other:0, oldReceiving:0};
    pending.push(observation);
    attempt = undefined;
    applying = applying.then(async () => {
      const next = await applyChange(pc, path, mids, params, generation, (offeredAt, posted) => {
        observation.offerMs = offeredAt-start;
        observation.candidates = candidateLines(posted);
      });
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
      const audio = inboundTrack(rows,'audio',mids.audio);
      const video = inboundTrack(rows,'video',mids.video);
      const point = {audio:audio?.totalSamplesReceived - audio?.concealedSamples, video:video?.framesDecoded,
        audioId:audio?.id, videoId:video?.id, audioTotal:audio?.totalSamplesReceived, audioConcealed:audio?.concealedSamples,
        audioPackets:audio?.packetsReceived, videoPackets:video?.packetsReceived, rate:stats.get(audio?.codecId)?.clockRate};
      latest = {now, stats, pair, audio, video, generation:requested, rate:point.rate};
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
        if (committed === requested + ' ' + (requested % 2 === 1 ? 'r1' : 'turn:' + path.split('/').pop())) {
          trial.commitMs = performance.now()-start;
        } else if (!pair) trial.absent++;
        else if (pair.id === trial.oldPair) {
          trial.old++;
          if (pair.bytesReceived > trial.bytes) trial.oldReceiving++;
          trial.bytes = pair.bytesReceived;
        } else trial.other++;
      }
      if (attempt && trial.commitMs && !attempt.ack) {
        const retained = attempt.generation > 1 ? [initialPair, ...pending.map(p => p.oldPair)] : [];
        const target = selected(stats, attempt.endpoint, attempt.type, retained);
        if (attempt.decode.observe(now, target?.id, point)) {
          const reporting = attempt;
          const report = {generation:reporting.generation, decoded_mids:reporting.required};
          await new ProgressReporter(reporting.generation,reporting.required).post(path,report);
          reporting.ack = true;
          trial.ackMs = performance.now()-start;
        }
      }
      if (confirmed && confirmed === attempt?.generation && attempt.ack) {
        if (confirmed % 2 === 1) {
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
  } catch (err) {
    const phase = ({'drop-checks':'pre-switch drop','drop-return':'post-switch drop'})[scenario] ?? scenario;
    const failure = {event:'change-failure', phase, generation:requested, applied:attempt?.generation,
      committed, target:attempt?.endpoint, selectedPair:null, audioStats:null, videoStats:null};
    if (latest) {
      const {now, stats, pair, audio, video, generation, rate} = latest;
      const rows = artifactRows(stats,ids);
      const byID = new Map(rows.map(row => [row.id,row]));
      const redacted = row => byID.get(ids.get(row?.id)) ?? null;
      Object.assign(failure, {sampleGeneration:generation, selectedPair:redacted(pair), remote:redacted(stats.get(pair?.remoteCandidateId)),
        audioStats:redacted(audio), videoStats:redacted(video), audioClockRate:rate,
        videoSender:rows.filter(row => row.type === 'outbound-rtp' && row.mid === mids.video),
        sinceLastDecodeMs:Object.fromEntries(Object.entries(gaps.last).map(([kind,last]) => [kind, now-last.now]))});
      if (now !== lastSnapshot) gate.samples.push({now, generation, rows});
    }
    gate.samples.push(failure);
    throw Error(err.message + ' ' + JSON.stringify(failure));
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

if (typeof module !== 'undefined') module.exports = {RestartDecode, DecodeGaps, oldPairResult, inboundTrack, applyChange};
