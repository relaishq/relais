'use strict';
const test = require('node:test');
const assert = require('node:assert/strict');
const {selected, decoded, ProgressReporter, checkCapabilities} = require('./caller.js');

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
