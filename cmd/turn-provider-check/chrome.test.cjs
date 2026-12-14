const test = require('node:test');
const assert = require('node:assert/strict');
const {gatheredIPv4, returnedAudio} = require('./chrome.js');

test('Chrome waits for IPv4 UDP srflx on its STUN-only connection', () => {
  const candidate = 'a=candidate:1 1 udp 123 192.0.2.1 1234 typ srflx raddr 10.0.0.1 rport 1234';
  assert.ok(gatheredIPv4(candidate));
  for (const sdp of [candidate.replace('srflx', 'host'), candidate.replace('udp', 'tcp'),
    candidate.replace('192.0.2.1', '2001:db8::1')]) assert.equal(gatheredIPv4(sdp), false);
});

test('Chrome requires non-concealed audio on the nominated provider relay', () => {
  const stats = new Map([
    ['transport', {type: 'transport', id: 'transport', selectedCandidatePairId: 'pair'}],
    ['pair', {state: 'succeeded', nominated: true, remoteCandidateId: 'remote'}],
    ['remote', {candidateType: 'relay', address: '192.0.2.1', port: 40001}],
    ['audio', {type: 'inbound-rtp', kind: 'audio', transportId: 'transport', totalSamplesReceived: 96, concealedSamples: 48}],
  ]);
  const received = () => returnedAudio(stats, '192.0.2.1', 40001);
  assert.ok(received());
  for (const [id, patch] of [['pair', {nominated: false}], ['remote', {candidateType: 'host'}],
    ['remote', {port: 40002}], ['audio', {transportId: 'retired'}], ['audio', {concealedSamples: 96}]]) {
    const saved = stats.get(id);
    stats.set(id, {...saved, ...patch});
    assert.equal(received(), false);
    stats.set(id, saved);
  }
});
