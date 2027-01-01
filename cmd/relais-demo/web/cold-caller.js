'use strict';
((root) => {
  function configuration(stun) {
    if (stun && !/^stun:[^/\s?#@]+$/i.test(stun)) throw Error('Expected a stun: URL');
    return {iceServers: stun ? [{urls:stun}] : [], bundlePolicy:'balanced', rtcpMuxPolicy:'require'};
  }

  // Keep the initial and restart offers on the worker's Opus and VP8 codecs.
  // Chrome can otherwise change its payload list after applying the answer.
  function addMedia(pc, track, stream) {
    const transceiver = pc.addTransceiver(track, {direction:'sendrecv',streams:[stream]});
    if (!transceiver?.setCodecPreferences) return;
    const mime = track.kind === 'audio' ? 'audio/opus' : 'video/vp8';
    const codecs = RTCRtpReceiver.getCapabilities(track.kind).codecs.filter(codec => codec.mimeType.toLowerCase() === mime);
    if (!codecs.length) throw Error('missing negotiated codec ' + mime);
    transceiver.setCodecPreferences(codecs);
  }

  async function gather(pc, offer, now = () => performance.now(), sleep = ms => new Promise(r => setTimeout(r, ms))) {
    const start = now();
    let deadline = start + 1000, srflxSeen = false;
    const candidate = event => {
      if (!srflxSeen && event.candidate?.type === 'srflx') {
        srflxSeen = true;
        deadline = Math.min(deadline, now() + 100);
      }
    };
    pc.addEventListener('icecandidate', candidate);
    try {
      await pc.setLocalDescription(offer);
      while (pc.iceGatheringState !== 'complete' && now() < deadline)
        await sleep(Math.min(10, deadline - now()));
      return {sdp:pc.localDescription.sdp, gatherMs:Math.round(now() - start), srflxSeen};
    } finally {
      pc.removeEventListener('icecandidate', candidate);
    }
  }

  async function createHeaders(pc, hostWait = false) {
    const headers = {'Content-Type':'application/sdp'};
    if (typeof pc.restartIce === 'function') {
      headers['Relais-Relay-Change'] = 'true';
      // After gathering, transport rows can exist before nomination. Without
      // them we cannot bind decoded MIDs to a selected pair on restart.
      if (typeof pc.getStats === 'function' && typeof pc.getTransceivers === 'function') {
        const stats = await pc.getStats();
        if ([...stats.values()].some(row => row.type === 'transport')) headers['Relais-Media-Progress'] = 'true';
      }
    }
    // Omit Relais-Request-ID on each new create. Signal mints the bound ID.
    if (hostWait) headers['Relais-Cold-Carrier'] = 'off';
    return headers;
  }

  function accepted(requested, headers, answer) {
    const restart = headers.get('Relais-Relay-Change') === 'true';
    const decode = headers.get('Relais-Media-Progress') === 'true';
    const carrier = /^a=candidate:.* typ relay\b/im.test(answer);
    if (carrier && requested['Relais-Cold-Carrier'] === 'off') throw Error('Unexpected carrier answer on host-wait create');
    const requestedDecode = requested['Relais-Media-Progress'] === 'true';
    const missingEcho = (decode && !restart) || (restart && requestedDecode && !decode);
    if (missingEcho) throw Error('relay_unsupported: missing capability echo');
    const mode = {carrier, restart:restart && requested['Relais-Relay-Change'] === 'true', decode:decode && requestedDecode};
    if (carrier && !(mode.restart && mode.decode)) throw Error('relay_unsupported: missing capability echo');
    return mode;
  }

  function inboundTrack(rows, kind, mid, transportId) {
    let newest;
    for (const row of rows) {
      if (row.type !== 'inbound-rtp' || row.mid !== mid || row.kind !== kind) continue;
      if (transportId && row.transportId !== transportId) continue;
      if (!newest || (row.lastPacketReceivedTimestamp ?? -Infinity) > (newest.lastPacketReceivedTimestamp ?? -Infinity)) newest = row;
    }
    return newest;
  }

  function streamChanged(previous, current) {
    return !previous || current.id !== previous.id || current.raw.some((n,i) => n < previous.raw[i]);
  }

  // C0's receive grace followed by two advancing half-second intervals.
  // Reset all MIDs together when the pair, inbound stream or raw counters change.
  class DecodeWindow {
    observe(now, pair, tracks) {
      if (!pair || !tracks.length || tracks.some(t => !t.raw.every(Number.isFinite) || !Number.isFinite(t.output) || !(t.minimum > 0 && Number.isFinite(t.minimum)))) {
        this.last = undefined;
        return false;
      }
      if (!this.last || pair !== this.pair || tracks.some((t,i) => streamChanged(this.last[i], t))) {
        this.pair = pair;
        this.start = now;
        this.base = this.middle = undefined;
        this.high = tracks.map(t => t.output);
      }
      this.last = tracks;
      const point = tracks.map((t,i) => {
        this.high[i] = Math.max(this.high[i], t.output);
        return {...t, output:this.high[i]};
      });
      if (now - this.start < 500) return false;
      const prev = this.middle ?? this.base;
      if (prev && now - prev.now < 500) return false;
      if (!prev || point.some((t,i) => t.output <= prev.point[i].output || t.packets <= prev.point[i].packets)) {
        this.base = {now, point};
        this.middle = undefined;
        return false;
      }
      const ready = !!this.middle && point.every((t,i) => t.output - this.base.point[i].output >= t.minimum);
      this.base = prev;
      this.middle = {now, point};
      return ready;
    }
  }

  function progressReporter(pc, response, answer, expectedGeneration) {
    const generation = Number(response.headers.get('Relais-Relay-Generation'));
    const mids = JSON.parse(response.headers.get('Relais-Required-Mids'));
    const kinds = new Map(pc.getTransceivers().map(t => [t.mid, t.receiver.track.kind]));
    const candidates = answer.match(/^a=candidate:.*$/gim) || [];
    if (candidates.length !== 1) throw Error('Expected one bundled restart candidate');
    const target = /^a=candidate:\S+ 1 udp \d+ (\S+) (\d+) typ (\w+)/i.exec(candidates[0]);
    const ufrag = /^a=ice-ufrag:(\S+)/m.exec(answer)?.[1];
    if (!target || !Number.isSafeInteger(generation) || generation <= 0 ||
        (expectedGeneration && generation !== expectedGeneration) ||
        response.headers.get('Relais-Relay-Confirmation') !== 'decode' ||
        !Array.isArray(mids) || !mids.length || new Set(mids).size !== mids.length ||
        mids.some(mid => !['audio','video'].includes(kinds.get(mid)))) throw Error('Invalid restart decode contract');
    const witness = new DecodeWindow();
    return {generation, observe(now, rows, previousPairs) {
      const transport = rows.find(r => r.type === 'transport' && r.selectedCandidatePairId);
      const pair = rows.find(r => r.type === 'candidate-pair' && r.id === transport?.selectedCandidatePairId);
      const remote = rows.find(r => r.type === 'remote-candidate' && r.id === pair?.remoteCandidateId);
      // Safari's stats have no remote address. The restart's ufrag, which is
      // new in each answer, then ties the candidate to this answer.
      const ours = remote?.address ? remote.address === target[1] : !!ufrag && remote?.usernameFragment === ufrag;
      const selected = pair?.nominated && pair.state === 'succeeded' && !previousPairs.has(pair.id) &&
        ours && remote.port === Number(target[2]) && remote.candidateType === target[3];
      const tracks = mids.map(mid => {
        const kind = kinds.get(mid);
        const r = inboundTrack(rows,kind,mid,transport?.id);
        const packets = r?.packetsReceived;
        if (kind === 'video') return {id:r?.id, packets, output:r?.framesDecoded, raw:[packets,r?.framesDecoded], minimum:1};
        const rate = rows.find(c => c.type === 'codec' && c.id === r?.codecId)?.clockRate;
        return {id:r?.id, packets, output:r?.totalSamplesReceived - r?.concealedSamples,
          raw:[packets,r?.totalSamplesReceived,r?.concealedSamples], minimum:rate > 0 ? rate / 10 : Infinity};
      });
      if (witness.observe(now,selected && pair.id,tracks)) return {generation, decoded_mids:mids};
    }};
  }

  const api = {configuration, addMedia, gather, createHeaders, accepted, inboundTrack, streamChanged, DecodeWindow, progressReporter};
  if (typeof module !== 'undefined') module.exports = api;
  else root.relaisColdCaller = api;
})(typeof window === 'undefined' ? globalThis : window);
