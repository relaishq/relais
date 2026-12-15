'use strict';
(() => {
  const M = window.relaisMetrics;
  const A = window.relaisContinuity;
  const cold = window.relaisColdCaller;
  const el = Object.fromEntries(['start','stop','move','drain','kill','audio','local','remote','summary','gap','moves','transitions','results','error','source','save','check','relay-buffer','relay-addresses','voice','ptt','voice-notice','voice-phase','voice-transcript','voice-reply','voice-timing','intro'].map((id) => [id,document.getElementById(id)]));
  const params = new URLSearchParams(location.search);
  let launchToken = new URLSearchParams(location.hash.slice(1)).get('token') || '';
  let tokenLaunchId = null;
  function captureAttachToken(status) {
    if(!status.attach_mode || typeof status.launchId!=='string' || !status.launchId || tokenLaunchId)return;
    tokenLaunchId=status.launchId;
    const key='relais-demo-token:'+status.launchId;
    try {
      if(launchToken)sessionStorage.setItem(key,launchToken);
      else launchToken=sessionStorage.getItem(key) || '';
    }catch(err){error(new Error('Cannot retain attach token for reload: '+err.message));}
    if(location.hash)history.replaceState(null,'',location.pathname+location.search);
  }
  const sleep = (ms) => new Promise((resolve) => setTimeout(resolve,ms));
  let pageRelayBuffer = M.UNKNOWN, resultsEnabled = false;
  let call = null, lastResult = null, starting = null, lastResultsRender = -Infinity;
  const stamp = () => ({ at: new Date().toISOString(), atMs: performance.now() });
  const active = (s) => call === s && !s.stopped;
  function note(s, kind, state) { s.transitions.push({...stamp(),kind,state}); }
  function error(err) { el.error.textContent = err.message || String(err); }
  function request(path,options={}) {
    const headers=new Headers(options.headers);
    if((options.method || 'GET').toUpperCase()!=='GET' && launchToken)headers.set('X-Relais-Demo-Token',launchToken);
    return fetch(path,{...options,headers});
  }
  async function json(path, options = {}) {
    const response = await request(path, {...options,cache:'no-store'});
    const text = await response.text();
    let data; try { data = JSON.parse(text); } catch { data = {error:text}; }
    if (!response.ok) throw Object.assign(new Error(data.error || text || `HTTP ${response.status}`), {server:data});
    return data;
  }
  function stampCounter(g,canvas,n) {
    // Preserve the test pattern's normalized 640x480 geometry at 720p.
    g.save();g.scale(canvas.width/640,canvas.height/480);
    g.font='28px monospace';g.fillStyle='#fff';
    g.fillText(`${new Date().toISOString().slice(11,23)} #${n}`,24,450);
    M.drawCounterBand(g,n);
    g.restore();
  }
  async function sourceStream(s) {
    const canvas=document.createElement('canvas');
    canvas.width=s.source==='camera'?1280:640;canvas.height=s.source==='camera'?720:480;
    const g=canvas.getContext('2d');let n=0;
    const draw=()=>{
      if(!active(s))return;
      if(s.source==='camera')g.drawImage(s.cameraVideo,0,0,canvas.width,canvas.height);
      else {
        const t=performance.now()/1000;
        g.fillStyle='#16445c';g.fillRect(0,0,640,480);
        g.fillStyle='#fff';g.fillRect(260+180*Math.sin(t),140+100*Math.cos(t),100,100);
        g.font='28px monospace';g.fillText('Relais cluster echo',24,48);
      }
      s.sourceCounter=++n;stampCounter(g,canvas,n);s.sourceFrames.push(performance.now());
    };
    if(s.source==='camera') {
      const camera=await navigator.mediaDevices.getUserMedia({audio:false,video:{width:{ideal:1280},height:{ideal:720},frameRate:{ideal:30,max:30}}});
      if(!active(s)){camera.getTracks().forEach((t)=>t.stop());throw new Error('call ended');}
      s.cameraStream=camera;s.cameraSettings=camera.getVideoTracks()[0].getSettings();
      s.cameraVideo=document.createElement('video');s.cameraVideo.muted=true;s.cameraVideo.playsInline=true;s.cameraVideo.srcObject=camera;
      await s.cameraVideo.play();
      if(!active(s))throw new Error('call ended');
      const frame=()=>{if(!active(s))return;draw();s.cameraCallback=s.cameraVideo.requestVideoFrameCallback(frame);};
      // Advance only when the camera provides a frame. A frozen camera must
      // not masquerade as fresh content behind a timer-driven counter.
      s.cameraCallback=s.cameraVideo.requestVideoFrameCallback(frame);
    }else {draw();s.sourceTimer=setInterval(draw,1000/30);}
    s.canvasStream=canvas.captureStream(30);
    if(s.source==='microphone') {
      const microphone=await navigator.mediaDevices.getUserMedia({audio:true,video:false});
      if(!active(s)){microphone.getTracks().forEach((track)=>track.stop());throw new Error('call ended');}
      s.microphoneStream=microphone;
      return new MediaStream([...microphone.getAudioTracks(),...s.canvasStream.getVideoTracks()]);
    }
    s.audioContext=new AudioContext();
    const osc=s.audioContext.createOscillator(),gain=s.audioContext.createGain(),dest=s.audioContext.createMediaStreamDestination();
    osc.frequency.value=440;gain.gain.value=0.15;osc.connect(gain).connect(dest);osc.start();
    s.audioContext.resume().catch(error);
    return new MediaStream([...dest.stream.getAudioTracks(),...s.canvasStream.getVideoTracks()]);
  }
  function credentials(sdp) { return (sdp || '').split(/\r?\n/).filter((line) => /^a=ice-(ufrag|pwd):/.test(line)).join('\n'); }
  function descriptions(s) {
    if (!active(s)) return;
    const value = {local:s.pc.localDescription?.sdp || '',remote:s.pc.remoteDescription?.sdp || ''};
    if (s.armed && s.descriptions) {
      for (const side of ['local','remote']) if (value[side] !== s.descriptions[side]) {
        const restarted = credentials(value[side]) !== credentials(s.descriptions[side]);
        s.descriptionChanges.push({...stamp(),side,iceRestart:restarted});
      }
    }
    s.descriptions = value;
  }
  const rtcTime=(at)=>at>performance.timeOrigin/2?at-performance.timeOrigin:at;
  async function readSample(s) {
    const report = await s.pc.getStats(); if (!active(s)) return;
    const all = [...report.values()];
    s.relayChange?.observe(all);
    const counters = ['packetsReceived','packetsLost','framesDecoded','freezeCount','totalFreezesDuration','pliCount','nackCount','concealedSamples','silentConcealedSamples','concealmentEvents','totalSamplesReceived','lastPacketReceivedTimestamp'];
    const read = (kind) => {
      const stat=all.find((x)=>x.type==='inbound-rtp' && (x.kind || x.mediaType)===kind);
      const values=Object.fromEntries(counters.map((key)=>[key,typeof stat?.[key]==='number'?stat[key]:M.UNKNOWN]));
      if(kind==='audio' && stat) {
        const codec=report.get(stat.codecId);
        s.sampleRate=s.remoteAudioTrack?.getSettings().sampleRate || codec?.clockRate || null;
        if(typeof values.lastPacketReceivedTimestamp==='number' && values.packetsReceived>0) s.lastAudio=rtcTime(values.lastPacketReceivedTimestamp);
      }
      return {values,atMs:stat?rtcTime(stat.timestamp):null};
    };
    const audio=read('audio'), video=read('video'),at=audio.atMs ?? video.atMs;
    if(at===null) return;
    if(s.latest && at<=s.latest.atMs) return; // Chrome can return cached stats.
    s.latest={atMs:at,audio:audio.values,video:video.values,videoStatsAtMs:video.atMs,connectionState:s.pc.connectionState,iceConnectionState:s.pc.iceConnectionState};
    s.samples.push(s.latest);
    // Holds retain their complete counter history; prune after they finish.
    const oldest=s.hold?.status==='pending'?Math.min(at-20000,s.hold.startedMs-1000):at-20000;
    for(const [list,key] of [[s.samples,'atMs'],[s.contentFrames,'atMs'],[s.frameMeta,'atMs']]) while(list.length>1 && list[1][key]<oldest) list.shift();
    while(s.frames.length>1 && s.frames[1]<oldest) s.frames.shift();
    if(s.hold?.status==='pending') updateHold(s);
    descriptions(s);
    if (s.hold && s.hold.status === 'pending' && at >= s.hold.dueMs) finishHold(s);
  }
  function sample(s) {
    if (!s.samplePromise) s.samplePromise = readSample(s).finally(() => { s.samplePromise = null; });
    return s.samplePromise;
  }
  async function samples(s) {
    while (active(s)) {
      const at = performance.now();
      try { await sample(s); } catch (err) { if (active(s)) { s.sampleErrors.push({...stamp(),error:String(err)}); error(err); } }
      await sleep(Math.max(0,50-(performance.now()-at)));
    }
  }
  // Voice status has its own bounded poll. Cluster diagnostics can wait behind
  // an owner change and must not leave the last speaking phase on the page.
  async function voiceStatuses(s) {
    while(active(s)) {
      const at=performance.now();
      try {
        const v=await json(`/demo/voice/${encodeURIComponent(s.id)}`,{signal:AbortSignal.timeout(2000)});
        if(!active(s))return;
        s.voice=v;el['voice-phase'].textContent=v.phase;
        const t=v.timings;
        if(v.phase!=='idle')el['voice-timing'].textContent='';
        if(v.phase==='idle' && t?.first_queued_ns>0 && (!s.voiceTimingPending || (!Number.isFinite(s.voiceTimingPreviousTurn) || v.turn>s.voiceTimingPreviousTurn))){
          s.voiceTimingPending=false;
          const seconds=n=>(Math.max(0,Number.isFinite(n)?n:0)/1e9).toFixed(1)+' s';
          el['voice-timing'].textContent=`Last turn: transcribe ${seconds(t.transcribe_finished_ns??0)} · reply ${seconds((t.reply_finished_ns??0)-(t.reply_started_ns??0))} · first speech ${seconds((t.speech_finished_ns??0)-(t.speech_started_ns??0))} · first audio queued ${seconds(t.first_queued_ns??0)}`;
        }
        el['voice-transcript'].textContent=v.transcript || '';el['voice-reply'].textContent=v.reply || '';
        el['voice-notice'].textContent=s.controlNotice || v.notice || v.error || (v.phase==='recording'?'Listening. Release to answer.':'');
      }catch {if(active(s))el['voice-notice'].textContent='Voice status unavailable during owner change.';}
      await sleep(Math.max(0,100-(performance.now()-at)));
    }
  }
  function selectedIntro(name) {
    if(name==='voice-agent/v1' && el.intro)el.intro.textContent='Hold the button, speak, then release to hear the voice agent answer. Move keeps the turn going. Kill shows what the worker could not save.';
  }
  function showRelayAddresses(status) {
    el['relay-addresses'].textContent=Array.isArray(status.relays) && status.relays.length?status.relays.join(', '):M.UNKNOWN;
  }
  async function statuses(s) {
    while (active(s)) {
      try {
        const status = await json('/demo/status'); if (!active(s)) return;
        s.status = status; s.statusError = null;resultsEnabled=!!status.results_enabled;captureAttachToken(status);selectedIntro(status.selected_agent);showRelayAddresses(status);
        if(s.agentMode==='demo' && s.id) {
          try { s.agent=await json(`/demo/agent/${encodeURIComponent(s.id)}`);s.agentError=null; }
          catch(err) {s.agentError=String(err);s.agent=null;}
        }
        const owner = status.calls.find((c) => c.id === s.id)?.owner || null;
        if (s.id && owner !== s.owner) { s.owners.push({...stamp(),from:s.owner,to:owner}); s.owner = owner; }
      } catch (err) { if (active(s)) { s.statusError = String(err); s.owner = null; } }
      await sleep(250);
    }
  }
  function snapshot(s) {
    if(!s)return lastResult || {version:5,state:'idle',running:false,events:[],baselines:[]};
    let hold=s.hold || {status:'not-run',reason:'no event yet'};
    if(s.hold && M.hiddenDuring(s.hiddenPeriods,s.hold.startedMs,Math.min(s.stoppedAtMs || performance.now(),s.hold.dueMs)))hold={...hold,status:'invalid',verdict:{status:'invalid',reasons:['page hidden']}};
    const entries=s.events.map((entry)=>{let verdict=M.combine(entry.windowVerdict,hold);
      const agentVerdict=entry.agentVerdict || ((!s.agentMode || s.agentMode==='demo') || entry.server?.agent_continuity?{status:'inconclusive',reasons:['required agent verdict missing']}:null);
      if(agentVerdict && agentVerdict.status!=='pass') {
        const status=verdict.status==='invalid'?'invalid':verdict.status==='fail' || agentVerdict.status==='fail'?'fail':'inconclusive';
        verdict={status,reasons:[...verdict.reasons,...agentVerdict.reasons.map((reason)=>`agent: ${reason}`)]};
      }
      if(s.agentMode && !['echo','demo'].includes(s.agentMode)) {
        verdict={status:'inconclusive',reasons:[...verdict.reasons,'custom agent: echo gap and demo continuity checks do not establish application continuity; listen and inspect private agent diagnostics']};
      }
      return {...entry,agentVerdict,verdict,pass:verdict.status==='pass'?true:verdict.status==='fail'?false:null};});
    const connectedThroughout=!!s.readyAtMs && s.transitions.every((e)=>e.atMs<s.readyAtMs || e.kind!=='connection' || e.state==='connected' || (s.stopped && e.state==='closed' && e.atMs>=s.stoppedAtMs));
    const noRenegotiation=!s.negotiations.length && !s.descriptionChanges.length && !s.restartCalls.length;
    const statuses=entries.map((e)=>e.verdict.status);
    const status=statuses.includes('invalid')?'invalid':statuses.includes('fail')?'fail':!statuses.length || statuses.includes('inconclusive')?'inconclusive':'pass';
    return {version:5,relayBuffer:s.relayBuffer || M.UNKNOWN,launchId:s.launchId || M.UNKNOWN,source:s.source,id:s.id,startedAt:s.startedAt,state:s.stopped?'ended':s.pc.connectionState,running:!!s.script || !!s.busy || !!s.checklist,
      agentMode:s.agentMode || "unverified",agent:s.agent || null,agentStatusError:s.agentError || null,agentVerdict:{status:entries.some((e)=>e.agentVerdict?.status==='fail')?'fail':entries.length && entries.every((e)=>e.agentVerdict?.status==='pass')?'pass':'inconclusive'},
      iceConnectionState:s.pc.iceConnectionState,owner:s.owner,workerPIDs:s.status?.worker_pids || {},poolSize:s.status?.pool_size,expectedPoolSize:s.status?.expected_pool_size,registrationError:s.status?.registration_error || null,
      thresholds:{moveGapMs:100,drainGapMs:100,killGapMs:2000,longHoldMs:60000},
      measurement:{video:'decoded counter: observation time minus previous presentation time',audio:'total concealedSamples at receiver sample rate',sampleRate:s.sampleRate,statsClock:'RTCStats.timestamp',settleAfterResponseMs:2000,sourceCadence:'median of up to 60 observed draw intervals before the measurement window; source gaps over 1.5 times cadence contribute only excess beyond cadence to starvation diagnostics; baselines are excluded only when source excess overlaps their largest video gap',timeToFirstLiveFrameMs:'kill events only; null for moves, drains, and baselines. Browser kill-request issuance to first decoded counter beyond the source watermark sampled at largest content-gap recovery; conservative upper bound including request transit and owner lookup, without subtracting server clocks. Missing kill evidence is unverified'},
      media:{videoGapMs:s.lastContent===null?M.UNKNOWN:(s.stoppedAtMs || performance.now())-s.lastContent,presentationGapMs:s.lastVideo===null?M.UNKNOWN:(s.stoppedAtMs || performance.now())-s.lastVideo,audioPacketGapMs:s.lastAudio===null?M.UNKNOWN:(s.stoppedAtMs || performance.now())-s.lastAudio},
      overall:s.latest,connectedThroughout,noRenegotiation,transitions:s.transitions,ownerChanges:s.owners,descriptionChanges:s.descriptionChanges,
      negotiationNeeded:s.negotiations,iceRestartCalls:s.restartCalls,sampleErrors:s.sampleErrors,testAudioState:s.microphoneStream?'microphone '+s.microphoneStream.getAudioTracks()[0]?.readyState:s.audioContext?.state || null,audioPlayback:s.playback || 'pending',statusError:s.statusError,
      cameraSettings:s.cameraSettings || null,configuration:{baselineCount:s.baselineCount,headroomRatio:s.headroomRatio,playoutCoverageMinimum:0.9},sourceCounter:s.sourceCounter ?? M.UNKNOWN,counterReadFailures:s.counterReadFailures,
      visibility:s.hiddenPeriods,longTasks:s.longTasks,longHold:hold,events:entries,baselines:s.baselines,noiseFloor:M.noiseFloor(s.baselines,s.baselineCount),noiseGate:M.noiseGate(M.noiseFloor(s.baselines,s.baselineCount),s.baselineCount,100,s.headroomRatio),
      verdict:{status,reasons:entries.flatMap((e)=>e.verdict.reasons)},pass:status==='pass'?true:status==='fail'?false:null,srtpDecryptionFailures:M.UNKNOWN};
  }
  function render() {
    const r=snapshot(call),s=call;
    el['relay-buffer'].textContent=r.relayBuffer || pageRelayBuffer;
    if(el.ptt)el.ptt.disabled=!s || s.stopped || !s.id || s.pc.connectionState!=='connected' || !!s.ptt?.failed;
    el.start.disabled=!!s && !s.stopped;el.source.disabled=!!s && !s.stopped;el.stop.disabled=!s || s.stopped;el.save.disabled=!s && !lastResult;el.check.disabled=!s || !s.armed || s.busy || !!s.script || !!s.checklist;
    for(const id of ['move','drain','kill'])el[id].disabled=!s || !s.armed || s.pc.connectionState!=='connected' || s.busy || !!s.script || !!s.checklist || (id==='drain' && s.status?.attach_mode);
    const fmt=(ms)=>typeof ms==='number'?`${Math.round(ms)} ms`:'unverified';
    const pool=r.poolSize===undefined?'unknown':`${r.poolSize}/${r.expectedPoolSize}${r.poolSize<r.expectedPoolSize?' WARNING: pool short':''}`;
    const rows=[['Agent',r.agentMode],['Agent count / phase',r.agent?`${r.agent.position.count} / ${Math.round(r.agent.position.phase_samples/48)} ms`:r.agentStatusError || '—'],['Last agent resume',r.agent?.last_resume?`${r.agent.last_resume.kind}; checkpoint ${fmt(r.agent.last_resume.checkpoint_age_ms)}, snapshot ${fmt(r.agent.last_resume.snapshot_age_ms)}; duplicated input ${r.agent.last_resume.input_may_be_duplicated}`:'—'],['Agent continuity',r.agentMode==='demo'?r.agentVerdict.status:!['echo','demo','unverified'].includes(r.agentMode)?'Custom agent: listen and inspect diagnostics; stock verdicts do not apply':'—'],['Connection',r.state],['ICE',r.iceConnectionState || '—'],['Owner',r.owner || '—'],['Worker PIDs',JSON.stringify(r.workerPIDs || {})],['Pool',pool],['60 s hold',r.longHold?.status || 'not-run'],['Test audio',r.testAudioState || 'pending'],['Returned audio',r.audioPlayback || 'pending'],['Status',r.registrationError || r.statusError || 'OK'],['Baseline video median / max',`${fmt(r.noiseFloor?.video.medianMs)} / ${fmt(r.noiseFloor?.video.maxMs)}`],['Baseline audio median / max',`${fmt(r.noiseFloor?.audio.medianMs)} / ${fmt(r.noiseFloor?.audio.maxMs)}`],['Planned-event gap failure authority',r.noiseGate?.ready?'ready':r.noiseGate?.reason || 'not measured']];
    el.summary.replaceChildren(...rows.flatMap(([k,v])=>{const dt=document.createElement('dt'),dd=document.createElement('dd');dt.textContent=k;dd.textContent=v;return [dt,dd];}));
    el.gap.textContent=`Content gap ${fmt(r.media?.videoGapMs)} · packet age (diagnostic) ${fmt(r.media?.audioPacketGapMs)}`;
    el.moves.replaceChildren(...r.events.map((entry)=>{const row=document.createElement('tr');for(const value of [entry.at.slice(11,23),entry.kind,`${entry.from || '?'} → ${entry.to || '?'}`,fmt(entry.video.maxMs),fmt(entry.audio.maxMs),`${entry.verdict.status.toUpperCase()}: ${entry.verdict.reasons.join(', ')}`,entry.agentVerdict?`${entry.agentVerdict.status.toUpperCase()}: #${entry.agentVerdict.positionBefore?.count ?? '?'} → #${entry.agentVerdict.positionRestored?.count ?? '?'} → #${entry.agentVerdict.positionAfter?.count ?? '?'}; duplicated ${entry.agentVerdict.inputMayBeDuplicated ?? 'unknown'}`:'—']){const td=document.createElement('td');td.textContent=value;row.append(td);}return row;}));
    el.transitions.textContent=JSON.stringify(r.transitions || [],null,2);
    // Rendering large JSON trees competes with media callbacks: at most 1 Hz.
    if(performance.now()-lastResultsRender>=1000){el.results.textContent=JSON.stringify(r,null,2);lastResultsRender=performance.now();}
  }
  function visibility(s) {
    const hidden=document.hidden || s.remoteCovered;
    if(hidden && !s.hiddenPeriods.at(-1)?.open)s.hiddenPeriods.push({startMs:performance.now(),open:true});
    else if(!hidden && s.hiddenPeriods.at(-1)?.open){s.hiddenPeriods.at(-1).endMs=performance.now();s.hiddenPeriods.at(-1).open=false;}
  }
  function observePage(s) {
    s.visibilityListener=()=>visibility(s);document.addEventListener('visibilitychange',s.visibilityListener);visibility(s);
    s.intersection=new IntersectionObserver((entries)=>{s.remoteCovered=!entries[0].isIntersecting || (entries[0].isVisible===false);visibility(s);},{threshold:0,...('isVisible' in IntersectionObserverEntry.prototype?{trackVisibility:true,delay:100}:{})});s.intersection.observe(el.remote);
    if(PerformanceObserver.supportedEntryTypes.includes('longtask')) {s.performanceObserver=new PerformanceObserver((list)=>{for(const x of list.getEntries())s.longTasks.push({atMs:x.startTime,endMs:x.startTime+x.duration,durationMs:x.duration});});s.performanceObserver.observe({type:'longtask'});}
    let due=performance.now()+100;s.delayTimer=setInterval(()=>{const now=performance.now();if(now-due>50)s.longTasks.push({atMs:due,endMs:now,durationMs:now-due,source:'event-loop delay'});due=now+100;},100);
  }
  function attach(s) {
    for (const [event,kind,key] of [['connectionstatechange','connection','connectionState'],['iceconnectionstatechange','ice','iceConnectionState'],['signalingstatechange','signaling','signalingState']]) {
      s.pc.addEventListener(event,() => {
        note(s,kind,s.pc[key]); descriptions(s);
        if (s.hold?.status==='pending' && kind==='connection' && s.pc.connectionState!=='connected') s.hold.stayedConnected=false;
      });
      note(s,kind,s.pc[key]);
    }
    s.pc.addEventListener('negotiationneeded',() => { if(s.armed) s.negotiations.push(stamp()); });
    if(typeof s.pc.restartIce==='function'){
      const restart=s.pc.restartIce.bind(s.pc);
      s.pc.restartIce=() => { if(s.armed) s.restartCalls.push(stamp()); return restart(); };
    }
    const remote=new MediaStream();el.remote.srcObject=remote;
    s.pc.ontrack=(e) => {
      if (!active(s)) return;
      remote.addTrack(e.track);if(e.track.kind==='audio')s.remoteAudioTrack=e.track;
      el.remote.muted=!el.audio.checked;
      el.remote.play().then(() => {s.playback=el.remote.muted?'muted':'playing';},(err)=>{s.playback=`blocked: ${err.message}; click Play echoed audio`;});
    };
    const decodeCanvas=document.createElement('canvas');decodeCanvas.width=16;decodeCanvas.height=2;
    const decode=decodeCanvas.getContext('2d',{willReadFrequently:true});
    const frame=(now,meta)=>{
      if(!active(s))return;
      const at=typeof meta.presentationTime==='number'?meta.presentationTime:now;
      s.frames.push(at);s.lastVideo=at;
      s.frameMeta.push({atMs:now,presentationTimeMs:at,startMs:s.previousFrameAtMs ?? now,endMs:now,presentedFrames:meta.presentedFrames,starved:M.starved(s.presentedFrames,meta.presentedFrames)});s.presentedFrames=meta.presentedFrames;s.previousFrameAtMs=now;
      {
        let counter=M.UNKNOWN,rawValues=[];
        try {
          const read=M.readCounterBand(decode,el.remote);counter=read.counter;rawValues=read.rawValues;
          if(counter===M.UNKNOWN)throw new Error('counter unreadable');
          // Unwrap 16 bits for long runs. Cached old frames retain their era.
          if(s.maxCounter!==null){counter+=Math.floor(s.maxCounter/65536)*65536;if(counter<s.maxCounter-32768)counter+=65536;else if(counter>s.maxCounter+32768)counter-=65536;}
        }catch(err){
          counter=M.UNKNOWN;
          if(now-(s.lastCounterReadLogMs ?? -Infinity)>=1000){
            const failure={atMs:now,rawValues,error:String(err)};s.counterReadFailures.push(failure);console.warn('counter readback',failure);s.lastCounterReadLogMs=now;
          }
        }
        // Counter pixels are observed now; older compositor metadata must not
        // timestamp a newer snapshot as recovery before it was seen. Keep the
        // presentation time separately as the next interval's conservative start.
        const observation={atMs:now,presentationTimeMs:at,sourceCounterAtObservation:s.sourceCounter ?? M.UNKNOWN,...M.counterObservation(counter,s.maxCounter)};s.contentFrames.push(observation);
        if(observation.advanced){s.maxCounter=counter;s.lastContent=at;}
      }
      s.frameCallback=el.remote.requestVideoFrameCallback(frame);
    };
    s.frameCallback=el.remote.requestVideoFrameCallback(frame);
  }
  async function waitFor(s,predicate,timeout,message) {
    const end=performance.now()+timeout;
    while(active(s) && !predicate()) {
      if(performance.now()>end) throw new Error(message);
      if(s.terminal) throw Error(s.terminal);
      if(!s.awaitingCarrier && ['failed','closed'].includes(s.pc.connectionState)) throw new Error(`connection ${s.pc.connectionState}`);
      await sleep(50);
    }
    if(!active(s)) throw new Error('call ended');
  }
  function mediaReady(s) { return s.pc.connectionState==='connected' && s.lastVideo!==null && (s.agentMode==='voice-agent/v1' || s.latest?.audio.packetsReceived>0) && !!s.owner; }
  async function start(options={},fallbackLaunch) {
    if(starting) return starting;
    if(call && !call.stopped) { if(!call.armed) throw new Error('call is not ready');return snapshot(call); }
    starting=(async()=>{
      try {return await startAttempt(options,fallbackLaunch);}
      catch(err){
        if(call?.stopRequested || fallbackLaunch || err.reason!=='cold_path_unreachable')throw err;
        return startAttempt(options,err.launchId);
      }
    })().finally(()=>{starting=null;render();});
    return starting;
  }
  async function startAttempt({source=el.source.value,baselineCount=5,headroomRatio=0.8},fallbackLaunch){
    if(!Number.isInteger(baselineCount) || baselineCount<1)throw new Error('baselineCount must be a positive integer');
    if(!Number.isFinite(headroomRatio) || headroomRatio<=0 || headroomRatio>1)throw new Error('headroomRatio must be greater than zero and at most one');
    if(source==='test')source='pattern';
    if(!['pattern','camera','microphone'].includes(source)) throw new Error('source must be pattern (or test), camera, or microphone');
    el.source.value=source;el['voice-timing'].textContent='';
    const s={source,baselineCount,headroomRatio,pc:new RTCPeerConnection(cold.configuration(params.get('stun'))),...stamp(),startedAt:new Date().toISOString(),
      transitions:[],owners:[],sourceFrames:[],frames:[],frameMeta:[],contentFrames:[],counterReadFailures:[],hiddenPeriods:[],longTasks:[],baselines:[],samples:[],events:[],descriptionChanges:[],negotiations:[],restartCalls:[],sampleErrors:[],lastVideo:null,lastAudio:null,lastContent:null,maxCounter:null,armed:false,stopped:false};
    call=s;el.error.textContent='';observePage(s);attach(s);statuses(s);samples(s);
    try {
      // Pin the selected agent before media starts or events are armed. Status
      // polling is diagnostic and must never decide continuity requirements.
      const initialStatus=await json('/demo/status');resultsEnabled=!!initialStatus.results_enabled;captureAttachToken(initialStatus);s.status=initialStatus;
      if(typeof initialStatus.selected_agent!=='string' || !initialStatus.selected_agent.trim())throw new Error('selected agent missing or invalid');
      s.agentMode=initialStatus.selected_agent;selectedIntro(s.agentMode);
      if(el.voice)el.voice.hidden=s.agentMode!=='voice-agent/v1';
      if(s.agentMode==='voice-agent/v1' && source!=='microphone')throw new Error('Select Microphone and test pattern for voice-agent.');
      if(!['on','off'].includes(initialStatus.relayBuffer))throw new Error('relay buffer mode missing or invalid');
      s.relayBuffer=initialStatus.relayBuffer;
      if(typeof initialStatus.launchId!=='string' || !initialStatus.launchId)throw new Error('demo launch identity missing or invalid');
      s.launchId=initialStatus.launchId;
      if(fallbackLaunch && s.launchId!==fallbackLaunch)throw Error('demo launch changed before fallback');
      const stream=await sourceStream(s);
      if(!active(s)){stream.getTracks().forEach((t)=>t.stop());throw new Error('call ended');}
      s.stream=stream;el.local.srcObject=stream;
      for(const kind of ['audio','video']) {const track=stream.getTracks().find((t)=>t.kind===kind);if(!track) throw new Error(`missing ${kind} source`);cold.addMedia(s.pc,track,stream);}
      const {sdp}=await cold.gather(s.pc,await s.pc.createOffer());
      if(!active(s)) throw new Error('call ended');
      const headers=await cold.createHeaders(s.pc,!!fallbackLaunch);
      const response=await request('/calls',{method:'POST',headers:{...headers,'X-Relais-Demo-Launch-ID':s.launchId},body:sdp});
      const location=response.headers.get('Location'),body=await response.text();
      if(response.status!==201) throw new Error(`POST /calls ${response.status}: ${body}`);
      if(!location || !/^\/calls\/[^/]+$/.test(location)) throw new Error('invalid call Location');
      s.resource=location;s.id=decodeURIComponent(location.split('/').at(-1));
      if(s.agentMode==='voice-agent/v1'){s.ptt=new window.relaisPTT.Controller({request,path:`${s.resource}/agent/control`,notice:(message)=>{s.controlNotice=message;if(active(s))el['voice-notice'].textContent=message;}});voiceStatuses(s);}
      if(!active(s)){await request(location,{method:'DELETE'});throw new Error('call ended');}
      const mode=cold.accepted(headers,response.headers,body);
      s.awaitingCarrier=mode.carrier;
      await s.pc.setRemoteDescription({type:'answer',sdp:body});
      if(mode.restart){
        s.relayChange=new window.relaisRelayChange.Controller({pc:s.pc,path:s.resource,request,decode:mode.decode,end:async(message,reason)=>{
          if(!active(s))return;
          s.terminal=message;s.endReason=reason;
          if(s.armed){
            error(new Error(message));await cleanup(s);
            if(reason==='cold_path_unreachable' && !fallbackLaunch && !s.stopRequested && call===s)
              await start({source,baselineCount,headroomRatio},s.launchId).catch(error);
          }
        }});
        s.relayChange.stallEnabled=!mode.carrier;
        s.relayChange.open();
      }
      await waitFor(s,()=>mediaReady(s),15000,'media not ready; test tone may need a page click for Chrome autoplay');
      if(s.terminal)throw Error(s.terminal);
      if(s.awaitingCarrier)s.relayChange.stallEnabled=true;
      s.awaitingCarrier=false;descriptions(s);s.armed=true;s.readyAtMs=performance.now();return snapshot(s);
    }catch(err){error(err);await cleanup(s);if(s.endReason)Object.assign(err,{reason:s.endReason,launchId:s.launchId});throw err;}
  }
  function measurement(s,begin,end,issued=begin,sourceCounterAtIssue=M.UNKNOWN) {
    const before=s.samples.filter((x)=>x.atMs<=begin).at(-1);
    const after=s.samples.filter((x)=>x.atMs<=end).at(-1);
    const presentation=M.gap(s.frames,begin,end);
    const video={method:'decoded counter',...M.content(s.contentFrames,begin,end,issued,sourceCounterAtIssue)};
    const evidenceStart=typeof video.maxStartMs==='number'?Math.min(begin,video.maxStartMs):begin;
    const source=M.sourceDiagnostics(s.sourceFrames,evidenceStart,end);
    const starvedPeriods=s.frameMeta.filter((x)=>x.starved && x.startMs<=end && x.endMs>=evidenceStart);
    return {
      video,presentation,...source,
      audio:{...M.concealment(s.samples,begin,end,s.sampleRate),lastPacketAgeMs:typeof after?.audio.lastPacketReceivedTimestamp==='number'?end-rtcTime(after.audio.lastPacketReceivedTimestamp):M.UNKNOWN},audioDelta:M.delta(before?.audio || {},after?.audio || {}),videoDelta:M.delta(before?.video || {},after?.video || {}),
      hidden:M.hiddenDuring(s.hiddenPeriods,begin,end),starved:source.sourceStarvedPeriods.length>0 || starvedPeriods.length>0 || s.longTasks.some((x)=>x.atMs<=end && x.endMs>=evidenceStart),
      starvedPeriods,
      unreadPeriods:s.contentFrames.flatMap((f,i,list)=>f.counter===M.UNKNOWN?[{startMs:list[i-1]?.atMs ?? f.atMs,endMs:list[i+1]?.atMs ?? end}]:[]).filter((p)=>p.startMs<=end && p.endMs>=evidenceStart),
      longTasks:s.longTasks.filter((x)=>x.atMs<=end && x.endMs>=evidenceStart),samplingErrors:s.sampleErrors.filter((x)=>x.atMs>=begin && x.atMs<=end)};
  }
  function updateHold(s) {
    const h=s.hold,end=s.latest?.atMs ?? h.startedMs,m=measurement(s,h.startedMs,end);
    h.windowEndMs=end;
    for(const kind of ['video','audio'])if(typeof m[kind].maxMs==='number' && m[kind].maxMs>h.runningMax[kind]){h.runningMax[kind]=m[kind].maxMs;h.largestGaps[kind]={...m[kind]};}
    h.freezeDelta=m.videoDelta.freezeCount;h.freezeDurationDelta=m.videoDelta.totalFreezesDuration;
    h.hidden ||= m.hidden;h.starved ||= m.starved;h.measurement=m;
    if(end>=h.dueMs)finishHold(s);
  }
  function finishHold(s) {
    const h=s.hold;if(!h || h.status!=='pending')return;
    h.observedMs=(h.windowEndMs ?? h.startedMs)-h.startedMs;if(h.observedMs<60000)return;
    const end=h.windowEndMs,m=h.measurement || measurement(s,h.startedMs,end);
    h.checkedAt=new Date().toISOString();
    const record={...m,kind:'baseline',connectionStateBefore:'connected',connectionStateAfter:s.pc.connectionState,
      stateChanges:s.transitions.filter((x)=>x.atMs>=h.startedMs && x.atMs<=end),descriptionChanges:s.descriptionChanges.filter((x)=>x.atMs>=h.startedMs && x.atMs<=end),
      iceRestarts:s.restartCalls.filter((x)=>x.atMs>=h.startedMs && x.atMs<=end).length,renegotiations:s.negotiations.filter((x)=>x.atMs>=h.startedMs && x.atMs<=end).length};
    record.hidden ||= h.hidden;record.starved ||= h.starved;
    if(h.largestGaps.video)for(const key of ['maxMs','maxStartMs','maxEndMs','maxEnded'])record.video[key]=h.largestGaps.video[key];
    record.audio.maxMs=typeof record.audio.maxMs==='number'?Math.max(record.audio.maxMs,h.runningMax.audio):M.UNKNOWN;
    h.gapDiagnostics=M.gapDiagnostics(record);
    h.verdict=M.verdict(record,2000);h.status=h.verdict.status;
  }
  function scheduleHold(s) {
    clearTimeout(s.holdTimer);const at=performance.now();
    s.hold={status:'pending',startedAt:new Date().toISOString(),startedMs:at,dueMs:at+60000,stayedConnected:s.pc.connectionState==='connected',runningMax:{video:0,audio:0},largestGaps:{}};
    s.holdTimer=setTimeout(()=>{if(active(s) && s.hold.status==='pending')updateHold(s);},60000);
  }
  async function event(kind) {
    const s=call;
    if(!s || !s.armed || s.pc.connectionState!=='connected') throw new Error('start a connected call first');
    if(typeof s.agentMode!=='string' || !s.agentMode.trim())throw new Error('selected agent is not established');
    if(s.busy) throw new Error('an action is already in progress');
    s.busy=true;el.error.textContent='';clearTimeout(s.holdTimer);
    if(s.hold) s.hold.status='superseded';
    try {
      await waitFor(s,()=>performance.now()-s.readyAtMs>=1200,2000,'media lookback not ready');
      await sample(s);
      const issued=performance.now(), begin=M.windowStart(issued,s.previousWindowEnd);
      const before=s.samples.filter((sample)=>sample.atMs<=begin).at(-1) || s.latest;
      if(!before) throw new Error('no inbound stats');
      const record={n:(kind==='baseline'?s.baselines:s.events).length+1,kind,...stamp(),from:s.owner,to:null,issuedAtMs:issued,sourceCounterAtIssue:s.sourceCounter ?? M.UNKNOWN,noiseFloor:M.noiseFloor(s.baselines,s.baselineCount),windowStartMs:begin,connectionStateBefore:s.pc.connectionState};
      try {
        if(kind==='baseline'){record.to=record.from;}else record.server=await json(kind==='move'?`${s.resource}/move`:`/demo/${kind}`,{method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify({id:s.id})});
        if(record.server){record.from=record.server.from || record.from;record.to=record.server.to || record.server.drain?.moves.find((m)=>m.id===s.id)?.to;}
      }catch(err){record.error=String(err);record.server=err.server || null;}
      record.responseAtMs=performance.now();
      await sleep(2000);
      if(active(s))try {
        await sample(s);
        // Close both media windows on the receiver's stats clock. Cached stats
        // must cover the entire two-second settle, not leave an unseen tail.
        await waitFor(s,()=>s.latest?.atMs>=record.responseAtMs+2000,1000,'stats did not cover the measurement window');
      }catch(err){s.sampleErrors.push({...stamp(),error:String(err)});}
      const end=s.latest?.atMs>=issued?s.latest.atMs:performance.now();
      record.windowEndMs=end;record.windowMs=end-begin;record.requestMs=record.responseAtMs-issued;
      Object.assign(record,measurement(s,begin,end,issued,record.sourceCounterAtIssue));
      record.contentResumedMs=record.video.contentResumedMs ?? M.UNKNOWN;
      record.gapDiagnostics=M.gapDiagnostics(record);
      record.noiseGate=M.noiseGate(record.noiseFloor,s.baselineCount,100,s.headroomRatio);
      Object.assign(record,M.noiseDiagnostics(record,record.frameIntervalMs));
      record.timeToFirstNewContentMs=record.video.firstNewContentMs ?? M.UNKNOWN;
      record.timeToFirstLiveFrameMs=M.firstLiveFrame(kind,s.contentFrames,issued,end,record.video.contentResumedMs);
      s.previousWindowEnd=end;
      record.connectionStateAfter=s.pc.connectionState;
      record.samplingErrors=s.sampleErrors.filter((e)=>e.atMs>=begin && e.atMs<=end);
      record.stateChanges=s.transitions.filter((e)=>e.atMs>=begin && e.atMs<=end);
      record.descriptionChanges=s.descriptionChanges.filter((e)=>e.atMs>=begin && e.atMs<=end);
      record.renegotiations=s.negotiations.filter((e)=>e.atMs>=begin && e.atMs<=end).length;
      record.iceRestarts=s.restartCalls.filter((e)=>e.atMs>=begin && e.atMs<=end).length+record.descriptionChanges.filter((e)=>e.iceRestart).length;
      if(kind!=='baseline' && (s.agentMode==='demo' || record.server?.agent_continuity)) {
        record.agentContinuity=record.server?.agent_continuity || null;
        if(record.agentContinuity) {
          try {record.agentContinuity.observed_after=await json(`/demo/agent/${encodeURIComponent(s.id)}`);}
          catch(err) {record.agentContinuity.errors=[...(Array.isArray(record.agentContinuity.errors)?record.agentContinuity.errors:[]),`post-event: ${err}`];}
        }
        record.agentVerdict=A.verdict(kind,record.agentContinuity);
      }
      record.windowVerdict=M.verdict(record);record.windowPass=record.windowVerdict.status==='pass'?true:record.windowVerdict.status==='fail'?false:null;
      (kind==='baseline'?s.baselines:s.events).push(record);
      if(active(s)) scheduleHold(s);
      else s.hold={status:'fail',verdict:{status:'fail',reasons:['call ended during event']}};
      return kind==='baseline'?record:snapshot(s).events.at(-1);
    }finally{s.busy=false;render();}
  }
  async function run(kind,n,spacingMs=3000) {
    if(!Number.isInteger(n) || n<1 || !Number.isFinite(spacingMs) || spacingMs<0) throw new Error('positive integer count and nonnegative spacing required');
    const s=call;if(!s || s.script || s.busy) throw new Error('call missing or another action is running');
    s.script=kind;
    const records=[];
    try {
      // Establish a full, media-bearing lookback for the first event.
      await sleep(Math.max(0,1200-(performance.now()-s.readyAtMs)));
      for(let i=0;i<n;i++) {
        if(!active(s)) throw new Error('call ended during scripted run');
        const at=performance.now();records.push(await event(kind));
        if(i<n-1) await sleep(Math.max(0,spacingMs-(performance.now()-at)));
      }
      return records;
    }finally{s.script=null;render();}
  }
  async function waitForLongHold() {
    const s=call;if(!s?.hold) throw new Error('run an event first');
    while(active(s) && s.hold.status==='pending') await sleep(100);
    return snapshot(s).longHold;
  }
  async function cleanup(s) {
    if(s.stopped)return;
    if(s.hold?.status==='pending') {const hidden=M.hiddenDuring(s.hiddenPeriods,s.hold.startedMs,performance.now());s.hold.status=hidden?'invalid':'inconclusive';s.hold.verdict={status:s.hold.status,reasons:[hidden?'page hidden':'call stopped before 60 s']};}
    s.relayChange?.close();s.ptt?.close();s.stoppedAtMs=performance.now();s.stopped=true;clearInterval(s.sourceTimer);clearTimeout(s.holdTimer);
    if(s.frameCallback!==undefined) el.remote.cancelVideoFrameCallback(s.frameCallback);
    clearInterval(s.delayTimer);s.performanceObserver?.disconnect();s.intersection?.disconnect();document.removeEventListener('visibilitychange',s.visibilityListener);
    s.pc.close();note(s,'connection','closed');note(s,'ice','closed');
    if(s.cameraCallback!==undefined)s.cameraVideo.cancelVideoFrameCallback(s.cameraCallback);
    if(s.cameraVideo){s.cameraVideo.pause();s.cameraVideo.srcObject=null;}
    s.microphoneStream?.getTracks().forEach((t)=>t.stop());
    s.cameraStream?.getTracks().forEach((t)=>t.stop());s.canvasStream?.getTracks().forEach((t)=>t.stop());
    s.stream?.getTracks().forEach((t)=>t.stop());
    if(s.audioContext) await s.audioContext.close();
    if(s.resource && s.endReason!=='cold_path_unreachable') {try{const response=await request(s.resource,{method:'DELETE'});if(!response.ok) throw new Error(`DELETE ${response.status}`);}catch(err){s.cleanupError=String(err);error(err);}}
    lastResult=snapshot(s);render();
  }
  async function stop() {if(call){call.stopRequested=true;await cleanup(call);}return snapshot(call);}
  async function runChecklist() {
    const s=call;if(!s || !s.armed || s.checklist || s.script || s.busy)throw new Error('start a ready call with no other action first');
    s.checklist=true;
    const ensureCall=()=>{if(!active(s))throw new Error('call ended during checklist');};
    try {
      // Two spare baselines: a source hiccup can exclude one, and the noise
      // floor keeps the last baselineCount valid ones.
      await run('baseline',s.baselineCount+2);ensureCall();
      await run('move',10);ensureCall();
      await run('kill',10);ensureCall();
      await waitForLongHold();ensureCall();
    }
    finally{s.checklist=false;render();void uploadResults(snapshot(s));}
    return snapshot(s);
  }
  async function uploadResults(body) {
    if(!resultsEnabled)return;
    let timer;
    try {
      if(typeof body!=='string')body=JSON.stringify(body);
      const controller=new AbortController();
      const expired=new Promise((_,reject)=>controller.signal.addEventListener('abort',()=>reject(new Error('Results upload timed out after 10 s')),{once:true}));
      timer=setTimeout(()=>controller.abort(),10000);
      // Race the deadline as well as aborting transport, so even an adapter
      // that ignores AbortSignal cannot leave a pending upload forever.
      const response=await Promise.race([
        request('/demo/results',{method:'POST',headers:{'Content-Type':'application/json'},body,signal:controller.signal}),
        expired
      ]);
      if(response.status===404){resultsEnabled=false;return;}
      if(!response.ok)throw new Error(`Results upload failed: HTTP ${response.status}`);
    }catch(err){error(err);}finally{clearTimeout(timer);}
  }
  function saveResults() {
    const record=snapshot(call),body=JSON.stringify(record,null,2)+'\n',blob=new Blob([body],{type:'application/json'});
    const url=URL.createObjectURL(blob),a=document.createElement('a');
    a.href=url;a.download=`relais-${record.source || 'idle'}-${new Date().toISOString().replace(/[:.]/g,'-')}.json`;
    a.click();setTimeout(()=>URL.revokeObjectURL(url),1000);void uploadResults(body);return record;
  }
  function pttPress() {
    const s=call;if(!s || !active(s) || !s.ptt || s.pttHeld)return;
    s.voiceTimingPending=true;s.voiceTimingPreviousTurn=s.voice?.turn;el['voice-timing'].textContent='';
    s.pttHeld=true;s.controlNotice='';el.ptt.textContent='Release to answer';el['voice-notice'].textContent='Sending start…';
    return s.ptt.send('ptt.start').catch(()=>{});
  }
  function pttRelease() {
    const s=call;if(!s?.pttHeld)return;s.pttHeld=false;el.ptt.textContent='Hold to talk';
    return s.ptt.send('ptt.stop').catch(()=>{});
  }
  if(el.ptt) {
    el.ptt.addEventListener('pointerdown',(e)=>{if(e.button!==0)return;e.preventDefault();el.ptt.setPointerCapture?.(e.pointerId);pttPress();});
    for(const name of ['pointerup','pointercancel','lostpointercapture'])el.ptt.addEventListener(name,()=>pttRelease());
    el.ptt.addEventListener('keydown',(e)=>{if([' ','Enter'].includes(e.key)){e.preventDefault();if(!e.repeat)pttPress();}});
    el.ptt.addEventListener('keyup',(e)=>{if([' ','Enter'].includes(e.key)){e.preventDefault();pttRelease();}});
    window.addEventListener('blur',()=>pttRelease());
    document.addEventListener('visibilitychange',()=>{if(document.hidden)pttRelease();});
  }
  el.source.value=['camera','microphone'].includes(params.get('source'))?params.get('source'):'pattern';
  window.relaisDemo={pttStart:()=>pttPress(),pttStop:()=>pttRelease(),runChecklist,saveResults,start,runBaseline:(n=call?.baselineCount || 5,ms)=>run('baseline',n,ms),runMoves:(n,ms)=>run('move',n,ms),runKills:(n,ms)=>run('kill',n,ms),runDrains:(n,ms)=>run('drain',n,ms),results:()=>snapshot(call),agentStatus:async()=>{if(!call?.id)throw new Error("start a call first");return json(`/demo/agent/${encodeURIComponent(call.id)}`);},waitForLongHold,stop};
  el.save.onclick=saveResults;el.check.onclick=()=>runChecklist().catch(error);
  el.start.onclick=()=>start().catch(error);el.stop.onclick=()=>stop().catch(error);
  for(const kind of ['move','drain','kill']) el[kind].onclick=()=>event(kind).catch(error);
  el.audio.onchange=()=>{el.remote.muted=!el.audio.checked;el.remote.play().then(()=>{if(call)call.playback=el.remote.muted?'muted':'playing';},error);if(call && !call.stopped && call.audioContext?.state==='suspended') call.audioContext.resume().catch(error);};
  document.addEventListener('pointerdown',()=>{if(call && !call.stopped && call.audioContext?.state==='suspended') call.audioContext.resume().catch(error);});
  window.addEventListener('pagehide',()=>{if(call?.resource)request(call.resource,{method:'DELETE',keepalive:true}).catch(()=>{});});
  json('/demo/status').then((status)=>{
    resultsEnabled=!!status.results_enabled;captureAttachToken(status);selectedIntro(status.selected_agent);showRelayAddresses(status);
    if(['on','off'].includes(status.relayBuffer))pageRelayBuffer=status.relayBuffer;
    render();
  }).catch(()=>{});
  setInterval(render,1000);render();
  if(params.get('autostart')==='1')start().catch(error);
})();
