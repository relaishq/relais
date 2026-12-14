'use strict';
const test = require('node:test');
const assert = require('node:assert/strict');
const {candidateLines, candidateStats, artifactRows, selected, ColdCarrierWindow, postProgress, checkCapabilities, checkOfferStatus} = require('./caller.js');
const {decodePoint, RestartDecode, DecodeGaps, oldPairResult, inboundTrack, applyChange} = require('./change.js');

test('blocked UDP requires a 422 and reachable scenarios require a 201', () => {
  checkOfferStatus('udp-blocked', 422);
  checkOfferStatus('port-change', 201);
  assert.throws(() => checkOfferStatus('udp-blocked', 201), /expected HTTP 422/);
  assert.throws(() => checkOfferStatus('udp-blocked', 500), /expected HTTP 422/);
  assert.throws(() => checkOfferStatus('port-change', 422), /expected HTTP 201/);
});

test('restart exchange admits lite on R1 and fresh full ICE on the original allocation', async t => {
  const allocation = '192.0.2.11:45678', mids = {audio:'0',video:'1'};
  const pc = {currentRemoteDescription:{sdp:'a=ice-ufrag:old\r\na=ice-pwd:old\r\na=candidate:2 1 udp 100 192.0.2.11 45678 typ relay\r\n'}, iceGatheringState:'complete',
    restartIce(){}, async createOffer(){return {type:'offer',sdp:'offer'};},
    async setLocalDescription(offer){this.localDescription = offer;},
    async setRemoteDescription(answer){this.currentRemoteDescription = answer;}};
  let generation = 1, priority = 101, addr = '192.0.2.12 45486', type = 'host', lite = true;
  const response = () => new Response('a=ice-ufrag:new'+generation+'\r\na=ice-pwd:fresh'+generation+'\r\n' +
    (lite ? 'a=ice-lite\r\n' : '') + 'a=candidate:1 1 udp ' + priority + ' ' + addr + ' typ ' + type + '\r\n',
    {headers:{'Relais-Relay-Generation':String(generation),'Relais-Relay-Confirmation':'decode','Relais-Required-Mids':'["0","1"]'}});
  t.mock.method(globalThis,'fetch',async (url, options) => {
    assert.equal(url, '/calls/id/ice-restart?generation=' + generation);
    assert.equal(options.body,'offer');
    return response();
  });
  const restart = () => applyChange(pc,'/calls/id',mids,new URLSearchParams({allocation}),generation,(at,posted)=>{
    assert.ok(Number.isFinite(at));
    assert.equal(posted,'offer');
  });
  assert.equal((await restart()).endpoint,'192.0.2.12:45486');
  await assert.rejects(restart(),/did not replace/);
  generation = 2; priority = 102; type = 'relay'; addr = '192.0.2.11 45679'; lite = false;
  await assert.rejects(restart(),/unexpected restart answer/);
  addr = '192.0.2.11 45678'; lite = true;
  await assert.rejects(restart(),/unexpected restart answer/);
  lite = false;
  assert.equal((await restart()).endpoint,allocation);
  generation = 3; lite = true; addr = '192.0.2.12 45486'; type = 'host';
  await assert.rejects(restart(), /candidate priority/);
  priority = 103;
  assert.equal((await restart()).endpoint,'192.0.2.12:45486');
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

test('concealment and replacement stats preserve the gap until fresh output', () => {
  const gaps = new DecodeGaps();
  const sample = (now, id, total, concealed, packets) => gaps.observe(now,
    {audioId:id, audioTotal:total, audioConcealed:concealed, audio:total-concealed, audioPackets:packets},
    now < 100 ? 'baseline' : 'change');
  sample(0,'original',1000,0,1);
  sample(50,'original',1500,0,2);
  sample(100,'original',1500,200,2);
  sample(150,'original',1700,200,2);
  sample(200,'replacement',8000,0,10);
  sample(500,'replacement',8000,0,10);
  assert.equal(gaps.max.change.audio,450);
  sample(1000,'replacement',8500,0,11);
  assert.equal(gaps.max.change.audio,950);
});

test('an open video stall contributes to the maximum through the last sample', () => {
  const gaps = new DecodeGaps();
  gaps.observe(0,{audio:1,video:1},'baseline');
  gaps.observe(100,{audio:2,video:2},'baseline');
  for (let now = 200; now <= 2900; now += 100) {
    gaps.observe(now,{audio:now,video:2},'change');
  }
  assert.deepEqual(gaps.max.change,{audio:100,video:2800});
  gaps.observe(3000,{audio:3000},'change');
  assert.deepEqual(gaps.max.change,{audio:100,video:2900});
});

test('a new inbound stats object needs two fresh intervals before A', () => {
  const witness = new RestartDecode();
  const observe = (now,audioId,n) => witness.observe(now,'pair',{
    audioId,videoId:'video',audio:n*4800,video:n,audioPackets:n,videoPackets:n,rate:48000,
    audioTotal:n*4800,audioConcealed:0});
  assert.equal(observe(0,'old',1),false);
  assert.equal(observe(500,'old',2),false);
  assert.equal(observe(1000,'old',3),false);
  assert.equal(observe(1500,'new',10),false);
  assert.equal(observe(2000,'new',11),false);
  assert.equal(observe(2500,'new',12),false);
  assert.equal(observe(3000,'new',13),true);
});

test('select the latest inbound stream for its MID even when a retired row remains', () => {
  const row = {type:'inbound-rtp', kind:'video', mid:'1', id:'retired', lastPacketReceivedTimestamp:300};
  const current = {...row, id:'current', lastPacketReceivedTimestamp:500};
  const other = {...row, mid:'2', lastPacketReceivedTimestamp:800};
  assert.equal(inboundTrack([row,other,current],'video','1'),current);
  assert.equal(inboundTrack([current,other,row],'video','1'),current);
});

test('same-ID raw resets start a new window and a concealment rebound cannot confirm audio', () => {
  const witness = new RestartDecode();
  const observe = (now, count, concealed, n) => witness.observe(now,'pair',{
    audioId:'a',videoId:'v', audioTotal:count,audioConcealed:concealed,audio:count-concealed,
    video:n,audioPackets:n,videoPackets:n,rate:48000});
  assert.equal(observe(0,30000,0,10),false);
  assert.equal(observe(500,32000,10000,11),false);
  assert.equal(observe(1000,36000,10000,12),false);
  assert.equal(observe(1500,40000,10000,13),false);
  assert.equal(observe(2000,50000,10000,14),false);
  assert.equal(observe(2500,250,0,1),false);
  assert.equal(observe(3000,1000,0,2),false);
  assert.equal(observe(3500,4000,0,3),false);
  assert.equal(observe(4000,7000,0,4),true);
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
  const rollback = {...pair,id:'g2'};
  rows.set(rollback.id,rollback);
  assert.equal(selected(rows,addr,'relay',[pair.id]),undefined);
  rows.get('t').selectedCandidatePairId = rollback.id;
  assert.equal(selected(rows,addr,'relay',[pair.id]),rollback);
  rows.get('t').selectedCandidatePairId = pair.id;
  assert.equal(selected(rows,'192.0.2.10:33332'),undefined);
  for (const [row,key,bad] of [[remote,'candidateType','host'],[pair,'nominated',false],[pair,'state','waiting']]) {
    const old = row[key]; row[key] = bad;
    assert.equal(selected(rows,addr),undefined);
    row[key] = old;
  }
});
const carrierEndpoint = '192.0.2.11:44024';
const confirmedPair = {id:'p',type:'candidate-pair',remoteCandidateId:'r',nominated:true,state:'succeeded',responsesReceived:12};
function carrierStats(pair, port = 44024) {
  const rows = new Map([['t',{type:'transport',selectedCandidatePairId:pair?.id}],
    ['r',{type:'remote-candidate',candidateType:'relay',address:'192.0.2.11',port}]]);
  if (pair) rows.set(pair.id,pair);
  return rows;
}
test('cold carrier decode continues across a pending check on the established pair', () => {
  const window = new ColdCarrierWindow(carrierEndpoint,0,confirmedPair,0,0);
  const checking = carrierStats({...confirmedPair,state:'in-progress',requestsSent:13,responsesReceived:12});
  const answered = carrierStats({...confirmedPair,requestsSent:13,responsesReceived:13});
  assert.equal(selected(checking,carrierEndpoint),undefined, 'a pending check cannot establish cold A');
  assert.equal(window.observe(500,checking,1,1),false);
  assert.equal(window.observe(1000,answered,2,2),false);
  for (let now = 2500; now < 60000; now += 2500) {
    assert.equal(window.observe(now,answered,now,now),false);
  }
  assert.equal(window.observe(59500,answered,59500,59500),false);
  const finalCheck = carrierStats({...confirmedPair,state:'in-progress',requestsSent:14,responsesReceived:13});
  assert.equal(window.observe(60000,finalCheck,60000,60000),false);
  assert.equal(window.observe(60500,carrierStats({...confirmedPair,responsesReceived:14}),60500,60500),true);
});
test('cold carrier window rejects pair loss, stalled checks and stalled decode', () => {
  const window = () => new ColdCarrierWindow(carrierEndpoint,0,confirmedPair,0,0);
  for (const report of [carrierStats(),carrierStats({...confirmedPair,id:'other'}),
    carrierStats({...confirmedPair,nominated:false}),carrierStats(confirmedPair,44025),
    carrierStats({...confirmedPair,state:'failed'}),carrierStats({...confirmedPair,state:'waiting'})]) {
    assert.throws(() => window().observe(500,report,1,1));
  }
  const checking = carrierStats({...confirmedPair,state:'in-progress'});
  assert.throws(() => window().observe(2500,checking,5,5),/check did not succeed/);
  const unanswered = window();
  unanswered.observe(500,checking,1,1);
  assert.throws(() => unanswered.observe(1000,carrierStats(confirmedPair),2,2),/fresh response/);
  for (const [audio, video] of [[5,0],[0,5]]) {
    assert.throws(() => window().observe(2500,carrierStats(confirmedPair),audio,video),/decode stopped/);
  }
});
test('cold A uses the selected transport and two intervals of fresh packet and decode progress', () => {
  const witness = new RestartDecode();
  const mids = {audio:'a',video:'v'};
  function observe(now, packets, video) {
    const rows = [{type:'inbound-rtp',kind:'audio',mid:'a',id:'wrong',transportId:'old',lastPacketReceivedTimestamp:99000},
      {type:'inbound-rtp',kind:'audio',mid:'a',id:'audio',transportId:'new',totalSamplesReceived:now*48+900,
        concealedSamples:900,packetsReceived:packets,codecId:'opus'}, {id:'opus',clockRate:48000},
      {type:'inbound-rtp',kind:'video',mid:'v',id:'video',transportId:'new',framesDecoded:video,packetsReceived:packets}];
    const point = decodePoint(new Map(rows.map(r=>[r.id,r])),{transportId:'new'},mids);
    assert.equal(point.audio,now*48);
    return witness.observe(now,'pair',point);
  }
  assert.equal(observe(0,1,1),false);
  assert.equal(observe(500,2,2),false);
  assert.equal(observe(1000,2,3),false);
  assert.equal(observe(1500,3,4),false);
  assert.equal(observe(2000,4,5),true);
});
test('reporter posts the generation and MIDs and requires a 204 acknowledgement', async t => {
  const report = {generation:2, decoded_mids:['audio','video']};
  let status = 204;
  t.mock.method(globalThis,'fetch',async (url, opts) => {
    assert.equal(url,'/calls/id/media-progress');
    assert.equal(opts.method,'POST');
    assert.equal(opts.headers['Content-Type'],'application/json');
    assert.deepEqual(JSON.parse(opts.body),report);
    return {status};
  });
  await postProgress('/calls/id',report);
  status = 409;
  await assert.rejects(postProgress('/calls/id',report));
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
    {type:'remote-candidate',id:'private-remote',candidateType:'relay',priority:50331647,address:'192.0.2.11',port:34567},
    {type:'candidate-pair',id:'private-pair',localCandidateId:'private-local',remoteCandidateId:'private-remote',
      nominated:true,state:'succeeded',responsesReceived:9},
    {type:'transport',id:'private-transport',selectedCandidatePairId:'private-pair',iceLocalUsernameFragment:'private-ufrag'},
    {type:'inbound-rtp',id:'private-audio',kind:'audio',mid:'0',totalSamplesReceived:456,concealedSamples:12},
    {type:'inbound-rtp',id:'private-video',kind:'video',mid:'1',framesDecoded:23},
    {type:'outbound-rtp',id:'private-sender',kind:'video',mid:'1',pliCount:2,keyFramesEncoded:3},
    {type:'certificate',id:'private-cert',base64Certificate:'private-cert-data'},
  ].map(r => ({...r, usernameFragment:'private-ufrag', futureField:'private-data'}));
  const ids = new Map();
  const rows = artifactRows(report, ids);
  assert.doesNotMatch(JSON.stringify(rows), /private|10\.0\.0\.5/);
  assert.equal(rows.length, 7);
  assert.equal(rows.find(r => r.type === 'outbound-rtp').keyFramesEncoded,3);
  const saved = new Map(rows.map(r => [r.id,r]));
  const pair = selected(saved, '192.0.2.11:34567');
  assert.equal(pair.responsesReceived, 9);
  assert.equal(saved.get(pair.remoteCandidateId).priority,50331647);
  assert.equal(saved.get(pair.localCandidateId).address, '<mDNS>');
  assert.equal(saved.get(pair.localCandidateId).relatedAddress, '<IPv4>');
  const point = decodePoint(saved,pair,{audio:'0',video:'1'});
  assert.equal(point.audio,444);
  assert.equal(point.video,23);
  assert.deepEqual(artifactRows([...report].reverse(), ids).reverse(), rows);
});
