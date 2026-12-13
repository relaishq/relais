'use strict';
const test = require('node:test');
const assert = require('node:assert/strict');
const {candidateLines, candidateStats, artifactRows, selected, decoded, ProgressReporter, checkCapabilities} = require('./caller.js');
const {RestartDecode, DecodeGaps, oldPairResult, applyChange} = require('./change.js');

test('restart exchange admits lite on R1 and fresh full ICE on the original allocation', async t => {
  const allocation = '192.0.2.11:45678', mids = {audio:'0',video:'1'};
  const pc = {currentRemoteDescription:{sdp:'a=ice-ufrag:old\r\na=ice-pwd:old\r\n'}, iceGatheringState:'complete',
    restartIce(){}, async createOffer(){return {type:'offer',sdp:'offer'};},
    async setLocalDescription(offer){this.localDescription = offer;},
    async setRemoteDescription(answer){this.currentRemoteDescription = answer;}};
  let generation = 1, addr = '192.0.2.12 45486', type = 'host', lite = true;
  const response = () => new Response('a=ice-ufrag:new'+generation+'\r\na=ice-pwd:fresh'+generation+'\r\n' +
    (lite ? 'a=ice-lite\r\n' : '') + 'a=candidate:1 1 udp 123 ' + addr + ' typ ' + type + '\r\n',
    {headers:{'Relais-Relay-Generation':String(generation),'Relais-Relay-Confirmation':'decode','Relais-Required-Mids':'["0","1"]'}});
  t.mock.method(globalThis,'fetch',async (url, options) => {
    assert.equal(url, '/calls/id/ice-restart?generation=' + generation);
    assert.equal(options.body,'offer');
    return response();
  });
  const restart = () => applyChange(pc,'/calls/id',mids,new URLSearchParams({allocation}),generation,()=>{});
  assert.equal((await restart()).endpoint,'192.0.2.12:45486');
  await assert.rejects(restart(),/did not replace/);
  generation = 2; type = 'relay'; addr = '192.0.2.11 45679'; lite = false;
  await assert.rejects(restart(),/unexpected restart answer/);
  addr = '192.0.2.11 45678'; lite = true;
  await assert.rejects(restart(),/unexpected restart answer/);
  lite = false;
  assert.equal((await restart()).endpoint,allocation);
});

test('restart A requires both halves of fresh receive and decode on both MIDs', () => {
  const point = n => ({audio:n*2400, video:n, audioPackets:n, videoPackets:n, rate:48000});
  const run = (middle, end, pair = 'target') => {
    const witness = new RestartDecode();
    witness.observe(0,'target',point(50));
    witness.observe(501,'target',point(51));
    witness.observe(1001,'target',middle);
    return witness.observe(1501,pair,end);
  };
  assert.equal(run(point(52),point(53)),true);
  for (const key of ['audio','video','audioPackets','videoPackets']) {
    assert.equal(run({...point(52),[key]:point(51)[key]},point(53)),false);
    assert.equal(run(point(52),{...point(53),[key]:point(52)[key]}),false);
  }
  assert.equal(run(point(52),{...point(53),audio:point(51).audio+4799}),false);
  assert.equal(run(point(52),point(53),'replacement'),false);
  assert.equal(run(point(52),point(53),null),false);
});

test('decode gaps include intervals spanning the event and a stalled track', () => {
  const gaps = new DecodeGaps();
  gaps.observe(0,{audio:1,video:1},'baseline');
  gaps.observe(42,{audio:2,video:2},'baseline');
  gaps.observe(66,{audio:3,video:2},'change');
  gaps.observe(5042,{audio:4,video:3},'change');
  assert.deepEqual(gaps.max,{baseline:{audio:42,video:42},change:{audio:4976,video:5000}});
});

test('old pair results distinguish missed sampling from a dropped pair', () => {
  const trial = {oldPair:'g0',old:0,absent:0,other:0};
  assert.equal(oldPairResult(trial),'unobserved');
  assert.equal(oldPairResult({...trial,absent:1}),'absent');
  assert.equal(oldPairResult({...trial,old:1}),'retained-in-samples');
  assert.equal(oldPairResult({...trial,old:1,other:1}),'intermittent');
});

test('both capability echoes are mandatory', () => {
  const headers = new Headers({'Relais-Relay-Change':'true','Relais-Media-Progress':'true'});
  checkCapabilities(headers);
  for (const key of headers.keys()) {
    const missing = new Headers(headers);
    missing.delete(key);
    assert.throws(() => checkCapabilities(missing));
  }
});
test('selected nominated relay must match actual allocation address and port', () => {
  const pair = {id:'p',type:'candidate-pair',nominated:true,state:'succeeded',remoteCandidateId:'r'};
  const remote = {address:'192.0.2.10',port:33333,candidateType:'relay'};
  const rows = new Map([['t',{type:'transport',selectedCandidatePairId:'p'}],['p',pair],['r',remote]]);
  const addr = '192.0.2.10:33333';
  assert.equal(selected(rows,addr),pair);
  assert.equal(selected(rows,'192.0.2.10:33332'),undefined);
  for (const [row,key,bad] of [[remote,'candidateType','host'],[pair,'nominated',false],[pair,'state','waiting']]) {
    const old = row[key]; row[key] = bad;
    assert.equal(selected(rows,addr),undefined);
    row[key] = old;
  }
});
test('A requires fresh decoded audio and video on the same pair after grace', () => {
  const track = {type:'inbound-rtp',kind:'audio',mid:'a',totalSamplesReceived:1000,concealedSamples:900};
  assert.equal(decoded(new Map([['a',track]]),'audio','a'),100);
  const r = new ProgressReporter(2,['a','v']);
  assert.equal(r.observe(0,'p',5,1),undefined);
  assert.equal(r.observe(500,'p',100,20),undefined);
  assert.equal(r.observe(1000,'p',102,20),undefined);
  assert.equal(r.observe(1001,'next',102,23),undefined);
  assert.equal(r.observe(1501,'next',104,24),undefined);
  assert.equal(r.observe(1900,'next',106,25),undefined);
  assert.deepEqual(r.observe(2001,'next',107,26),{generation:2,decoded_mids:['a','v']});
});
test('reporter posts the generation and MIDs and requires a 204 acknowledgement', async t => {
  const reporter = new ProgressReporter(2,['audio','video']);
  const report = {generation:2, decoded_mids:['audio','video']};
  let status = 204;
  t.mock.method(globalThis,'fetch',async (url, opts) => {
    assert.equal(url,'/calls/id/media-progress');
    assert.equal(opts.method,'POST');
    assert.equal(opts.headers['Content-Type'],'application/json');
    assert.deepEqual(JSON.parse(opts.body),report);
    return {status};
  });
  await reporter.post('/calls/id',report);
  status = 409;
  await assert.rejects(reporter.post('/calls/id',report));
});

test('offer diagnostics keep BUNDLE placement and candidate details without identifying extensions', () => {
  const sdp = [
    'a=ice-pwd:secret', 'a=group:BUNDLE 0 1', 'm=audio 9 UDP/TLS/RTP/SAVPF 111', 'a=mid:0',
    'a=candidate:foo 1 UDP 100 device.local 49152 typ host generation 0 ufrag secret',
    'a=candidate:bar 1 udp 99 192.0.2.2 40000 typ srflx raddr 10.1.2.3 rport 49152',
    'm=video 0 UDP/TLS/RTP/SAVPF 96', 'a=mid:1', 'a=candidate:baz 2 tcp 50 2001:db8::1 9 typ host tcptype active',
  ];
  assert.deepEqual(candidateLines(sdp.join('\r\n')), [
    'a=group:BUNDLE 0 1', 'm=audio 9', 'a=mid:0', 'a=candidate:<foundation> 1 UDP 100 <mDNS> 49152 typ host',
    'a=candidate:<foundation> 1 udp 99 192.0.2.2 40000 typ srflx',
    'm=video 0', 'a=mid:1', 'a=candidate:<foundation> 2 tcp 50 <IPv6> 9 typ host',
  ]);
  const report = [{type:'local-candidate', candidateType:'srflx', protocol:'udp', address:'192.0.2.2',
    port:40000, relatedAddress:'10.1.2.3', relatedPort:49152, usernameFragment:'secret', url:'private'},
    {type:'transport'}];
  assert.deepEqual(candidateStats(report), [{type:'local-candidate',candidateType:'srflx',protocol:'udp',
    address:'192.0.2.2',port:40000,relatedAddress:'<IPv4>',relatedPort:49152}]);
});

test('uploaded stats retain pair links, consent counts and decoded media across redacted samples', () => {
  const report = [
    {type:'local-candidate',id:'private-local',address:'private.local',relatedAddress:'10.0.0.5',url:'private-url'},
    {type:'remote-candidate',id:'private-remote',candidateType:'relay',address:'192.0.2.11',port:34567},
    {type:'candidate-pair',id:'private-pair',localCandidateId:'private-local',remoteCandidateId:'private-remote',
      nominated:true,state:'succeeded',responsesReceived:9},
    {type:'transport',id:'private-transport',selectedCandidatePairId:'private-pair',iceLocalUsernameFragment:'private-ufrag'},
    {type:'inbound-rtp',id:'private-audio',kind:'audio',mid:'0',totalSamplesReceived:456,concealedSamples:12},
    {type:'inbound-rtp',id:'private-video',kind:'video',mid:'1',framesDecoded:23},
    {type:'certificate',id:'private-cert',base64Certificate:'private-cert-data'},
  ].map(r => ({...r, usernameFragment:'private-ufrag', futureField:'private-data'}));
  const ids = new Map();
  const rows = artifactRows(report, ids);
  assert.doesNotMatch(JSON.stringify(rows), /private|10\.0\.0\.5/);
  assert.equal(rows.length, 6);
  const saved = new Map(rows.map(r => [r.id,r]));
  const pair = selected(saved, '192.0.2.11:34567');
  assert.equal(pair.responsesReceived, 9);
  assert.equal(saved.get(pair.localCandidateId).address, '<mDNS>');
  assert.equal(saved.get(pair.localCandidateId).relatedAddress, '<IPv4>');
  assert.equal(decoded(saved, 'audio','0'), 444);
  assert.equal(decoded(saved, 'video','1'), 23);
  assert.deepEqual(artifactRows([...report].reverse(), ids).reverse(), rows);
});
