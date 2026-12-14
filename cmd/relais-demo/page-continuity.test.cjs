const {test}=require('node:test');
const assert=require('node:assert/strict');
const fs=require('node:fs');
const vm=require('node:vm');
const A=require('./web/continuity.js');
const M=require('./web/metrics.js');

// Run production page functions in a DOM-free harness. Snapshot tests hold
// media evidence passing to expose a missing required agent verdict.
function page(search='',renderPage=false,status,hash='',storage=new Map()) {
 const element=()=>({addEventListener(){},value:'pattern',replaceChildren(){},append(){},click(){},textContent:''});
 const elements=new Map();
 const context={window:{relaisColdCaller:require('./web/cold-caller.js'),relaisMetrics:M,relaisContinuity:A,addEventListener(){}},document:{getElementById(id){if(!elements.has(id))elements.set(id,element());return elements.get(id);},createElement:element,addEventListener(){},removeEventListener(){},hidden:false},AbortController,AbortSignal,sessionStorage:{getItem:key=>storage.get(key) || null,setItem:(key,value)=>storage.set(key,value)},location:{pathname:'/',search,hash},history:{replaceState(...args){context.replacedHistory=args;}},URLSearchParams,Headers,Blob,URL:{createObjectURL(blob){context.savedBlob=blob;return 'blob:test';},revokeObjectURL(){}},performance:{now:()=>10000,timeOrigin:0},setInterval(){},clearInterval(){},clearTimeout(){},setTimeout(fn,ms){if(ms===10000){context.uploadTimer=fn;return 10;}fn();},fetch:async()=>{if(status)return {ok:true,text:async()=>JSON.stringify(status)};throw new Error('status unavailable');}};
 const source=fs.readFileSync(require.resolve('./web/demo.js'),'utf8');
 const instrument=`
 window.testPage={voiceStatuses:typeof voiceStatuses==='function'?voiceStatuses:null,setCall(s){call=s;},snapshot,event,start,mediaReady,sourceStream,cleanup,saveResults,render,runChecklist,setChecklistSteps(){run=async()=>{};waitForLongHold=async()=>{};}};
 sample=async()=>{};
 observePage=()=>{};attach=()=>{};statuses=()=>{};samples=()=>{};
 sourceStream=async()=>{window.sourceAcquired=true;throw new Error("media started");};
 measurement=()=>({video:{maxMs:0},audio:{maxMs:0},videoDelta:{},audioDelta:{}});
 scheduleHold=()=>{};${renderPage?'':'render=()=>{};'}
 `;
 vm.runInNewContext(source.replace(/\}\)\(\);\s*$/,instrument+'})();'),context);
 return {api:context.window.testPage,context,elements};
}
function call() {
 return {agentMode:'demo',source:'pattern',id:'test',resource:'/calls/test',armed:true,readyAtMs:1,pc:{connectionState:'connected'},events:[],baselines:[],hold:{status:'pass',verdict:{status:'pass',reasons:[]}},hiddenPeriods:[],transitions:[],negotiations:[],descriptionChanges:[],restartCalls:[],sampleErrors:[],samples:[{atMs:10000,audio:{},video:{}}],latest:{atMs:13000,audio:{},video:{}},contentFrames:[],baselineCount:1,headroomRatio:0.5};
}
test('demo status shows both relay media addresses',async()=>{
 const relays=['127.0.0.1:25780','127.0.0.1:25782'];
 const {elements}=page('',true,{relays,relayBuffer:'on'});
 await new Promise(resolve=>setImmediate(resolve));
 assert.equal(elements.get('relay-addresses').textContent,relays.join(', '));
});

test('passing media cannot pass a demo event without its required agent verdict',()=>{
 const {api}=page();const s=call();
 s.events=[{kind:'move',windowVerdict:{status:'pass',reasons:[]}}];api.setCall(s);
 assert.equal(api.snapshot(s).events[0].verdict.status,'inconclusive');
 assert.equal(api.snapshot(s).agentMode,'demo');
});
test('event evaluates returned agent evidence even with failed status polling',async()=>{
 const {api,context}=page();const s=call();s.statusError='status unavailable';api.setCall(s);
 context.fetch=async(path)=>({ok:true,text:async()=>JSON.stringify(path.endsWith('/move')?{agent_continuity:{errors:['checkpoint unavailable']}}:{})});
 const event=await api.event('move');
 assert.equal(event.agentVerdict?.status,'inconclusive');
 assert.deepEqual(Array.from(event.agentVerdict.reasons),['checkpoint unavailable']);
});
test('agent selection failure prevents startup before acquiring source media',async()=>{
 const {api,context}=page();
 context.RTCPeerConnection=function(){return {close(){}};};
 await assert.rejects(api.start(),/status unavailable/);
 assert.equal(context.window.sourceAcquired,undefined);
});

test('echo preserves media verdict and unknown selection remains inconclusive',()=>{
 const {api}=page();const s=call();s.events=[{kind:'move',windowVerdict:{status:'pass',reasons:[]}}];api.setCall(s);
 s.agentMode='echo';assert.equal(api.snapshot(s).events[0].verdict.status,'pass');
 delete s.agentMode;assert.equal(api.snapshot(s).events[0].verdict.status,'inconclusive');
});
test('events cannot run before agent selection is established',async()=>{
 const {api}=page();const s=call();delete s.agentMode;api.setCall(s);
 await assert.rejects(api.event('move'),/selected agent/);
});
test('returned continuity evidence is evaluated independently of selected mode and polling',async()=>{
 const {api,context}=page();const s=call();s.agentMode='echo';s.statusError='status unavailable';api.setCall(s);
 context.fetch=async()=>({ok:true,text:async()=>JSON.stringify({agent_continuity:{errors:['source unavailable']}})});
 const event=await api.event('kill');assert.equal(event.agentVerdict?.status,'inconclusive');
});
test('startup rejects missing selected agent instead of acquiring media',async()=>{
 const {api,context}=page();context.RTCPeerConnection=function(){return {close(){}};};
 context.fetch=async()=>({ok:true,text:async()=>'{}'});
 await assert.rejects(api.start(),/selected agent missing or invalid/);
 assert.equal(context.window.sourceAcquired,undefined);
});

for(const mode of ['on','off']) {
 test(`saved JSON includes server buffer mode ${mode} pinned before media`,async()=>{
  const {api,context}=page('?relay-buffer='+ (mode==='on'?'off':'on'));
  context.RTCPeerConnection=function(){return {close(){}};};
  context.fetch=async()=>({ok:true,text:async()=>JSON.stringify({selected_agent:'echo',relayBuffer:mode,launchId:'test-launch'})});
  await assert.rejects(api.start(),/media started/);
  assert.equal(context.window.sourceAcquired,true);
  assert.equal(context.window.relaisDemo.results().relayBuffer,mode);
  // Later status diagnostics must not relabel the saved call.
  const s=call();s.agentMode='echo';s.relayBuffer=context.window.relaisDemo.results().relayBuffer;
  s.status={relayBuffer:mode==='on'?'off':'on'};api.setCall(s);
  const record=api.saveResults();
  assert.equal(record.relayBuffer,mode);
  assert.equal(JSON.parse(await context.savedBlob.text()).relayBuffer,mode);
 });
}
test('unknown buffer mode is unverified in saved JSON',async()=>{
 const {api,context}=page();api.setCall(call());api.saveResults();
 assert.equal(JSON.parse(await context.savedBlob.text()).relayBuffer,'unverified');
});
test('startup rejects missing buffer mode before acquiring source media',async()=>{
 const {api,context}=page();context.RTCPeerConnection=function(){return {close(){}};};
 context.fetch=async()=>({ok:true,text:async()=>JSON.stringify({selected_agent:'echo'})});
 await assert.rejects(api.start(),/relay buffer mode missing or invalid/);
 assert.equal(context.window.sourceAcquired,undefined);
});

test('visible buffer mode comes from status before a call starts',async()=>{
 const {elements}=page('?relay-buffer=on',true,{relayBuffer:'off'});
 await new Promise((resolve)=>setImmediate(resolve));
 assert.equal(elements.get('relay-buffer').textContent,'off');
});

for(const launchId of [undefined,'',42]) {
 test(`startup rejects invalid launch identity ${JSON.stringify(launchId)}`,async()=>{
  const {api,context}=page();context.RTCPeerConnection=function(){return {close(){}};};
  context.fetch=async()=>({ok:true,text:async()=>JSON.stringify({selected_agent:'echo',relayBuffer:'on',launchId})});
  await assert.rejects(api.start(),/demo launch identity missing or invalid/);
  assert.equal(context.window.sourceAcquired,undefined);
 });
}

test('token is removed from address bar and retained for results mutations',async()=>{
 const {api,context}=page('?source=camera',false,{attach_mode:true,launchId:'launch',results_enabled:true},'#token=launch-secret');
 await new Promise(setImmediate);
 assert.deepEqual(Array.from(context.replacedHistory),[null,'','/?source=camera']);
 const requests=[];
 context.fetch=async(path,options)=>{requests.push({path,options});return {ok:true,status:201};};
 api.setCall(call());api.saveResults();
 await Promise.resolve();
 assert.equal(requests.length,1);assert.equal(requests[0].path,'/demo/results');
 assert.equal(requests[0].options.headers.get('X-Relais-Demo-Token'),'launch-secret');
 assert.equal(JSON.parse(requests[0].options.body).version,5);
 assert.equal(JSON.parse(await context.savedBlob.text()).version,5);
 assert.equal(requests[0].options.body,await context.savedBlob.text());
});
test('checklist completion uploads its final snapshot and 404 disables further uploads',async()=>{
 const {api,context}=page('',false,{results_enabled:true});
 await new Promise(setImmediate);
 const requests=[];
 context.fetch=async(path,options)=>{requests.push({path,options});return {ok:false,status:404};};
 api.setCall(call());api.setChecklistSteps();
 const result=await api.runChecklist();
 assert.equal(result.running,false);assert.equal(requests.length,1);
 assert.equal(JSON.parse(requests[0].options.body).running,false);
 await new Promise(setImmediate);
 api.saveResults();await Promise.resolve();assert.equal(requests.length,1);
});
test('without results directory Save results downloads and skips upload',async()=>{
 const {api,context}=page();api.setCall(call());
 let requests=0;context.fetch=async()=>{requests++;throw new Error('unexpected upload');};
 api.saveResults();await Promise.resolve();assert.equal(requests,0);
 assert.equal(JSON.parse(await context.savedBlob.text()).version,5);
});
test('two-worker attached pool permits move and kill while drain is disabled',()=>{
 const {api,elements}=page('',true);const s=call();s.agentMode='echo';
 s.status={attach_mode:true,pool_size:2,expected_pool_size:2,workers:[{name:'a'},{name:'b'}]};
 api.setCall(s);api.render();
 assert.equal(api.snapshot(s).poolSize,2);
 assert.equal(elements.get('move').disabled,false);assert.equal(elements.get('kill').disabled,false);assert.equal(elements.get('drain').disabled,true);
});

test('attach reload restores tab token only for the same launch',async()=>{
 const storage=new Map();
 page('',false,{attach_mode:true,launchId:'same-launch'},'#token=tab-secret',storage);
 await new Promise(setImmediate);
 assert.equal(storage.get('relais-demo-token:same-launch'),'tab-secret');
 const {api,context}=page('',false,{attach_mode:true,launchId:'same-launch',results_enabled:true},'',storage);
 await new Promise(setImmediate);
 let header;
 context.fetch=async(path,options)=>{header=options.headers.get('X-Relais-Demo-Token');return {ok:true,status:201};};
 api.setCall(call());api.saveResults();await new Promise(setImmediate);
 assert.equal(header,'tab-secret');
 const restarted=page('',false,{attach_mode:true,launchId:'new-launch',results_enabled:true},'',storage);
 await new Promise(setImmediate);
 restarted.context.fetch=async(path,options)=>{header=options.headers.get('X-Relais-Demo-Token');return {ok:true,status:201};};
 restarted.api.setCall(call());restarted.api.saveResults();await new Promise(setImmediate);
 assert.equal(header,null);
});
test('local-network keeps fragment and never reads a stored attach token',async()=>{
 const storage=new Map([['relais-demo-token:launch','stored-secret']]);
 const {api,context}=page('',false,{attach_mode:false,launchId:'launch',results_enabled:true},'#token=lan-secret',storage);
 await new Promise(setImmediate);
 assert.equal(context.replacedHistory,undefined);
 assert.equal(storage.get('relais-demo-token:launch'),'stored-secret');
 context.fetch=async(path,options)=>{assert.equal(options.headers.get('X-Relais-Demo-Token'),'lan-secret');return {ok:true,status:201};};
 api.setCall(call());api.saveResults();await new Promise(setImmediate);
});
test('pending or failed results upload never blocks or changes checklist result',async()=>{
 for(const fail of [false,true]) {
  const {api,context,elements}=page('',false,{results_enabled:true});
  await new Promise(setImmediate);
  let signal;
  context.fetch=async(path,options)=>{signal=options.signal;if(fail)throw new Error('upload failed');return new Promise(()=>{});};
  api.setCall(call());api.setChecklistSteps();
  const result=await api.runChecklist();
  assert.equal(result.running,false);assert.equal(result.version,5);
  if(!fail){assert.equal(signal.aborted,false);context.uploadTimer();}
  await new Promise(setImmediate);
  assert.match(elements.get('error').textContent,fail?/upload failed/:/timed out/);
  if(!fail)assert.equal(signal.aborted,true);
  assert.equal(api.snapshot(call()).version,5);
 }
});


test('custom agent selection reaches media and permits Move Drain Kill',async()=>{
 const {api,context}=page();context.RTCPeerConnection=function(){return {close(){}};};
 context.fetch=async()=>({ok:true,text:async()=>JSON.stringify({selected_agent:'delayed-loopback/v1',relayBuffer:'on',launchId:'custom'})});
 await assert.rejects(api.start({source:'microphone'}),/media started/);
 assert.equal(context.window.sourceAcquired,true);
 const s=call();s.agentMode='delayed-loopback/v1';api.setCall(s);
 for(const kind of ['move','drain','kill']) {
  await api.event(kind);
 }
 const result=api.snapshot(s);
 assert.equal(result.events.length,3);
 for(const event of result.events) {
  assert.equal(event.verdict.status,'inconclusive');
  assert.ok(event.verdict.reasons.some(reason=>reason.includes('custom agent')));
 }
});


function microphonePage(getUserMedia) {
 const result=page('?source=microphone');const {context}=result;
 const video={kind:'video',stop(){this.stopped=true;}};
 const canvasStream={getVideoTracks:()=>[video],getTracks:()=>[video]};
 const drawing=new Proxy({},{get:()=>()=>{},set:()=>true});
 context.document.createElement=()=>({getContext:()=>drawing,captureStream:()=>canvasStream});
 context.navigator={mediaDevices:{getUserMedia}};
 context.MediaStream=class {constructor(tracks){this.tracks=tracks;}getTracks(){return this.tracks;}getAudioTracks(){return this.tracks.filter(track=>track.kind==='audio');}};
 context.AudioContext=function(){throw new Error('microphone source must not create a synthetic tone');};
 return {...result,video};
}
test('microphone source publishes the real audio track and releases it on hangup',async()=>{
 const audio={kind:'audio',readyState:'live',stop(){this.stopped=true;}};
 let request;
 const {api,video}=microphonePage(async(options)=>{request=options;return {getAudioTracks:()=>[audio],getTracks:()=>[audio]};});
 const s=call();s.source='microphone';s.sourceFrames=[];s.pc.close=()=>{};api.setCall(s);
 const stream=await api.sourceStream(s);s.stream=stream;
 assert.equal(JSON.stringify(request),JSON.stringify({audio:true,video:false}));
 assert.equal(stream.getAudioTracks()[0],audio);
 assert.equal(stream.getTracks()[1],video);
 await api.cleanup(s);
 assert.equal(audio.stopped,true);
 assert.equal(video.stopped,true);
});
test('microphone permission arriving after cancellation releases the late track',async()=>{
 const audio={kind:'audio',stop(){this.stopped=true;}};
 let resolve;
 const {api}=microphonePage(()=>new Promise(done=>{resolve=done;}));
 const s=call();s.source='microphone';s.sourceFrames=[];api.setCall(s);
 const pending=api.sourceStream(s);s.stopped=true;
 resolve({getAudioTracks:()=>[audio],getTracks:()=>[audio]});
 await assert.rejects(pending,/call ended/);
 assert.equal(audio.stopped,true);
});

test('voice call readiness does not require speech before the first press',()=>{
 const {api}=page();const s=call();s.lastVideo=1;s.owner='0';s.latest={audio:{packetsReceived:0}};s.agentMode='voice-agent/v1';
 assert.equal(api.mediaReady(s),true);s.agentMode='echo';assert.equal(api.mediaReady(s),false);s.latest.audio.packetsReceived=1;assert.equal(api.mediaReady(s),true);
});

test('voice status updates phase without waiting for the cluster status request',async()=>{
 const {api,context,elements}=page('',true);const s=call();s.agentMode='voice-agent/v1';api.setCall(s);
 assert.equal(typeof api.voiceStatuses,'function');
 let polls=0;
 context.fetch=async(path)=>{assert.match(path,/^\/demo\/voice\//);polls++;return {ok:true,text:async()=>JSON.stringify({phase:polls===1?'playing':'idle',transcript:'hello',reply:'hi'})};};
 context.setTimeout=(fn)=>{if(polls>=2)s.stopped=true;fn();};
 await api.voiceStatuses(s);
 assert.equal(polls,2);assert.equal(elements.get('voice-phase').textContent,'idle');
});
test('voice selection shows a voice intro before the call starts; stock intro remains for echo',async()=>{
 const voice=page('',true,{selected_agent:'voice-agent/v1',relayBuffer:'on'});
 await new Promise(r=>setImmediate(r));assert.match(voice.elements.get('intro')?.textContent || '',/hold.*speak.*release/i);
 const echo=page('',true,{selected_agent:'echo',relayBuffer:'on'});
 await new Promise(r=>setImmediate(r));assert.equal(echo.elements.get('intro')?.textContent || '','');
 assert.match(fs.readFileSync('cmd/relais-demo/web/index.html','utf8'),/Publish a test pattern or your camera/);
});

test('completed voice timing line uses server offsets and clears while recording',async()=>{
 const {api,context,elements}=page('',true);const s=call();s.agentMode='voice-agent/v1';api.setCall(s);
 const timings={transcribe_finished_ns:900000000,reply_started_ns:1100000000,reply_finished_ns:3200000000,speech_started_ns:3200000000,speech_finished_ns:4400000000,first_queued_ns:4500000000};
 let polls=0;context.fetch=async()=>{if(polls===1)assert.equal(elements.get('voice-timing').textContent,'Last turn: transcribe 0.9 s · reply 2.1 s · first speech 1.2 s · first audio queued 4.5 s');return {ok:true,text:async()=>JSON.stringify({phase:++polls===1?'idle':'recording',timings})};};
 context.setTimeout=fn=>{if(polls>=2)s.stopped=true;fn();};await api.voiceStatuses(s);
 assert.equal(elements.get('voice-timing').textContent,'');
});

test('voice timing line floors backward store-clock spans at zero',async()=>{
 const {api,context,elements}=page('',true);const s=call();s.agentMode='voice-agent/v1';api.setCall(s);
 const timings={transcribe_finished_ns:500000000,reply_started_ns:1000000000,reply_finished_ns:500000000,speech_started_ns:1000000000,speech_finished_ns:500000000,first_queued_ns:2000000000};
 context.fetch=async()=>({ok:true,text:async()=>JSON.stringify({phase:'idle',timings})});context.setTimeout=fn=>{s.stopped=true;fn();};
 await api.voiceStatuses(s);
 assert.equal(elements.get('voice-timing').textContent,'Last turn: transcribe 0.5 s · reply 0.0 s · first speech 0.0 s · first audio queued 2.0 s');
});


test('voice timing line renders the real HTTP whitelist response without NaN',async()=>{
 const {execFileSync}=require('node:child_process');
 const output=execFileSync('go',['test','-run','^TestVoiceTimingStatusFixture$','-count=1','-v','.'],{cwd:__dirname,encoding:'utf8',timeout:60000});
 const match=output.match(/voice-timing-status-json: (\{[^\n]+\})/);
 assert.ok(match,'Go fixture must return the actual whitelist JSON');
 const {api,context,elements}=page('',true);const s=call();s.agentMode='voice-agent/v1';api.setCall(s);
 context.fetch=async()=>({ok:true,text:async()=>match[1]});context.setTimeout=fn=>{s.stopped=true;fn();};
 await api.voiceStatuses(s);
 assert.equal(elements.get('voice-timing').textContent,'Last turn: transcribe 0.9 s · reply 2.1 s · first speech 1.2 s · first audio queued 4.4 s');
 assert.doesNotMatch(elements.get('voice-timing').textContent,/NaN/);
});

test('voice timing line clears on ptt.start',async()=>{
 const {api,context,elements}=page('',true);const s=call();s.agentMode='voice-agent/v1';s.ptt={send:async name=>assert.equal(name,'ptt.start')};api.setCall(s);
 elements.get('voice-timing').textContent='Last turn: old timings';
 await context.window.relaisDemo.pttStart();
 assert.equal(elements.get('voice-timing').textContent,'');
});

test('voice timing line clears on call start',async()=>{
 const {api,context,elements}=page('',true);
 elements.get('voice-timing').textContent='Last turn: old timings';
 context.RTCPeerConnection=function(){return {close(){}};};
 await assert.rejects(api.start(),/status unavailable/);
 assert.equal(elements.get('voice-timing').textContent,'');
});


test('voice timing line defaults absent offsets to zero',async()=>{
 const {api,context,elements}=page('',true);const s=call();s.agentMode='voice-agent/v1';api.setCall(s);
 context.fetch=async()=>({ok:true,text:async()=>JSON.stringify({phase:'idle',timings:{first_queued_ns:2e9}})});context.setTimeout=fn=>{s.stopped=true;fn();};
 await api.voiceStatuses(s);
 assert.equal(elements.get('voice-timing').textContent,'Last turn: transcribe 0.0 s · reply 0.0 s · first speech 0.0 s · first audio queued 2.0 s');
});

test('voice timing line stays clear when an old idle poll arrives after ptt.start',async()=>{
 const {api,context,elements}=page('',true);const s=call();s.agentMode='voice-agent/v1';s.voice={turn:10};s.ptt={send:async()=>{}};api.setCall(s);
 elements.get('voice-timing').textContent='Last turn: old timings';
 await context.window.relaisDemo.pttStart();
 context.fetch=async()=>({ok:true,text:async()=>JSON.stringify({turn:10,phase:'idle',timings:{transcribe_finished_ns:1e9,first_queued_ns:2e9}})});context.setTimeout=fn=>{s.stopped=true;fn();};
 await api.voiceStatuses(s);
 assert.equal(elements.get('voice-timing').textContent,'');
});
