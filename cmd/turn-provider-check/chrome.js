'use strict';

function gatheredIPv4(sdp) {
  return /^a=candidate:.* udp \d+ [\d.]+ \d+ typ srflx\b/im.test(sdp);
}

function returnedAudio(stats, address, port) {
  const rows = [...stats.values()];
  const transport = rows.find(r => r.type === 'transport' && r.selectedCandidatePairId);
  const pair = stats.get(transport?.selectedCandidatePairId);
  const remote = stats.get(pair?.remoteCandidateId);
  return pair?.state === 'succeeded' && pair.nominated && remote?.candidateType === 'relay' &&
    remote.address === address && remote.port === port && rows.some(r => r.type === 'inbound-rtp' &&
      r.kind === 'audio' && r.transportId === transport.id && r.totalSamplesReceived > r.concealedSamples);
}

async function measure() {
  window.probeStep = 1;
  const params = new URLSearchParams(location.search);
  const pc = new RTCPeerConnection({iceServers: [{urls: params.get('stun')}]});
  const tone = new AudioContext();
  const source = tone.createOscillator();
  const output = tone.createMediaStreamDestination();
  source.connect(output);
  source.start();
  await tone.resume();
  window.probeCall = {pc, tone, source}; // Keep the live association for the worker check.
  pc.ontrack = ({track}) => {
    const sink = new Audio();
    sink.srcObject = new MediaStream([track]);
    window.probeCall.sink = sink;
    sink.play().catch(() => {});
  };
  pc.addTrack(output.stream.getAudioTracks()[0], output.stream);
  await pc.setLocalDescription(await pc.createOffer());
  const pause = ms => new Promise(resolve => setTimeout(resolve, ms));
  while (pc.iceGatheringState !== 'complete' &&
         !gatheredIPv4(pc.localDescription.sdp)) {
    await pause(20);
  }
  if (!gatheredIPv4(pc.localDescription.sdp)) return 'no_srflx';
  window.probeStep = 2;
  const res = await fetch('/calls', {method: 'POST', headers: {'Content-Type': 'application/sdp'}, body: pc.localDescription.sdp});
  if (res.status !== 201) return 'placement_failed';
  await pc.setRemoteDescription({type: 'answer', sdp: await res.text()});
  for (;;) {
    if (pc.connectionState === 'failed' || pc.iceConnectionState === 'failed') return 'connect_failed';
    if (pc.connectionState === 'connected') window.probeStep = 3;
    const stats = await pc.getStats();
    if (returnedAudio(stats, params.get('address'), Number(params.get('port')))) return 'audio';
    await pause(40);
  }
}
if (typeof module !== 'undefined') module.exports = {gatheredIPv4, returnedAudio};
else measure().then(result => { window.probeResult = result; }, () => {
  window.probeResult = ['gather_failed', 'connect_failed', 'audio_failed'][window.probeStep - 1];
});
