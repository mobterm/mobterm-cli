// Controlled native-event contract tests. These are not real-host loading evidence.
import assert from 'node:assert/strict';
import {testNativeReply} from './test-native-reply.mjs';
await testNativeReply();
import { createHash, createHmac, hkdfSync } from 'node:crypto';
import { readFile, mkdtemp, writeFile, chmod, rm } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { spawn as spawnChild } from 'node:child_process';
// Explicit client runtime: Node's default solid-js export is SSR (no-op effects).
import { createEffect, createRoot, createSignal } from './native-adapter-tests/node_modules/solid-js/dist/solid.js';
// Same immutable UTF-8 request, length framing and domain-separated MAC as Go/Swift.
const golden=JSON.parse(await readFile(new URL('../testdata/interaction-v1.json',import.meta.url),'utf8'));
const frame=golden.frame;
const sha256=text=>createHash('sha256').update(text,'utf8').digest('hex');
assert.equal(sha256(golden.request_json),frame.digest);
assert.equal(sha256(frame.response_json),frame.response_digest);
const signatureInput=Buffer.concat(['mobterm/interaction/1',frame.pair_id,frame.request_id,frame.digest,frame.kind,frame.action,frame.response_digest,frame.decision_id,String(frame.policy_generation),String(frame.request_revision),String(frame.expires_at)].map(value=>{const body=Buffer.from(value,'utf8'),header=Buffer.alloc(4);header.writeUInt32BE(body.length);return Buffer.concat([header,body]);}));
assert.equal(signatureInput.toString('base64'),golden.signature_input_base64);
const derived=hkdfSync('sha256',Buffer.from(golden.key_base64,'base64'),Buffer.from(frame.pair_id),Buffer.from('mobterm/interaction/1'),32);
assert.equal(createHmac('sha256',derived).update(signatureInput).digest('base64'),frame.proof);
const temp = await mkdtemp(join(tmpdir(), 'mobterm-native-contract-'));
const output = join(temp, 'events.jsonl');
const recorder = join(temp, 'notify');
// A deliberate first-write delay exceeds the former two-second sleep. This
// proves assertions observe completed children instead of a timing assumption.
await writeFile(recorder, `#!${process.execPath}\nconst fs=require('node:fs');let b='';process.stdin.on('data',x=>b+=x);process.stdin.on('end',()=>{const first=!fs.existsSync(${JSON.stringify(output)});setTimeout(()=>fs.appendFileSync(${JSON.stringify(output)},b+'\\n'),first?2200:0);});`);
await chmod(recorder, 0o700);
const children = new Set();
const rejectedRegistrationHelper = join(temp,'rejectedRegistration-helper');
const notificationChildren = new Set();
let gateQueries = 0;
const spawn = (...args) => {
  if (args[1]?.[0] === "interaction" && args[1][1] === "pi-gate") gateQueries++;
  // Host lifecycle commands are local framed calls; only notify writes the
  // fixture's newline-delimited native event stream.
  const child = args[0] !== rejectedRegistrationHelper && args[1]?.[0] === "reply" && args[1]?.[1] === "host"
    ? spawnChild(process.execPath, ["-e",'process.stdin.resume();process.stdin.on("end",()=>console.log("{}"));'],args[2])
    : spawnChild(...args);
  children.add(child);
  if (args[1]?.[0] === 'notify') notificationChildren.add(child);
  child.once('close', () => { children.delete(child); notificationChildren.delete(child); });
  return child;
};
// A state and reminder may use several real children in the serial bridge.
// Wait for their close events and the bridge's next drain microtask; a fixed
// sleep could inspect an incomplete queue, especially during Simulator tests.
const settleChildren = async (pending = children) => waitFor(async () => {
  await new Promise(resolve => setImmediate(resolve));
  await new Promise(resolve => setImmediate(resolve));
  return pending.size === 0;
}, 'native child queue did not settle', 30000);
const allEvents = async () => {
  // A legitimate native approval waiter is independent of event observation.
  await settleChildren(notificationChildren);
  try { return (await readFile(output, 'utf8')).trim().split('\n').filter(Boolean).map(JSON.parse); }
  catch (error) { if (error.code === 'ENOENT') return []; throw error; }
};
// Preserve the earlier reminder ownership assertions while states use their own channel.
const events = async () => (await allEvents()).filter(v => ["session.execution.succeeded","permission.asked","form.created"].includes(v.event) || v.event === "agent_settled" && v.aborted === false);
const waitFor = async (condition, message, budget = 5000) => {
  const deadline=Date.now()+budget;
  while(!await condition()) {
    assert.ok(Date.now()<deadline,message);
    await new Promise(resolve=>setTimeout(resolve,25));
  }
};
let diagnostics = 0;
globalThis.__mobtermFixture = { Plugin: { define: x => x }, createEffect, createRoot, spawn };
async function load(source, version = '1.5.1', executable = recorder) {
  let text = await readFile(new URL(`../adapters/${source === 'omp' ? 'omp/mobterm-omp.ts' : source === 'pi' ? 'pi/mobterm-jumpto.ts' : 'opencode/tui.js'}`, import.meta.url), 'utf8');
  text = text.replace('__MOBTERM_MINIMUM_JS__', await readFile(new URL('../adapters/shared/minimum.js', import.meta.url), 'utf8'))
    .replace('__MOBTERM_REPLY_JS__', await readFile(new URL('../adapters/shared/reply.js', import.meta.url), 'utf8'));
  text = text.replace('__MOBTERM_MINIMUMS_JSON__', await readFile(new URL('../adapters/minimums.json', import.meta.url), 'utf8'));
  text = text.replaceAll('__MOBTERM_CLI_JSON__', JSON.stringify(executable)).replaceAll('__MOBTERM_STORE_JSON__', JSON.stringify(temp))
    .replace('import { spawn } from "node:child_process";', 'const {spawn} = globalThis.__mobtermFixture;')
    .replace('import { Plugin } from "@opencode/plugin/tui";', 'const {Plugin} = globalThis.__mobtermFixture;')
    .replace('import { createEffect, createRoot } from "solid-js";', 'const {createEffect, createRoot} = globalThis.__mobtermFixture;')
    .replace('import { VERSION } from "@earendil-works/pi-coding-agent";', `const VERSION = ${JSON.stringify(version)};`);
  return (await import(`data:text/javascript;base64,${Buffer.from(text).toString('base64')}#${Math.random()}`)).default;
}
const supportedServer = {info:async()=>({pid:1000,version:'2.3.2'})};
function host(memory = { instance: 'test-instance', seen: [] }, router = createSignal('root')) {
  const handlers = new Map(), sessions = new Map();
  for (const [id, parentID] of [['root'], ['child', 'root'], ['other'], ['orphan', 'missing']])
    sessions.set(id, { id, parentID, location: { directory: '/fixture' } });
  let reads = 0;
  const [selected, setSelected] = router;
  const pending = new Map(), messages = new Map(), messageReads = [];
  const context = {
    client:{server:supportedServer},
    app: {version:'2.3.2',channel:'latest'}, storage:{memory:()=>[memory, f=>f(memory)]},
    ui:{router:{current:()=>{reads++;return {type:'session',sessionID:selected()};}},toast:{show:()=>{diagnostics++;}}},
    data:{on:(type,f)=>{let list=handlers.get(type)??[];list.push(f);handlers.set(type,list);return()=>handlers.set(type,list.filter(x=>x!==f));},session:{
      get:id=>sessions.get(id), root:id=>id==='child'?'root':id,
      family:id=>id==='root'?['root','child']:[id],
      message:{get:(sessionID,messageID)=>{messageReads.push([sessionID,messageID]);return messages.get(JSON.stringify([sessionID,messageID]));}},
      permission:{list:id=>pending.get(id)??[]},form:{list:id=>pending.get(id)??[]},
    }},
  };
  return {context,memory,pending,messages,messageReads,sessions,emit:(type,id,data)=>{for(const f of handlers.get(type)??[])f({type,id,data});},
    route:setSelected,router,reads:()=>reads,handlers};
}
try {
  const plugin = await load('opencode');
  // Same live router and TUI memory across activations; the fixture never removes observers.
  const sharedRouter=createSignal('root'), sharedMemory={instance:'reload-tui',seen:[]};
  const retired=[];
  for(let cycle=0;cycle<5;cycle++) {
    const current=host(sharedMemory,sharedRouter), dispose=plugin.setup(current.context);
    assert.equal(current.reads(),1,'real client effect runs at setup');
    current.route('other');
    assert.equal(current.reads(),2,'real signal reruns active observer');
    for(const [old,reads] of retired) assert.equal(old.reads(),reads,'retired activation never reads shared router');
    dispose();dispose();
    assert.equal([...current.handlers.values()].flat().length,0,'all native listeners removed');
    retired.push([current,current.reads()]);
    current.route('root');
    assert.equal(current.reads(),2,'cleanup removes reactive subscription');
  }
  const partial=host(sharedMemory,sharedRouter), originalOn=partial.context.data.on;
  let registrations=0;
  partial.context.data.on=(...args)=>{if(++registrations===4)throw Error('fixture setup failure');return originalOn(...args);};
  assert.doesNotThrow(()=>plugin.setup(partial.context));
  assert.equal(registrations,4,'exercise partial listener registration');
  const partialReads=partial.reads();
  partial.route('other');
  assert.equal(partial.reads(),partialReads,'failed setup disposes route effect');
  assert.equal([...partial.handlers.values()].flat().length,0,'failed setup releases earlier listeners');
  const failedRoute=host();let failedReads=0;
  failedRoute.context.ui.router.current=()=>{failedReads++;sharedRouter[0]();throw Error('fixture route failure');};
  assert.doesNotThrow(()=>plugin.setup(failedRoute.context));
  sharedRouter[1]('root');
  assert.equal(failedReads,1,'failure during initial effect releases its subscription');
  const h=host(), cleanup=plugin.setup(h.context);
  h.emit('session.execution.started','evt_start',{sessionID:'root'});
  h.emit('session.execution.succeeded','evt_root',{sessionID:'root'});
  h.emit('session.execution.succeeded','evt_root',{sessionID:'root'});
  assert.equal((await events()).length,1,'root success once');
  for(const sessionID of ['child','other','global','unknown','orphan']) h.emit('session.execution.succeeded','evt_'+sessionID,{sessionID});
  h.emit('session.execution.failed','evt_failed',{sessionID:'root'});
  h.emit('session.execution.succeeded','evt_after_failure',{sessionID:'root'});
  assert.equal((await events()).length,1,'unknown/child/other/failed excluded');
  h.emit('session.execution.started','evt_again',{sessionID:'root'});
  h.pending.set('child',[{id:'req_child',sessionID:'child'}]);
  h.emit('permission.asked','evt_permission',{id:'req_child',sessionID:'child'});
  assert.equal((await events()).length,2,'child permission belongs visible root');
  h.emit('permission.asked','evt_absent',{id:'absent',sessionID:'root'});
  h.pending.set('root',[{id:'form_1',sessionID:'root'}]);
  h.emit('form.created','evt_form',{form:{id:'form_1',sessionID:'root'}});
  h.emit('form.replied','evt_reply',{id:'form_1',sessionID:'root'});
  assert.equal((await events()).length,2,'answered before queue starts excluded');
  h.pending.set('root',[{id:'form_2',sessionID:'root'}]);
  h.emit('form.created','evt_form_2',{form:{id:'form_2',sessionID:'root'}});
  assert.equal((await events()).length,3,'pending form delivered');
  h.emit('session.execution.succeeded','evt_late',{sessionID:'root'});
  h.route('other');h.route('root');
  assert.equal((await events()).length,3,'switch away and back invalidates queued work');
  cleanup();
  const again=host(h.memory,h.router), cleanAgain=plugin.setup(again.context);
  again.emit('session.execution.succeeded','evt_root',{sessionID:'root'});
  assert.equal((await events()).length,3,'memory survives reload');
  const second=host({instance:'second-tui',seen:[]}), cleanSecond=plugin.setup(second.context);
  second.emit('session.execution.succeeded','evt_root',{sessionID:'root'});
  assert.equal((await events()).length,4,'same root another TUI remains independent');
  cleanAgain();cleanSecond();
  const unsupported=host();unsupported.context.app.version='1.99.0';plugin.setup(unsupported.context)?.();
  assert.equal(unsupported.handlers.size,0);
  const preview=host();preview.context.app.version='3.0.0-rc.1';preview.context.app.channel='dev';
  const stopPreview=plugin.setup(preview.context);assert.ok(preview.handlers.size>0);stopPreview();
  unsupported.context.app.channel='latest';unsupported.context.app.version='2.0.0-beta';plugin.setup(unsupported.context)?.();
  assert.equal(unsupported.handlers.size,0,'prerelease runtime rejected');
  const malformed=host(),cleanMalformed=plugin.setup(malformed.context);
  malformed.emit('session.execution.succeeded','x'.repeat(8192),{sessionID:'root'});
  malformed.emit('unknown.native.event','evt_unknown',{sessionID:'root'});
  cleanMalformed();
  assert.equal((await events()).length,4,'oversize identity and unknown event ignored');
  const missingPlugin=await load('opencode','1.3.0',join(temp,'missing-cli'));
  const missing=host(),cleanMissing=missingPlugin.setup(missing.context);
  missing.emit('session.execution.succeeded','evt_missing_one',{sessionID:'root'});
  missing.emit('session.execution.succeeded','evt_missing_two',{sessionID:'root'});
  assert.equal((await events()).length,4,'missing CLI never interrupts handlers or emits data');
  assert.equal(diagnostics,1,'spawn failures report one generic diagnostic');
  cleanMissing();
  // Real child processes: intentional cancellation is silent and cannot consume
  // the diagnostic reserved for a later genuine failure in the same activation.
  const childMode=join(temp,'child-mode'), childReady=join(temp,'child-ready');
  const controlled=join(temp,'controlled-notify');
  await writeFile(controlled, `#!${process.execPath}\nconst fs=require('node:fs');process.stdin.resume();process.stdin.on('end',()=>{const mode=fs.readFileSync(${JSON.stringify(childMode)},'utf8');fs.writeFileSync(${JSON.stringify(childReady)},String(process.pid));if(mode==='fail')process.exit(1);setInterval(()=>{},1000);});`);
  await chmod(controlled,0o700);
  const readyPID=async()=>{try{return Number(await readFile(childReady,'utf8'));}catch{return 0;}};
  const exited=pid=>{try{process.kill(pid,0);return false;}catch{return true;}};
  for(const source of ['opencode','pi']) {
    diagnostics=0;
    await writeFile(childMode,'hold');await rm(childReady,{force:true});
    const adapter=await load(source,'1.5.1',controlled);
    let send,cancel,stop;
    if(source==='opencode') {
      const active=host();stop=adapter.setup(active.context);
      send=id=>active.emit('session.execution.succeeded',id,{sessionID:'root'});
      cancel=()=>{active.route('other');active.route('root');};
    } else {
      const callbacks=new Map();adapter({on:(name,f)=>callbacks.set(name,f)});
      const context={mode:'tui',sessionManager:{getSessionId:()=> 'pi-cancel'},ui:{notify:()=>{diagnostics++;}}};
      const emit=(name,event={})=>callbacks.get(name)(event,context);
      emit('session_start');
      send=()=>{emit('agent_start');emit('agent_settled',{aborted:false});};
      cancel=()=>emit('session_start');stop=()=>emit('session_shutdown');
    }
    send('cancel-active');await waitFor(readyPID,source+' child starts');
    const pid=await readyPID();cancel();await waitFor(()=>exited(pid),source+' cancelled child exits');
    await settleChildren();
    assert.equal(diagnostics,0,source+' active cancellation has no failure diagnostic');
    await writeFile(childMode,'fail');await rm(childReady,{force:true});
    send('real-failure');await waitFor(()=>diagnostics===1,source+' later nonzero exit still warns');
    send('another-failure');await settleChildren();
    assert.equal(diagnostics,1,source+' failures stay bounded');stop();
  }
  diagnostics=0;
  await writeFile(childMode,'hold');await rm(childReady,{force:true});
  const timeoutPlugin=await load('opencode','1.3.0',controlled), timeoutHost=host();
  const stopTimeout=timeoutPlugin.setup(timeoutHost.context);
  timeoutHost.emit('session.execution.succeeded','timeout',{sessionID:'root'});
  await waitFor(readyPID,'timeout child starts');const timeoutPID=await readyPID();
  await waitFor(()=>diagnostics===1,'real ten-second timeout warns',12000);
  await waitFor(()=>exited(timeoutPID),'timed out child exits');
  assert.equal(diagnostics,1,'timeout and subsequent close warn once');stopTimeout();
  diagnostics=0;
  const overflow=host({instance:'overflow',seen:[]}), cleanOverflow=plugin.setup(overflow.context);
  for(let index=0;index<40;index++) overflow.emit('session.execution.succeeded','evt_overflow_'+index,{sessionID:'root'});
  cleanOverflow();
  assert.equal(diagnostics,1,'queue overflow emits one generic diagnostic');
  assert.equal((await events()).length,4,'cleanup drops queued work');
  const extension=await load('pi');const handlers=new Map();extension({on:(name,f)=>handlers.set(name,f)});
  let session='pi-session';const ctx={mode:'tui',sessionManager:{getSessionId:()=>session},ui:{notify:()=>{}}};
  const emit=(name,event={})=>handlers.get(name)?.(event,ctx);
  emit('session_start');emit('agent_settled',{aborted:false});
  emit('agent_start');emit('agent_settled',{aborted:true});emit('agent_settled');
  assert.equal((await events()).length,4,'Pi reload half-round and aborted/missing ignored');
  emit('agent_start');emit('agent_start');emit('agent_settled',{aborted:false});emit('agent_settled',{aborted:false});
  assert.equal((await events()).length,5,'Pi final settled once');
  emit('agent_start');session='different';emit('agent_settled',{aborted:false});
  emit('session_start');emit('agent_start');emit('agent_settled',{aborted:false});emit('session_shutdown');
  assert.equal((await events()).length,5,'session switch/shutdown invalidate');
  for(const mode of ['rpc','print','json']) {ctx.mode=mode;emit('session_start');emit('agent_start');emit('agent_settled',{aborted:false});}
  assert.equal((await events()).length,5,'non TUI excluded');
  assert.equal(handlers.has('ui_prompt_start'),true,'Pi exposes the native observation interval');
  for(const value of await events()) {
    assert.equal(value.adapter_revision,2);
    assert.equal(typeof value.run_id,'string');
    for(const key of Object.keys(value)) assert.ok(['summary','aborted','adapter_revision','runtime_version','server_version','event','session_id','run_id','event_id','instance_id','hook_event_name','tool_name','tool_use_id','tool_input','request_id','unavailable_reason'].includes(key));
  }
  ctx.mode='tui';session='state-session';emit('session_start');emit('agent_start');
  emit('tool_execution_start',{toolCallId:'tool-one',toolName:'bash',args:{secret:'not uploaded'}});
  emit('tool_execution_start',{toolCallId:'tool-two',toolName:'read',args:{secret:'not uploaded'}});
  emit('tool_execution_end',{toolCallId:'tool-one',toolName:'bash',isError:true,result:{secret:'not uploaded'}});
  emit('ui_prompt_start',{reason:'ui_prompt',kind:'confirm',title:'not uploaded'});
  emit('ui_prompt_end',{reason:'ui_prompt',kind:'confirm'});
  emit('agent_settled',{aborted:true});
  const states=(await allEvents()).filter(e=>e.session_id==='state-session');
  assert.ok(states.some(e=>e.event==='agent_start'));
  assert.equal(states.filter(e=>e.event==='tool_execution_start').length,2);
  assert.ok(states.some(e=>e.tool_status==='failed'));
  assert.ok(states.some(e=>e.event==='ui_prompt_start'));
  assert.ok(states.some(e=>e.event==='agent_settled'&&e.aborted===true));
  assert.equal(JSON.stringify(states).includes('not uploaded'),false);
  emit('session_shutdown');
  // Resolved requests emit exact same-session/run observations, without a
  // second reminder, even if no later tool/completion event is emitted.
  const resolving=host(), disposeResolving=plugin.setup(resolving.context);
  resolving.emit('session.execution.started','resolve-start',{sessionID:'root'});
  resolving.pending.set('root',[{id:'permission-one',sessionID:'root'},{id:'form-two',sessionID:'root'}]);
  resolving.emit('permission.asked','resolve-asked',{id:'permission-one',sessionID:'root'});
  resolving.emit('form.created','resolve-form',{form:{id:'form-two',sessionID:'root'}});
  const beforeResolve=(await allEvents()).filter(e=>e.event_id.startsWith('resolve-'));
  const asked=beforeResolve.find(e=>e.event_id==='resolve-asked');
  assert.equal(asked.request_id,'permission-one');
  resolving.emit('permission.replied','resolve-replied',{requestID:'permission-one',sessionID:'root'});
  resolving.emit('permission.replied','resolve-duplicate',{requestID:'permission-one',sessionID:'root'});
  resolving.emit('form.cancelled','resolve-cancelled',{id:'form-two',sessionID:'root'});
  let resolutionEvents=(await allEvents()).filter(e=>e.event_id.startsWith('resolve-'));
  const replied=resolutionEvents.find(e=>e.event_id==='resolve-replied');
  assert.equal(replied.request_id,'permission-one');assert.equal(replied.run_id,asked.run_id);
  assert.equal(replied.session_id,asked.session_id);
  assert.ok(resolutionEvents.some(e=>e.event==='form.cancelled'&&e.request_id==='form-two'));
  assert.ok(!resolutionEvents.some(e=>e.event_id==='resolve-duplicate'));
  resolving.pending.set('child',[{id:'child-form',sessionID:'child'}]);
  resolving.emit('form.created','resolve-child-form',{form:{id:'child-form',sessionID:'child'}});
  await allEvents();
  resolving.emit('form.replied','resolve-child-reply',{id:'child-form',sessionID:'child'});
  resolutionEvents=await allEvents();
  assert.ok(resolutionEvents.some(e=>e.event_id==='resolve-child-reply'&&e.session_id==='child'&&e.run_id===asked.run_id));
  resolving.pending.set('root',[{id:'stale-form',sessionID:'root'}]);
  resolving.emit('form.created','resolve-stale-form',{form:{id:'stale-form',sessionID:'root'}});
  await allEvents();resolving.route('other');resolving.route('root');
  resolving.emit('form.replied','resolve-stale-reply',{id:'stale-form',sessionID:'root'});
  assert.ok(!(await allEvents()).some(e=>e.event_id==='resolve-stale-reply'));
  resolving.emit('session.execution.started','resolve-next-run',{sessionID:'root'});
  resolving.pending.set('root',[{id:'terminal-form',sessionID:'root'}]);
  resolving.emit('form.created','resolve-terminal-form',{form:{id:'terminal-form',sessionID:'root'}});
  await allEvents();
  resolving.emit('session.execution.succeeded','resolve-terminal',{sessionID:'root'});
  await allEvents();
  resolving.emit('form.replied','resolve-after-terminal',{id:'terminal-form',sessionID:'root'});
  assert.ok(!(await allEvents()).some(e=>e.event_id==='resolve-after-terminal'));
  disposeResolving();
  resolving.emit('form.replied','resolve-after-cleanup',{id:'stale-form',sessionID:'root'});
  assert.ok(!(await allEvents()).some(e=>e.event_id==='resolve-after-cleanup'));
  // Exact OpenCode native approval handoff, distinct from the observation queue.
  const decider=join(temp,'decider');
  await writeFile(decider, `#!${process.execPath}\nlet b='';process.stdin.on('data',x=>b+=x);process.stdin.on('end',()=>{if(process.argv.includes('authorize')){process.stdout.write(JSON.stringify({allowed:!require('node:fs').existsSync(${JSON.stringify(join(temp,'revoked'))})}));return;}if(process.argv.includes('receipt'))return;const p=JSON.parse(b);if(p.tool_input?.action==='bash')process.stdout.write(JSON.stringify({request_id:'request',owner_token:'owner',action:'allow_once',expires_at:Math.floor(Date.now()/1000)+30}));});`);
  await chmod(decider,0o700);
  const approvalPlugin=await load('opencode','1.3.0',decider);
  const approving=host();approving.context.app.version="2.2.5";let nativeReplies=[];
  const request={id:'request-approval',sessionID:'root',action:'bash',resources:['echo hello'],metadata:{command:'echo hello'}};
  approving.pending.set('root',[request]);
  approving.context.client={server:supportedServer,permission:{list:async()=>[{...request}],get:async()=>({...request}),reply:async value=>nativeReplies.push(value)}};
  const disposeApproval=approvalPlugin.setup(approving.context);
  approving.emit('permission.asked','approval-event',request);
  await waitFor(()=>nativeReplies.length===1,'native permission reply not delivered');
  assert.deepEqual(nativeReplies[0],{sessionID:'root',requestID:request.id,decision:'once'});
  approving.emit('permission.asked','approval-event',request);
  await settleChildren();assert.equal(nativeReplies.length,1,'same occurrence not replayed');
  let pendingReads=0;approving.context.client.permission.get=async()=>++pendingReads===1?({...request}):({...request,resources:['changed command']});
  approving.emit('permission.asked','changed-approval-event',request);
  await settleChildren();assert.equal(nativeReplies.length,1,'changed native request must not be approved');
  pendingReads=0;approving.context.client.permission.get=async()=>({...request});
  await writeFile(join(temp,'revoked'),'1');
  approving.emit('permission.asked','revoked-approval-event',request);
  await settleChildren();assert.equal(nativeReplies.length,1,'fresh revocation prevents native reply');
  await rm(join(temp,'revoked'));
  disposeApproval();
  // Full form dispatch through an actual bounded helper subprocess. A native
  // HTTP success only records delivery; the originating tool result proves values.
  const interactionDecider=join(temp,'interaction-decider'), piGrant=join(temp,'interaction-policy-v1.json');
  const receiptsPath=join(temp,'receipts.jsonl');
  await writeFile(interactionDecider, `#!${process.execPath}\nconst fs=require('node:fs');const chunks=[];process.stdin.on('data',x=>chunks.push(x));process.stdin.on('end',()=>{const b=Buffer.concat(chunks);if(process.argv.includes('pi-gate')){process.stdout.write(JSON.stringify({gate_enabled:fs.existsSync(${JSON.stringify(piGrant)})}));return;}if(process.argv.includes('receipt')){fs.appendFileSync(${JSON.stringify(receiptsPath)},b.subarray(4).toString()+'\\n');return;}if(process.argv.includes('authorize')){const pi=JSON.parse(b.subarray(4)).request_id==='pi-request-local';process.stdout.write(JSON.stringify({allowed:!pi||fs.existsSync(${JSON.stringify(piGrant)})}));return;}const p=JSON.parse(b);process.stdout.write(JSON.stringify({request_id:p.event==='tool_gate'?'pi-request-local':'request-local',digest:'digest',owner_token:'owner',request_version:p.pending_permissions&&p.event_id!=='batch-legacy-helper'?2:undefined,expires_at:Math.floor(Date.now()/1000)+60,action:p.event==='tool_gate'?(p.tool_input.command==='release'?'release':'allow_once'):p.event==='permission.asked'?(p.event_id==='fallback-allow_once'?'allow_once':p.event_id==='fallback-release'?'release':'deny'):'answer',response_json:JSON.stringify({answers:{q0:'custom text',q1:['x','y'],zero:0,flag:false}})}));});`);
  await chmod(interactionDecider,0o700);
  const formPlugin=await load('opencode','1.4.0',interactionDecider),formHost=host();formHost.context.app.version='2.2.5';
  const form={id:'frm_test',sessionID:'root',title:'Question',metadata:{kind:'question',tool:{messageID:'msg',id:'tool'}},fields:[{key:'q0',type:'string',custom:true},{key:'q1',type:'multiselect',options:[{value:'x',label:'X'},{value:'y',label:'Y'}]},{key:'zero',type:'integer'},{key:'flag',type:'boolean'}]};
  formHost.pending.set('root',[form]);const formReplies=[];
  formHost.context.client={server:supportedServer,session:{form:{get:async()=>({...form,state:{status:'pending'}}),reply:async input=>formReplies.push(input),cancel:async()=>assert.fail('expiry must not cancel native form')}}};
  const stopForm=formPlugin.setup(formHost.context);formHost.emit('form.created','form-event',{form});
  await waitFor(()=>formReplies.length===1,'native Form reply missing');
  assert.deepEqual(formReplies[0],{sessionID:'root',formID:'frm_test',answer:{q0:'custom text',q1:['x','y'],zero:0,flag:false}});
  formHost.emit('form.created','form-event',{form});await settleChildren();assert.equal(formReplies.length,1,'Form request must not replay');
  formHost.emit('form.replied','form-replied',{id:form.id,sessionID:'root'});
  await settleChildren();
  let receipts=(await readFile(receiptsPath,'utf8')).trim().split('\n').map(JSON.parse);
  assert.ok(receipts.some(r=>r.state==='response_written'));
  assert.ok(!receipts.some(r=>r.state==='native_confirmed'),'form event cannot confirm consumption');
  formHost.emit('session.tool.success','tool-success',{sessionID:'root',assistantMessageID:'msg',id:'tool',metadata:{answers:[['custom text'],['x','y'],['0'],['false']]}});
  await settleChildren();
  receipts=(await readFile(receiptsPath,'utf8')).trim().split('\n').map(JSON.parse);
  assert.ok(receipts.some(r=>r.state==='native_confirmed'&&r.evidence==='question_answer_match'),'actual same-tool consumer confirms values');stopForm();
  // Budget fallback ownership: raw overflow belongs to the adapter; normalized
  // overflow belongs to the helper. An arbitrary failed child is never resent.
  const fallbackOutput=join(temp,'fallback-events.jsonl'), fallbackHelper=join(temp,'fallback-helper');
  await writeFile(fallbackHelper, `#!${process.execPath}\nconst fs=require('node:fs');let b='';process.stdin.on('data',x=>b+=x);process.stdin.on('end',()=>{if(process.argv.includes('receipt'))return;if(process.argv.includes('authorize')){process.stdout.write('{"allowed":true}');return;}const p=JSON.parse(b);if(process.argv.includes('notify')){fs.appendFileSync(${JSON.stringify(fallbackOutput)},JSON.stringify(p)+'\\n');return;}if(p.request_id==='frm_failure'){process.exitCode=1;return;}if(p.request_id==='frm_dispatch'){process.stdout.write(JSON.stringify({request_id:'local-dispatch',owner_token:'owner',expires_at:Math.floor(Date.now()/1000)+60,action:'answer',response_json:'{"answers":{}}'}));return;}fs.appendFileSync(${JSON.stringify(fallbackOutput)},JSON.stringify({...p,unavailable_reason:'complete_context_exceeds_limit',helper:true})+'\\n');process.stdout.write('null');});`);
  await chmod(fallbackHelper,0o700);
  const fallbackPlugin=await load('opencode','1.4.0',fallbackHelper);
  for(const mode of ['normalized','raw','failure','dispatch']) {
    const h=host();h.context.app.version='2.2.5';
    const f={id:'frm_'+mode,sessionID:'root',state:{status:'pending'},fields:[{key:'q',type:'string',title:'x'.repeat(mode==='raw'?25000:mode==='normalized'?13000:10)}]};
    h.pending.set('root',[f]);let replies=0,cancels=0;
    h.context.client={server:supportedServer,session:{form:{get:async()=>f,reply:async()=>{replies++;throw Error('lost native ACK');},cancel:async()=>{cancels++;}}}};
    const stop=fallbackPlugin.setup(h.context);h.emit('form.created','fallback-'+mode,{form:f});
    // Let the async native read launch the helper, then await real child closes.
    await new Promise(resolve=>setImmediate(resolve));await settleChildren();
    let notices=[];try{notices=(await readFile(fallbackOutput,'utf8')).trim().split('\n').filter(Boolean).map(JSON.parse).filter(e=>e.request_id===f.id);}catch(e){if(e.code!=='ENOENT')throw e;}
    assert.equal(notices.length,['raw','normalized'].includes(mode)?1:0,mode+' duplicate/lost fallback');
    if(notices.length)assert.ok(notices[0].unavailable_reason);
    assert.equal(replies,mode==='dispatch'?1:0);assert.equal(cancels,0);assert.equal(f.state.status,'pending');stop();
  }
  // Enter through the real plugin subscription with a bounded helper process.
  // This controlled permission service models the two audited reject contracts.
  const source = messageID => ({type:'tool',messageID,id:'tool-'+messageID});
  const cases = [
    {version:'2.2.5',kind:'session'}, {version:'2.3.0',kind:'session'},
    {version:'2.3.1',kind:'message'}, {version:'2.3.2',kind:'message',change:'other'},
    {version:'2.3.2',kind:'unassociated'}, {version:'2.3.2',kind:'message',change:'add'},
    {version:'2.3.2',kind:'message',change:'remove'}, {version:'2.3.2',kind:'message',change:'server'},
    {version:'2.3.2',kind:'message',change:'version'}, {version:'2.3.2',kind:'message',change:'local'},
    {version:'2.3.2',kind:'message',change:'legacy-helper'}, {version:'2.3.2',kind:'message',change:'input'}, {version:'2.3.2',kind:'message',change:'route'}, {version:'2.3.2',kind:'message',change:'immutable'},
    {version:'2.3.2',change:'malformed'}, {version:'3.0.0',kind:'message'}, {version:'2.3.3',kind:'message'},
    {version:'2.3.2-beta.1',kind:'message'}, {version:'2.3.1-rc.1'}, {version:'2.3.1+build.1',kind:'message'},
  ];
  for (const [index,{version,kind,change}] of cases.entries()) {
    const batchHost=host(), replies=[];
    batchHost.context.app.version = version === '2.2.5' ? '2.3.2' : '2.2.5';
    const original={...request};
    if(kind!=='unassociated') original.source=source('one');
    if(change==='malformed') original.source=null;
    const second={...original,id:'second'}, other={...request,id:'different',source:source('two')};
    let pending=[original,second,other,{...second,id:'other-session',sessionID:'other'}];
    let getReads=0,listReads=0,serverPID=1000,currentVersion=version;
    batchHost.pending.set('root',[original]);
    batchHost.context.client={
      server:{info:async()=>({pid:serverPID,version:currentVersion})},
      message:{list:async()=>({data:[]})},
      permission:{
        get:async()=>{
          if(++getReads===2){
            if(change==='server') serverPID++;
            if(change==='version') currentVersion='2.3.0';
            if(change==='route') batchHost.route('other');
            if(change==='input') batchHost.emit('session.inbox.enqueued','new-input',{sessionID:'root'});
            if(change==='local') throw Error('no longer pending');
            if(change==='immutable') return {...original,resources:['changed']};
          }
          return original;
        },
        list:async()=>{
          if(++listReads===2){
            if(change==='add') pending.push({...original,id:'new'});
            if(change==='remove') pending=pending.filter(item=>item.id!=='second');
            if(change==='other') pending.push({...other,id:'other-step-arrival'});
          }
          return pending;
        },
        reply:async decision=>{
          replies.push(decision);
          pending=pending.filter(item=>item.sessionID!==original.sessionID ||
            (kind !== 'session' && item.source?.messageID!==original.source?.messageID));
        },
      },
    };
    const stopBatch=formPlugin.setup(batchHost.context);
    batchHost.emit('permission.asked','batch-'+(change==='legacy-helper'?change:index),original);
    const succeeds=Boolean(kind && (!change || change==='other'));
    await waitFor(async()=> {
      await settleChildren();
      return getReads>=2;
    },'batch decision did not reach final verification '+index);
    await settleChildren();
    assert.equal(replies.length,succeeds?1:0,JSON.stringify({version,kind,change}));
    if(succeeds){
      assert.equal(listReads,2);
      assert.deepEqual(replies[0],{sessionID:'root',requestID:original.id,decision:'reject'});
      const retained=['other-session'];
      if(kind!=='session') retained.push('different');
      if(change==='other') retained.push('other-step-arrival');
      assert.deepEqual(pending.map(item=>item.id).sort(),retained.sort());
    }
    stopBatch();
  }
  for (const serverVersion of ['1.9.0',undefined]) {
    const h=host(), replies=[];
    h.pending.set('root',[request]);
    h.context.client={server:{info:async()=>({pid:1000,version:serverVersion})},
      permission:{get:async()=>request,reply:async d=>replies.push(d)}};
    const stop=formPlugin.setup(h.context);
    h.emit('permission.asked','fallback-allow_once',request);
    await settleChildren();
    assert.deepEqual(replies,[]);
    stop();
  }
  for (const action of ['allow_once','release']) {
    const h=host(), replies=[];
    h.context.app.version='2.3.2';
    const malformed={...request,source:null};
    h.pending.set('root',[malformed]);
    h.context.client={server:supportedServer,permission:{get:async()=>malformed,reply:async value=>replies.push(value)}};
    const stop=formPlugin.setup(h.context);
    h.emit('permission.asked','fallback-'+action,malformed);
    await settleChildren();
    assert.deepEqual(replies,action==='allow_once'?[{sessionID:'root',requestID:request.id,decision:'once'}]:[]);
    stop();
  }
  // A failed host registration cannot be retried with the server proof removed.
  const rejectedRegistrationLog=join(temp,'rejectedRegistration.jsonl');
  await writeFile(rejectedRegistrationHelper,`#!${process.execPath}
const fs=require('node:fs'),chunks=[];
process.stdin.on('data',chunk=>chunks.push(chunk));
process.stdin.on('end',()=>{
  const args=process.argv.slice(2), bytes=Buffer.concat(chunks);
  const body=JSON.parse(args.includes('--stdin-frame') ? bytes.subarray(4) : bytes);
  fs.appendFileSync(${JSON.stringify(rejectedRegistrationLog)},JSON.stringify({args,body})+'\\n');
  if(args[1]==='host' && 'server_version' in body) {process.exitCode=1;return;}
  if(args[1]==='wait' && args[0]==='interaction') {
    process.stdout.write(JSON.stringify({action:'deny',request_version:2,request_id:'untrusted',owner_token:'unused',expires_at:Math.floor(Date.now()/1000)+60}));
  } else {process.stdout.write('{}');}
});
`);
  await chmod(rejectedRegistrationHelper,0o700);
  const rejectedRegistrationPlugin=await load('opencode','2.3.2',rejectedRegistrationHelper);
  const rejectedRegistrationHost=host();
  rejectedRegistrationHost.context.app.version='2.3.2';
  rejectedRegistrationHost.pending.set('root',[request]);
  rejectedRegistrationHost.context.client={
    server:{info:async()=>({pid:1000,version:'2.3.2'})},message:{list:async()=>({data:[]})},
    permission:{get:async()=>request, list:async()=>[request], reply:()=>assert.fail('missing registration cannot enable deny')},
  };
  const stopRejectedRegistration=rejectedRegistrationPlugin.setup(rejectedRegistrationHost.context);
  rejectedRegistrationHost.emit('permission.asked','rejectedRegistration-approval',request);
  await waitFor(async()=>{
    await settleChildren();
    try {return (await readFile(rejectedRegistrationLog,'utf8')).includes('"receipt"');} catch {return false;}
  },'missing rejectedRegistration cancellation');
  const rejectedRegistrationCalls=(await readFile(rejectedRegistrationLog,'utf8')).trim().split('\n').map(JSON.parse);
  const rejectedRegistrationRegistrations=rejectedRegistrationCalls.filter(c=>c.args[1]==='host' && c.body.session_id==='root').map(c=>c.body);
  assert.equal(rejectedRegistrationRegistrations.length,1);
  assert.equal(rejectedRegistrationRegistrations[0].server_version,'2.3.2');
  const rejectedRegistrationWait=rejectedRegistrationCalls.find(c=>c.args[0]==='interaction' && c.args[1]==='wait').body;
  assert.equal(rejectedRegistrationWait.native_storage,undefined);
  assert.equal(Object.hasOwn(rejectedRegistrationWait,'pending_permissions'),false);
  assert.equal(rejectedRegistrationCalls.some(c=>c.args[1]==='authorize'),false);
  stopRejectedRegistration();
  // Pi's default is genuinely off. Once explicitly enabled, the captured
  // tool callback returns undefined to continue all later extension gates.
  const gateCallbacks=new Map(),gateAdapter=await load('pi','1.5.1',interactionDecider);
  gateAdapter({on:(name,fn)=>gateCallbacks.set(name,fn)});
  let localConfirmations=0;let sid='pi-gate';const signal=new AbortController();
  const gateCtx={mode:'tui',cwd:'/fixture',signal:signal.signal,sessionManager:{getSessionId:()=>sid},ui:{notify(){},confirm:async()=>{localConfirmations++;return true;}}};
  gateCallbacks.get('session_start')({},gateCtx);gateCallbacks.get('agent_start')({},gateCtx);
  assert.equal(await gateCallbacks.get('tool_call')({toolCallId:'parent/child',toolName:'bash',input:{command:'echo fixture'}},gateCtx),undefined);
  await writeFile(join(temp,'remote-access-v1.json'),'{}',{mode:0o600});
  const gateBaseline = gateQueries;
  let copies = 0;
  const ordinary = {toolCallId:'ordinary',toolName:'bash',input:{toJSON(){ copies++; return {command:'fixture'}; }}};
  for (let i=0;i<4;i++) assert.equal(await gateCallbacks.get('tool_call')(ordinary,gateCtx),undefined);
  assert.equal(gateQueries-gateBaseline,1,'four calls with the same disabled grant need one probe');
  assert.equal(copies,1,'only the first disabled call takes an input snapshot');
  await writeFile(piGrant,'enabled',{mode:0o600});
  assert.equal(await gateCallbacks.get('tool_call')({toolCallId:'parent/child',toolName:'bash',input:{command:'echo fixture'}},gateCtx),undefined);
  assert.equal(await gateCallbacks.get('tool_call')({toolCallId:'parent/release',toolName:'bash',input:{command:'release'}},gateCtx),undefined);
  assert.equal(localConfirmations,1,'explicit release uses only this extension confirmation');
  let opened, answer;
  const confirmationOpened=new Promise(resolve=>opened=resolve);
  gateCtx.ui.confirm=()=>{opened();return new Promise(resolve=>answer=resolve);};
  const pendingRelease=gateCallbacks.get('tool_call')({toolCallId:'parent/revoked',toolName:'bash',input:{command:'release'}},gateCtx);
  await confirmationOpened;
  await rm(piGrant);
  answer(true);
  assert.equal((await pendingRelease).block,true,'revocation while local confirmation is open blocks this invocation');
  await writeFile(piGrant,'enabled',{mode:0o600});
  const oldCallbacks=new Map(),oldAdapter=await load('pi','1.5.0',interactionDecider);
  oldAdapter({on:(name,f)=>oldCallbacks.set(name,f)});
  const oldResult=await oldCallbacks.get('tool_call')(ordinary,gateCtx);
  assert.equal(oldResult.block,true,'an enabled gate on an unsupported host blocks the tool');
  assert.match(oldResult.reason,/requires Pi/);
  const blocked=gateCallbacks.get('tool_call')({toolCallId:'parent/next',toolName:'bash',input:{command:'echo fixture'}},gateCtx);
  gateCallbacks.get('session_shutdown')({},gateCtx);
  assert.equal((await blocked).block,true,'shutdown settles gate immediately without awaiting child close');
  await rm(piGrant);
  // Summary candidates belong to the current root/run/step, never a session's last message.
  const summaryHost=host(), stopSummary=plugin.setup(summaryHost.context);
  const put=(id,content,type='assistant')=>summaryHost.messages.set(JSON.stringify(['root',id]),{id,type,content});
  const oc=(type,id,sessionID='root')=>summaryHost.emit(type,'summary-'+type+'-'+id,{sessionID,assistantMessageID:id});
  const finish=async id=>{oc('session.execution.succeeded',id);return (await allEvents()).find(e=>e.event_id==='summary-session.execution.succeeded-'+id);};
  put('old',[{type:'text',text:'Previous round must stay private'}]);
  oc('session.execution.started','one');
  put('answer',[{type:'reasoning',text:'reasoning must stay private'},{type:'text',text:'\u001b[31m已修复本轮问题。\u001b[0m\n\nSecond paragraph'}]);
  oc('session.step.started','answer');oc('session.step.ended','answer');
  for(const owner of ['child','other','global','unknown','orphan'])oc('session.step.ended','old',owner);
  const first = await finish('one');
  assert.equal(first.summary,'已修复本轮问题。');
  assert.equal(Buffer.from(first.completion_body_base64,'base64').toString(),summaryHost.messages.get(JSON.stringify(['root','answer'])).content[1].text);
  assert.deepEqual(summaryHost.messageReads,[['root','answer']],'only precise current root message read');
  oc('session.execution.started','two');oc('session.step.ended','old');
  assert.equal((await finish('two')).summary,undefined,'late prior step cannot populate a new run');
  oc('session.execution.started','three');oc('session.step.started','answer');oc('session.step.ended','answer');
  oc('session.step.started','missing');oc('session.step.ended','missing');
  assert.equal((await finish('three')).summary,undefined,'missing latest message clears candidate');
  oc('session.execution.started','four');oc('session.step.started','answer');oc('session.step.ended','answer');
  summaryHost.emit('session.tool.input.started','summary-tool',{sessionID:'root',id:'t',name:'bash'});
  assert.equal((await finish('four')).summary,undefined,'continued tool work clears prior response');
  oc('session.execution.started','five');oc('session.step.started','answer');oc('session.step.ended','answer');
  summaryHost.route('other');summaryHost.route('root');
  assert.equal((await finish('five')).summary,undefined,'route round trip clears candidate');
  for(const [id,parts] of [['reasoning',[{type:'reasoning',text:'private'}]],['tool',[{type:'tool',output:'private'}]],['image',[{type:'image',data:'private'}]],['code',[{type:'text',text:'```js\nsecret()\n```'}]],['json',[{type:'text',text:'{\n"private":true\n}'}]],['thought',[{type:'text',text:'<think>\nprivate internal reasoning\n</think>'}]]]) {
    oc('session.execution.started',id);put(id,parts);oc('session.step.started',id);oc('session.step.ended',id);
    assert.equal((await finish(id)).summary,undefined,id+' only is not prose');
  }
  oc('session.execution.started','bounded');put('bounded',[{type:'text',text:'👩‍💻'.repeat(200)}]);oc('session.step.started','bounded');oc('session.step.ended','bounded');
  const bounded=(await finish('bounded')).summary;
  assert.ok([...bounded].length<=120&&Buffer.byteLength(bounded)<=512);assert.ok(bounded.endsWith('👩‍💻'));
  oc('session.execution.started','wrong-id');put('wrong-id',[{type:'text',text:'private'}]);
  summaryHost.messages.get(JSON.stringify(['root','wrong-id'])).id='another-message';
  oc('session.step.started','wrong-id');oc('session.step.ended','wrong-id');
  assert.equal((await finish('wrong-id')).summary,undefined,'cache identity must match requested message');
  oc('session.execution.started','location');oc('session.step.started','answer');oc('session.step.ended','answer');
  summaryHost.sessions.get('root').location={directory:'/moved'};
  // The old candidate is never transported to another location.
  assert.equal((await finish('location')).summary,undefined,'location drift clears candidate');
  stopSummary();
  const summaryCallbacks=new Map();extension({on:(name,f)=>summaryCallbacks.set(name,f)});
  let piSession='pi-summary';const summaryContext={mode:'tui',sessionManager:{getSessionId:()=>piSession},ui:{notify:()=>{}}};
  const pe=(name,event={})=>summaryCallbacks.get(name)?.(event,summaryContext);
  const pm=(content,stopReason='stop')=>{const message={role:'assistant',content,stopReason};pe('message_start',{message});pe('message_end',{message});};
  const pf=async()=>{pe('agent_settled',{aborted:false});return (await allEvents()).filter(e=>e.session_id===piSession&&e.event==='agent_settled').at(-1);};
  pe('session_start');pe('agent_start');pm([{type:'thinking',thinking:'private'},{type:'text',text:'Pi current reply'}]);
  pe('agent_end');pe('turn_end');assert.equal((await allEvents()).some(e=>e.session_id===piSession&&e.event==='agent_settled'),false);
  const piReply=await pf();
  assert.equal(piReply.summary,'Pi current reply');
  assert.equal(Buffer.from(piReply.completion_body_base64,'base64').toString(),'Pi current reply');
  pe('agent_start');
  const oldMessage={role:'assistant',timestamp:4321,content:[{type:'text',text:'old round'}]};
  pe('message_start',{message:oldMessage});pe('agent_start');pe('message_end',{message:oldMessage});
  assert.equal((await pf()).completion_body_base64,undefined,'late message_end cannot capture a previous round');
  pe('agent_start');pm([{type:'text',text:'中\n'},{type:'tool',text:'secret'},{type:'text',text:'  🐱'}]);
  assert.equal(Buffer.from((await pf()).completion_body_base64,'base64').toString(),'中\n  🐱');
  pe('agent_start');pm([{type:'text',text:'partial'}],'length');
  const partialReply=await pf();assert.equal(partialReply.summary,'partial');assert.equal(partialReply.completion_body_base64,undefined);
  pe('agent_start');pm([{type:'text',text:'x'.repeat(512*1024+1)}]);
  const oversized=await pf();assert.equal(oversized.completion_body_too_large,true);assert.equal(oversized.completion_body_base64,undefined);
  pe('agent_start');assert.equal((await pf()).summary,undefined,'new round has no old summary');
  pe('agent_start');pm([{type:'text',text:'stale'}]);pe('tool_execution_start',{toolCallId:'continue',toolName:'read'});
  assert.equal((await pf()).summary,undefined,'tool continuation clears Pi summary');
  pe('agent_start');pm([{type:'text',text:'stale'}]);pe('message_start',{message:{role:'assistant'}});pm([{type:'thinking',thinking:'private'}]);
  assert.equal((await pf()).summary,undefined,'latest nontext assistant clears candidate');
  pe('agent_start');pm([{type:'text',text:'stale'}]);pe('session_start');pe('agent_start');
  assert.equal((await pf()).summary,undefined,'session epoch resets summary');
  pe('agent_start');pm([{type:'text',text:'interrupted text'}]);pe('agent_settled',{aborted:true});
  const interrupted=(await allEvents()).filter(e=>e.session_id===piSession&&e.event==='agent_settled').at(-1);
  assert.equal(interrupted.aborted,true);assert.equal(interrupted.summary,undefined,'aborted does not imply completed response');
  pe('session_shutdown');
  {
    const ompAdapter = await load('omp'), ompHandlers = new Map();
    const omp = {pi:{VERSION:'19.8.14'},on:(name,handler)=>ompHandlers.set(name,handler)};
    (await load('pi'))(omp);
    assert.equal(ompHandlers.size,0,'Pi must ignore OMP compatibility imports in shared roots');
    ompAdapter({on:()=>assert.fail('OMP must ignore a Pi host')});
    ompAdapter(omp);
    assert.deepEqual([...ompHandlers.keys()], ['agent_end']);
    const ompEnd = ompHandlers.get('agent_end');
    const ompContext = {mode:'tui',agent:{kind:'main'},hasPendingMessages:()=>false,
      sessionManager:{getSessionId:()=> 'omp-session',getLeafId:()=> 'leaf'}};
    const answer = {role:'assistant',stopReason:'stop',content:[{type:'text',text:'private answer'}]};
    const done = {messages:[{role:'user',content:'private prompt'},answer]};
    const beforeOMP = (await allEvents()).length;
    for (const extra of [{mode:'rpc'},{mode:'print'},{mode:'json'},{agent:{kind:'sub'}},{hasPendingMessages:()=>true}]) {
      ompEnd(done,{...ompContext,...extra});
    }
    for (const extra of [{willContinue:true},{awaitingAsyncWork:true},{messages:[]}]) {
      ompEnd({...done,...extra},ompContext);
    }
    for (const change of [{stopReason:'aborted'},{stopReason:'error'},{content:[{type:'toolCall'}]},{role:'toolResult'}]) {
      ompEnd({messages:[answer,{...answer,...change}]},ompContext);
    }
    assert.equal((await allEvents()).length,beforeOMP,'ignore subagents, continuations and incomplete runs');
    ompEnd(done,ompContext);
    assert.deepEqual((await allEvents()).slice(beforeOMP), [{event:'agent_end',session_id:'omp-session',
      leaf_id:'leaf',runtime_version:'19.8.14',host_token:'__MOBTERM_HOST_TOKEN__'}]);
  }
  console.log('PASS native adapter contracts: OMP main TUI completion, ownership, pending, lifecycle, reload, identity, Pi settled/mode, bridge metadata');
} finally {
  for (const child of children) child.kill('SIGKILL');
  await settleChildren();
  delete globalThis.__mobtermFixture;
  await rm(temp,{recursive:true,force:true});
}
