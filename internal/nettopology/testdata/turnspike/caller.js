'use strict';

const delay = ms => new Promise(resolve => setTimeout(resolve, ms));
const capabilities = {'Relais-Relay-Change': 'true', 'Relais-Media-Progress': 'true'};

// The server-side gate separately checks the typed refusal and absence of a session.
function checkOfferStatus(scenario, status) {
  const expected = scenario === 'udp-blocked' ? 422 : 201;
  if (status !== expected) throw Error(`expected HTTP ${expected} for ${scenario}, got ${status}`);
}

function checkCapabilities(headers) {
  for (const name of Object.keys(capabilities)) {
    if (headers.get(name) !== 'true') throw Error('missing capability echo: ' + name);
  }
}

// Keep the fixture's addresses recognizable. Chrome can also expose hostnames,
// ICE credentials and host addresses that don't belong in a public CI log.
function candidateAddress(address) {
  if (!address) return '<unavailable>';
  if (/^(192\.0\.2\.(2|3|4|10|11|12)|10\.89\.[12]\.[12])$/.test(address)) return address;
  if (/\.local\.?$/i.test(address)) return '<mDNS>';
  if (address.includes(':')) return '<IPv6>';
  if (/^\d+(\.\d+){3}$/.test(address)) return '<IPv4>';
  return '<hostname>';
}

function candidateLines(sdp) {
  const lines = [];
  for (const line of sdp.split(/\r?\n/)) {
    const media = /^m=(audio|video|application) (\d+) /.exec(line);
    if (media) lines.push(`m=${media[1]} ${media[2]}`);
    if (/^a=(mid:\d+|group:BUNDLE( \d+)+)$/.test(line)) lines.push(line);
    if (!line.startsWith('a=candidate:')) continue;
    const match = /^a=candidate:\S+ (\d+) (udp|tcp) (\d+) (\S+) (\d+) typ (host|srflx|prflx|relay)(?: |$)/i.exec(line);
    if (!match) { lines.push('a=candidate:<unrecognized>'); continue; }
    const [,component,protocol,priority,address,port,type] = match;
    lines.push(`a=candidate:<foundation> ${component} ${protocol} ${priority} ${candidateAddress(address)} ${port} typ ${type}`);
  }
  return lines;
}

function candidateRow(r) {
  return {type:r.type, candidateType:r.candidateType, protocol:r.protocol, port:r.port,
    address:candidateAddress(r.address), relatedAddress:candidateAddress(r.relatedAddress), relatedPort:r.relatedPort};
}

function candidateStats(report) {
  return [...report.values()].filter(r => ['local-candidate','remote-candidate'].includes(r.type)).map(candidateRow);
}

// Keep the selected-pair and media evidence joinable across samples without
// publishing browser IDs, ICE credentials, URLs, certificates or track IDs.
function artifactRows(report, ids) {
  function ref(id) {
    if (id === undefined) return undefined;
    if (!ids.has(id)) ids.set(id, String(ids.size + 1));
    return ids.get(id);
  }
  const rows = [];
  for (const r of report.values()) {
    let fields;
    switch (r.type) {
      case 'local-candidate':
      case 'remote-candidate':
        fields = {...candidateRow(r), priority:r.priority};
        break;
      case 'transport':
        fields = {selectedCandidatePairId:ref(r.selectedCandidatePairId)};
        break;
      case 'candidate-pair':
        fields = {localCandidateId:ref(r.localCandidateId), remoteCandidateId:ref(r.remoteCandidateId),
          state:r.state, nominated:r.nominated, requestsSent:r.requestsSent, responsesReceived:r.responsesReceived};
        break;
      case 'inbound-rtp':
        fields = {kind:r.kind, mid:r.mid, framesDecoded:r.framesDecoded, keyFramesDecoded:r.keyFramesDecoded,
          framesReceived:r.framesReceived, pliCount:r.pliCount,
          totalSamplesReceived:r.totalSamplesReceived, concealedSamples:r.concealedSamples, packetsReceived:r.packetsReceived};
        break;
      case 'outbound-rtp':
        if (r.kind !== 'video') continue;
        fields = {kind:r.kind, mid:r.mid, pliCount:r.pliCount, firCount:r.firCount, keyFramesEncoded:r.keyFramesEncoded};
        break;
      default:
        continue;
    }
    rows.push({type:r.type, id:ref(r.id), transportId:ref(r.transportId), ...fields});
  }
  return rows;
}

function selectedNominee(report, allocation, type = 'relay') {
  const transport = [...report.values()].find(row => row.type === 'transport' && row.selectedCandidatePairId);
  const pair = report.get(transport?.selectedCandidatePairId);
  const remote = report.get(pair?.remoteCandidateId);
  if (pair?.nominated && remote?.candidateType === type &&
      remote.address + ':' + remote.port === allocation) return pair;
}

function selected(report, allocation, type = 'relay', excludedPairIDs = []) {
  const pair = selectedNominee(report,allocation,type);
  if (pair?.state === 'succeeded' && !excludedPairIDs.includes(pair.id)) return pair;
}

function decoded(report, kind, mid) {
  const track = [...report.values()].find(r => r.type === 'inbound-rtp' && r.kind === kind && r.mid === mid);
  if (!track) return undefined;
  return kind === 'video' ? track.framesDecoded : track.totalSamplesReceived - track.concealedSamples;
}

// Bind decoded output to the selected pair, receiver MIDs and answer generation.
// Discard the first 500 ms on the pair, then require fresh progress on both MIDs.
class ProgressReporter {
  constructor(generation, mids) { this.generation = generation; this.mids = mids; }
  observe(now, pair, audio, video) {
    if (!pair || pair !== this.pair) {
      this.pair = pair;
      this.start = now;
      this.base = undefined;
    }
    if (!pair || now - this.start < 500 || !Number.isFinite(audio) || !Number.isFinite(video)) return;
    if (!this.base) this.base = {now, audio, video};
    if (now - this.base.now >= 500 && audio > this.base.audio && video > this.base.video)
      return {generation: this.generation, decoded_mids: this.mids};
  }
  async post(path, report) {
    // Control accepts A for restart generations. Generation zero has no
    // pending attempt, so the fixture records the cold witness separately.
    const url = (this.generation === 0 ? '/observe' : '') + path + '/media-progress';
    const response = await fetch(url, {method: 'POST', headers: {'Content-Type':'application/json'}, body: JSON.stringify(report)});
    if (response.status !== 204) throw Error('media-progress status ' + response.status);
  }
}

// After cold A, measure continuous decode on the original selected carrier.
class ColdCarrierWindow {
  constructor(allocation, now, pair, audio, video) {
    this.allocation = allocation;
    this.start = now;
    this.pairID = pair.id;
    this.lastSuccess = now;
    this.responses = pair.responsesReceived;
    this.last = {now,audio,video};
  }
  observe(now, report, audio, video) {
    const sampleWindowMs = 2500;
    const pair = selectedNominee(report,this.allocation);
    if (pair?.id !== this.pairID) throw Error('lost selected carrier pair');
    // A stats sample can land between a new check and its response.
    // Keep watching both decoders and require success within one media window.
    if (pair.state === 'succeeded') {
      if (this.checking && !(now - this.lastSuccess < sampleWindowMs && pair.responsesReceived > this.responses)) {
        throw Error('carrier connectivity check did not receive a fresh response');
      }
      this.lastSuccess = now;
      this.responses = pair.responsesReceived;
      this.checking = false;
    } else if (pair.state === 'in-progress' && now - this.lastSuccess < sampleWindowMs) {
      this.checking = true;
    } else {
      throw Error('carrier connectivity check did not succeed');
    }
    if (now - this.last.now >= sampleWindowMs) {
      if (!(audio > this.last.audio && video > this.last.video)) throw Error('decode stopped on carrier');
      this.last = {now,audio,video};
    }
    return pair.state === 'succeeded' && this.last.now - this.start >= 60000;
  }
}

async function coldCall(gate) {
  if (!window.isSecureContext) throw Error('insecure origin');
  const params = new URLSearchParams(location.search);
  const scenario = params.get('scenario');
  const change = ['healthy','drop-checks','drop-return'].includes(scenario);
  // Balanced offers both media sections on nonzero ports before BUNDLE is
  // negotiated. The worker skips port-zero sections; restart A needs both MIDs.
  const pc = new RTCPeerConnection({bundlePolicy:change ? 'balanced' : 'max-bundle', iceServers:[{urls:'stun:' + params.get('stun')}]});
  const stream = await navigator.mediaDevices.getUserMedia({audio:true, video:{width:320,height:240,frameRate:24}});
  pc.ontrack = ({track}) => {
    const el = document.createElement(track.kind);
    el.autoplay = true;
    el.muted = true;
    el.srcObject = new MediaStream([track]);
    document.body.append(el);
  };
  try {
    for (const track of stream.getTracks()) {
      const transceiver = pc.addTransceiver(track, {direction:'sendrecv',streams:[stream]});
      if (change) {
        const mime = track.kind === 'audio' ? 'audio/opus' : 'video/vp8';
        const codecs = RTCRtpReceiver.getCapabilities(track.kind).codecs.filter(codec => codec.mimeType.toLowerCase() === mime);
        if (!codecs.length) throw Error('missing negotiated codec ' + mime);
        transceiver.setCodecPreferences(codecs);
      }
    }
    if (typeof pc.restartIce !== 'function' || typeof pc.getStats !== 'function') throw Error('missing caller capability');
    const offer = await pc.createOffer();
    const gatherStart = performance.now();
    const gatherUntil = gatherStart + 1000;
    let srflxAt;
    const stunErrors = [];
    pc.onicecandidateerror = e => stunErrors.push(e.errorCode);
    pc.onicecandidate = e => {
      if (e.candidate?.type === 'srflx' && srflxAt === undefined) srflxAt = performance.now();
    };
    await pc.setLocalDescription(offer);
    while (pc.iceGatheringState !== 'complete' && performance.now() < Math.min(gatherUntil, (srflxAt ?? Infinity) + 100))
      await delay(10);
    const posted = pc.localDescription.sdp;
    const diagnostic = {event:'offer-response', scenario, gatheringState:pc.iceGatheringState,
      gatherMs:Math.round(performance.now() - gatherStart), srflxSeen:srflxAt !== undefined,
      candidates:candidateLines(posted), stunErrorsAtPost:[...stunErrors]};
    const response = await fetch('/calls', {method:'POST', headers:{'Content-Type':'application/sdp', ...capabilities}, body:posted});
    diagnostic.status = response.status;
    diagnostic.echoes = Object.fromEntries(Object.keys(capabilities).map(k => [k,response.headers.get(k)]));
    diagnostic.statsCandidates = candidateStats(await pc.getStats());
    gate.samples.push(diagnostic);
    checkOfferStatus(scenario, response.status);
    if (scenario === 'udp-blocked') return;
    checkCapabilities(response.headers);
    const path = response.headers.get('Location');
    const answer = await response.text();
    const candidates = answer.split(/\r?\n/).filter(l => l.startsWith('a=candidate:'));
    if (answer.includes('a=ice-lite') || candidates.length !== 1 || !candidates[0].includes(' typ relay ')) throw Error('invalid full ICE relay answer');
    await pc.setRemoteDescription({type:'answer',sdp:answer});
    const mids = Object.fromEntries(pc.getTransceivers().map(t => [t.receiver.track.kind, t.mid]));
    if (!mids.audio || !mids.video || mids.audio === mids.video) throw Error('missing distinct bundled MIDs');
    const reporter = new ProgressReporter(0, [mids.audio,mids.video]);
    const allocation = params.get('allocation');
    let coldWindow, cut, cutResponses, callerStillAnswered = false;
    const start = performance.now();
    const artifactIDs = new Map();
    while (performance.now() - start < 110000) {
      const stats = await pc.getStats();
      const pair = selected(stats,allocation);
      const audio = decoded(stats, 'audio', mids.audio);
      const video = decoded(stats, 'video', mids.video);
      const now = performance.now();
      gate.samples.push({now, rows:artifactRows(stats, artifactIDs)});
      if (scenario === 'different-ip') {
        if (pair || pc.connectionState === 'connected') throw Error('ineligible path nominated');
        if (now - start > 5000) return;
      } else if (cut !== undefined) {
        if (now - cut >= 15000 && pair?.id === coldWindow.pairID && pair.responsesReceived > cutResponses) callerStillAnswered = true;
        if (now - cut >= 34000) {
          if (!callerStillAnswered) throw Error('no Chrome-side check responses after the cut');
          const stopped = await fetch('/stopped');
          if (stopped.status !== 204) throw Error('worker still sending with browser open');
          return;
        }
      } else {
        const progress = reporter.observe(now,pair?.id,audio,video);
        if (progress && !coldWindow) {
          await reporter.post(path,progress);
          coldWindow = new ColdCarrierWindow(allocation,now,pair,audio,video);
          if (change) {
            await changeCall(gate, pc, path, mids, params, pair.id, artifactIDs);
            return;
          }
        }
        if (coldWindow?.observe(now,stats,audio,video)) {
          const r = await fetch('/cut', {method:'POST'});
          if (r.status !== 204) throw Error('consent cut failed');
          cut = now;
          cutResponses = pair.responsesReceived;
        }
      }
      await delay(500);
    }
    throw Error('call did not complete within fixture budget');
  } finally {
    pc.close();
    for (const track of stream.getTracks()) track.stop();
  }
}

if (typeof module !== 'undefined') module.exports = {candidateLines, candidateStats, artifactRows, selected, decoded, ColdCarrierWindow, ProgressReporter, checkCapabilities, checkOfferStatus};
if (typeof window !== 'undefined') {
  window.gate = {samples:[],done:false,error:''};
  coldCall(window.gate).catch(err => {window.gate.error = String(err);}).finally(() => {window.gate.done = true;});
}
