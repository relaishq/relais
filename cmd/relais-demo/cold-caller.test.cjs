'use strict';
const {test} = require('node:test');
const assert = require('node:assert/strict');
const cold = require('./web/cold-caller.js');
const {Controller} = require('./web/relay-change.js');

test('provider ICE accepts STUN only and gathering ends on completion, first srflx + 100 ms, or 1 s', async () => {
  assert.throws(()=>cold.configuration('turn:fixture.example'));
  assert.deepEqual(cold.configuration(null).iceServers,[]);
  for(const [complete,srflx,expected] of [[20,Infinity,20],[Infinity,50,150],[Infinity,970,1000],[Infinity,Infinity,1000]]){
    let now=0,listener;
    const pc={iceGatheringState:'gathering',localDescription:{sdp:'offer'},
      addEventListener(_,fn){listener=fn;},removeEventListener(_,fn){assert.equal(fn,listener);listener=null;},async setLocalDescription(){}};
    const result=await cold.gather(pc,{},()=>now,async ms=>{
      now+=ms;
      if(now===srflx || now===srflx+10)listener({candidate:{type:'srflx'}});
      if(now===complete)pc.iceGatheringState='complete';
    });
    assert.equal(result.gatherMs,expected);assert.equal(listener,null);
  }
});

test('a carrier answer requires both echoes and an ordinary answer can have none',async()=>{
  const headers=await cold.createHeaders({restartIce(){},getStats(){return new Map([['T',{type:'transport'}]]);},getTransceivers(){}});
  const answer='a=candidate:1 1 udp 100 192.0.2.10 3478 typ relay\r\n';
  assert.equal(cold.accepted(headers,new Headers(),'a=ice-lite').restart,false);
  for(const present of [[],['Relais-Relay-Change'],['Relais-Media-Progress']]){
    const echoes=new Headers(present.map(k=>[k,'true']));
    assert.throws(()=>cold.accepted(headers,echoes,answer),/relay_unsupported/);
  }
  assert.equal(cold.accepted(headers,new Headers(headers),answer).decode,true);
  assert.throws(()=>cold.accepted({...headers,'Relais-Cold-Carrier':'off'},new Headers(headers),answer),/host-wait/);
});

test('restart posts A for every required MID only on the new selected pair and stops after ACK',async()=>{
  const pc={getTransceivers:()=>['audio','video'].map((kind,i)=>({mid:String(i),receiver:{track:{kind}}})),
    async getStats(){return new Map([['old',{type:'candidate-pair',id:'old'}]]);},
    signalingState:'stable',iceGatheringState:'complete',localDescription:{sdp:'offer'},
    addEventListener(){},removeEventListener(){},restartIce(){},async createOffer(){},async setLocalDescription(){},async setRemoteDescription(){}};
  let now=0;
  const posts=[];
  const c=new Controller({pc,path:'/calls/one',decode:true,now:()=>now,end:message=>assert.fail(message),
    request:async(path,req)=>{
      if(path.endsWith('/media-progress')){posts.push(JSON.parse(req.body));return {status:204};}
      assert.equal(path,'/calls/one/ice-restart?generation=2');
      return new Response('a=candidate:1 1 udp 100 192.0.2.11 30000 typ relay\r\n',{headers:{
        'Relais-Relay-Generation':'2','Relais-Required-Mids':'["1","0"]','Relais-Relay-Confirmation':'decode'}});
    }});
  await c.restart({generation:2});
  function observe(pair,port,frames){
    now+=500;
    c.observe([{type:'transport',id:'tr',selectedCandidatePairId:pair},
      {type:'candidate-pair',id:pair,nominated:true,state:'succeeded',remoteCandidateId:'r'},
      {type:'remote-candidate',id:'r',address:'192.0.2.11',port,candidateType:'relay'},
      {type:'codec',id:'opus',clockRate:48000},
      {type:'inbound-rtp',transportId:'tr',id:'a',mid:'0',kind:'audio',totalSamplesReceived:now*48,concealedSamples:0,packetsReceived:now,codecId:'opus'},
      {type:'inbound-rtp',transportId:'tr',id:'v',mid:'1',kind:'video',framesDecoded:frames,packetsReceived:now}]);
  }
  for(let i=0;i<5;i++)observe('old',30000,i);
  for(let i=0;i<5;i++)observe('fresh',30100,i);
  for(let i=0;i<5;i++)observe('fresh',30000,0);
  assert.equal(posts.length,0);
  observe('fresh',30000,1);observe('fresh',30000,2);
  await Promise.resolve();
  observe('fresh',30000,3);
  assert.deepEqual(posts,[{generation:2,decoded_mids:['1','0']}]);
});

test('a caller without transport stats keeps delivery-only relay changes', async () => {
  for (const rows of [[], [{type:'local-candidate',id:'local'}], [{type:'transport',id:'T'}]]) {
    const pc={restartIce(){}, getTransceivers(){}, async getStats(){return new Map(rows.map(row=>[row.id,row]));}};
    const headers=await cold.createHeaders(pc);
    assert.equal(headers['Relais-Relay-Change'],'true');
    assert.equal(headers['Relais-Media-Progress'],rows[0]?.type==='transport'?'true':undefined);
  }
});

test('a decode restart answer has exactly one remote candidate', () => {
  const pc={getTransceivers:()=>[{mid:'v',receiver:{track:{kind:'video'}}}]};
  const response=new Response('',{headers:{'Relais-Required-Mids':'["v"]','Relais-Relay-Generation':'1','Relais-Relay-Confirmation':'decode'}});
  const one='a=candidate:1 1 udp 100 192.0.2.11 30000 typ host\r\n';
  assert.doesNotThrow(()=>cold.progressReporter(pc,response,one,1));
  for(const extra of [one, 'a=candidate:2 1 tcp 100 192.0.2.12 9 typ host tcptype active\r\n'])
    assert.throws(()=>cold.progressReporter(pc,response,one+extra,1),/candidate/);
});

test('decode report ties the new pair to the restart answer, with or without a remote address', () => {
  const answer='a=ice-ufrag:call+2\r\na=candidate:1 1 udp 100 192.0.2.11 30000 typ host\r\n';
  const pc={getTransceivers:()=>[{mid:'v',receiver:{track:{kind:'video'}}}]};
  const response=new Response('',{headers:{'Relais-Required-Mids':'["v"]','Relais-Relay-Generation':'2','Relais-Relay-Confirmation':'decode'}});
  const reports=(remote,previous=[])=>{
    const reporter=cold.progressReporter(pc,response,answer,2);
    let report;
    for(let now=0,n=0;now<=3000;now+=100,n++)report ??= reporter.observe(now,[
      {type:'transport',id:'t',selectedCandidatePairId:'new'},
      {type:'candidate-pair',id:'new',nominated:true,state:'succeeded',remoteCandidateId:'r'},
      {type:'remote-candidate',id:'r',port:30000,candidateType:'host',...remote},
      {type:'inbound-rtp',id:'in',kind:'video',mid:'v',transportId:'t',packetsReceived:n,framesDecoded:n},
    ],new Set(previous));
    return !!report;
  };
  assert.ok(reports({address:'192.0.2.11'}));
  assert.ok(reports({usernameFragment:'call+2'}),'Safari has no address');
  assert.ok(!reports({address:'192.0.2.12',usernameFragment:'call+2'}));
  assert.ok(!reports({usernameFragment:'call+1'}),'an older answer');
  assert.ok(!reports({}));
  assert.ok(!reports({usernameFragment:'call+2',port:30001}));
  assert.ok(!reports({usernameFragment:'call+2'},['new']));
});
