// Exercise the shipped modules against controlled in-process native host APIs.
// Actual official host loading is checked separately by test-native-adapters-host.py.
import assert from "node:assert/strict";
import {readFile} from "node:fs/promises";
import {EventEmitter} from "node:events";
import {PassThrough, Writable} from "node:stream";

const asset = name => readFile(new URL("../adapters/" + name, import.meta.url), "utf8");
const minimum = (await asset("shared/minimum.js")).replace("__MOBTERM_MINIMUMS_JSON__", await asset("minimums.json"));
const reply = await asset("shared/reply.js");
const turn = () => new Promise(resolve => setImmediate(resolve));
const answer = {v:1, source_id:"source-original", decision_id:"decision-original", owner_token:"owner-private",
  text:"  中文\n🧪 \" \\ $(echo x) /cmd {{template}}\n"};
function cli() {
  const calls = [], receipts = [], waiters = [];
  let beforeAuthorize = () => {};
  function spawn(_exe,args) {
    const child = new EventEmitter();
    child.stdout = new PassThrough();
    child.kill = () => { child.emit("close", 1); return true; };
    const finish = value => { if (value !== undefined) child.stdout.write(JSON.stringify(value));child.emit("close",0); };
    child.stdin = new Writable({write(bytes,_enc,done) {
      const framed = args.includes("--stdin-frame");
      if (framed) {assert.equal(bytes.readUInt32BE(),bytes.length - 4);bytes=bytes.subarray(4);}
      const input = JSON.parse(bytes);
      calls.push({args,input});
      if (args[0] !== "reply") queueMicrotask(() => finish());
      else if (args[1] === "host") queueMicrotask(() => finish({}));
      else if (args[1] === "wait") waiters.push({input,answer:(decision=answer)=>finish(decision)});
      else if (args[1] === "authorize") queueMicrotask(() => {beforeAuthorize();finish({v:1,allowed:true});});
      else if (args[1] === "receipt") {receipts.push(input);queueMicrotask(() => finish({ok:true}));}
      done();
    }});
    return child;
  }
  return {spawn,calls,receipts,waiters,setBeforeAuthorize:f=>{beforeAuthorize=f;}};
}

async function adapter(file, dependencies) {
  globalThis.__replyFixture = dependencies;
  let code = (await asset(file)).replace("__MOBTERM_MINIMUM_JS__",()=>minimum).replace("__MOBTERM_REPLY_JS__",()=>reply)
    .replaceAll("__MOBTERM_CLI_JSON__", JSON.stringify("/fixture/mobterm-cli")).replaceAll("__MOBTERM_STORE_JSON__",JSON.stringify("/fixture/store"))
    .replace('import { spawn } from "node:child_process";', 'const {spawn}=globalThis.__replyFixture;')
    .replace('import { VERSION } from "@earendil-works/pi-coding-agent";', 'const {VERSION}=globalThis.__replyFixture;')
    .replace('import { Plugin } from "@opencode/plugin/tui";','const Plugin={define:value=>value};')
    .replace('import { createEffect, createRoot } from "solid-js";','const createEffect=f=>f(), createRoot=f=>f(()=>{});');
  return import("data:text/javascript;base64," + Buffer.from(code).toString("base64") + "#" + Math.random());
}

async function claudeFixture(change) {
  const hooks = new Map(), receipts = [], sent = [], waiters = [];
  const host = {session:"S", prompt:"P", surfaces:["terminal"]};
  const mod = await adapter("claude/register.js", {});
  mod.register((name, f) => hooks.set(name, f));
  const $ = {
    clock:{now:async () => Date.now(), every:() => ({cancel(){}})},
    session:{id:async () => host.session, info:async () => ({promptId:host.prompt, ...host.info}),
      version:async () => ({version:host.version ?? "2.1.328"}), surfaces:async () => host.surfaces},
    process:{
      hookEnv:async () => ({CLAUDE_CODE_SESSION_ID:host.envSession ?? host.session}),
      spawn(req) {
        // Allow a buffered decision to arrive even after cancellation.
        const data = Promise.withResolvers();
        const stream = (async function*(){
          yield {stream:"stdout", text:JSON.stringify(await data.promise)};
        })();
        stream.result = Promise.resolve({code:0});
        waiters.push({request:JSON.parse(req.input), answer:(decision=answer) => data.resolve(decision)});
        return stream;
      },
      async run(cmd, init) {
        const buf = Buffer.from(init.stdin);
        assert.equal(buf.readUInt32BE(), buf.length - 4);
        const tuple = JSON.parse(buf.subarray(4));
        if (cmd[2] === "receipt") receipts.push(tuple);
        if (cmd[2] === "authorize") await host.authorize?.(tuple);
        return {exitCode:0, stdout:'{"allowed":true}'};
      }
    },
    prompt:{submit:async arg => {
      sent.push(arg);
      host.submittedAt = [host.session, host.prompt];
      return change === "drop" ? {drop:"stopped"} : {text:arg.text};
    }}
  };
  const emit = (name, data={}) => hooks.get(name)($, data, x => x);
  const complete = () => emit("turn.complete", {turnId:host.prompt, reason:"answer", isAborted:false});
  const rootTurn = async () => {
    await emit("prompt.submit");
    await emit("turn.start", {turnId:host.prompt});
    await complete();
  };
  return {emit, waiters, receipts, sent, host, rootTurn, complete};
}

async function testClaudeConversationChange() {
  for (const phase of ["wait", "authorize"]) {
    for (const afterNewTurn of [false, true]) {
      const {emit, waiters, receipts, sent, host, rootTurn, complete} = await claudeFixture();
      await emit("session.start", {surface:"terminal", isInteractive:true});
      await rootTurn();
      assert.equal(waiters.length, 1);
      let finishOld = waiters[0].answer;
      if (phase === "authorize") {
        const entered = Promise.withResolvers(), release = Promise.withResolvers();
        host.authorize = () => { entered.resolve(); return release.promise; };
        waiters[0].answer();
        await entered.promise;
        finishOld = release.resolve;
      }
      await emit("session.end", {reason:"clear", sessionId:host.session});
      if (!afterNewTurn) { finishOld(); await turn(); }
      host.session = "S2";
      host.prompt = "P2";
      await rootTurn();
      await complete();
      assert.equal(waiters.length, 2, "new conversation gets exactly one waiter after clear");
      const fresh = waiters[1];
      assert.notEqual(fresh.request.instance_id, waiters[0].request.instance_id);
      assert.deepEqual([fresh.request.session_id, fresh.request.event_id], ["S2","P2"]);
      if (afterNewTurn) { finishOld(); await turn(); }
      assert.equal(sent.length, 0);
      assert.deepEqual(receipts, [{v:1, source_id:answer.source_id, decision_id:answer.decision_id,
        owner_token:answer.owner_token, state:"not_dispatched"}]);
      fresh.answer({...answer, source_id:"fresh-source", decision_id:"fresh-decision", owner_token:"fresh-owner"});
      await turn();
      assert.deepEqual(sent, [{text:answer.text, asUser:true}]);
      assert.deepEqual(host.submittedAt, ["S2","P2"]);
      assert.deepEqual(receipts.at(-1), {v:1, source_id:"fresh-source", decision_id:"fresh-decision",
        owner_token:"fresh-owner", state:"native_accepted"});
    }
  }
  for (const scenario of ["clear", "resume", "ended-session", "env-mismatch", "no-terminal",
      "noninteractive", "exit", "unknown-end", "child"]) {
    const {emit, waiters, host, rootTurn, complete} = await claudeFixture();
    await emit("session.start", {surface:"terminal", isInteractive:scenario !== "noninteractive"});
    const reason = {resume:"resume", exit:"prompt_input_exit", "unknown-end":"other"}[scenario] ?? "clear";
    await emit("session.end", {reason, sessionId:host.session});
    host.session = scenario === "ended-session" ? "S" : "S2";
    host.prompt = "P2";
    if (scenario === "env-mismatch") host.envSession = "S";
    if (scenario === "no-terminal") host.surfaces = [];
    if (scenario === "child") {
      await emit("turn.start", {turnId:"P2", agentId:"child"});
      await complete();
    } else {
      await rootTurn();
    }
    assert.equal(waiters.length, ["clear", "resume"].includes(scenario) ? 1 : 0, scenario);
  }
}

async function testPiInputBeforeSettlement() {
  const fixture = cli(), handlers = new Map(), submitted = [];
  const plugin = await adapter("pi/mobterm-jumpto.ts", {spawn:fixture.spawn, VERSION:"1.5.2"});
  const state = {mode:"tui", sessionManager:{getSessionId:() => "S"}, isIdle:() => true, hasPendingMessages:() => false};
  plugin.default({on:(name,f) => handlers.set(name,f), sendUserMessage:(...args) => submitted.push(args)});
  const emit = (name,data={}) => handlers.get(name)(data,state);
  emit("session_start");
  emit("agent_start");
  const entered = Promise.withResolvers(), release = Promise.withResolvers();
  // Pi awaits input handlers in registration order before it starts the next run.
  const preflight = (async () => {
    await emit("input");
    entered.resolve();
    await release.promise;
    emit("agent_start");
  })();
  await entered.promise;
  emit("agent_settled",{aborted:false});
  emit("agent_settled",{aborted:false});
  await turn();
  const completions = () => fixture.calls.filter(call => call.input.event === "agent_settled");
  assert.equal(completions().length, 1);
  assert.equal(fixture.waiters.length, 0, "observed input invalidates the round before a waiter exists");
  assert.ok(!fixture.calls.some(call => call.args[1] === "authorize"));
  assert.equal(submitted.length, 0);
  release.resolve();
  await preflight;
  emit("agent_settled",{aborted:false});
  await turn();
  assert.equal(completions().length, 2);
  assert.equal(fixture.waiters.length, 1);
  const fresh = fixture.waiters[0].input;
  assert.equal(fresh.run_id, completions()[1].input.run_id);
  assert.notEqual(fresh.run_id, completions()[0].input.run_id);
  assert.equal(fresh.instance_id, completions()[0].input.instance_id);
  fixture.waiters[0].answer();
  await turn();
  assert.deepEqual(submitted, [[answer.text,{expandPromptTemplates:false}]]);
  assert.equal(fixture.receipts[0].state, "delivery_unknown");
  emit("session_shutdown");
}

async function testOpenCodeServerChanges() {
  const fixture = cli(), handlers = new Map(), submissions = [];
  const plugin = await adapter("opencode/tui.js", {spawn:fixture.spawn});
  const location = {directory:"/fixture"}, session = {id:"S",location};
  const permission = {id:"P",sessionID:"S",action:"read",resources:["fixture"]};
  let active = {pid:101,version:"2.0.6"}, timeout = true, hold, probes = 0, sequence = 0, pending = [];
  const client = {
    server:{info:async () => {
      probes++;
      if (hold) await hold;
      if (timeout) throw Error("server.info timeout");
      return active;
    }},
    message:{list:async()=>({data:[]})},
    permission:{get:async()=>permission,list:async()=>pending},
    session:{get:async()=>session,active:async()=>({}),inbox:{list:async()=>[]},form:{list:async()=>[]},
      prompt:async input => {submissions.push(input); return {...input,type:"user",payload:{text:input.text}};}},
  };
  const mem = {instance:"fixture", seen:[]};
  const context = {
    app:{version:"2.3.2",channel:"latest"}, client,
    storage:{memory:()=>[mem,mutate=>mutate(mem)]},
    ui:{router:{current:()=>({type:"session",sessionID:"S"})},toast:{show:()=>{}}},
    data:{on:(name,callback)=>{handlers.set(name,callback);return ()=>handlers.delete(name);},session:{
      get:()=>session,root:id=>id,family:id=>[id],permission:{list:()=>pending},form:{list:()=>[]}}},
  };
  const stop = plugin.default.setup(context);
  const emit = (type, data={}) => {
    sequence++;
    handlers.get(type)({type,id:"evt_"+sequence,durable:{aggregateID:"S",version:1,seq:sequence},location,data:{sessionID:"S",...data}});
  };
  const recorded = (command, operation) => fixture.calls.filter(call=>call.args[0]===command && (!operation || call.args[1]===operation));
  const duties = () => [recorded("notify").length, recorded("interaction","wait").length, fixture.waiters.length];
  try {
    await turn();
    assert.equal(probes,1,"one failed initial read, no retry until an operation arrives");
    assert.deepEqual(duties(),[0,0,0]);

    timeout = false;
    let release;
    hold = new Promise(resolve => {release=resolve;});
    emit("session.execution.started");
    for(let i=0;i<40;i++)emit("session.step.started",{assistantMessageID:"msg_"+i});
    emit("session.execution.succeeded");
    await turn();
    assert.equal(probes,2,"pending host read is shared across concurrent events");
    assert.deepEqual(duties(),[0,0,0]);
    hold=undefined;release();await turn();
    assert.deepEqual(duties(),[2,0,1],"the same route recovers once, keeping completion under pressure");
    assert.ok(recorded("notify").every(({input})=>input.server_version==="2.0.6"));
    assert.equal(fixture.waiters[0].input.server_version,"2.0.6");

    fixture.setBeforeAuthorize(()=>{active={pid:102,version:"2.0.5"};});
    fixture.waiters[0].answer();await turn();
    assert.equal(submissions.length,0,"replacement while authorizing cannot receive the former reply");
    assert.deepEqual(fixture.receipts.map(r=>r.state),["not_dispatched"]);
    pending=[permission];
    emit("permission.asked",permission);emit("session.execution.started");emit("session.execution.succeeded");
    await turn();
    assert.deepEqual(duties(),[2,0,1],"old server evidence cannot authorize work on a lower server");
    assert.deepEqual(recorded("reply","host").filter(({input})=>input.session_id).map(({input})=>input.server_pid),[101,102]);

    active={pid:103,version:"2.3.2"};
    emit("permission.asked",permission);await turn();
    assert.deepEqual(duties(),[2,1,1],"the next real request on the supported replacement is taken once");
    assert.equal(recorded("interaction","wait")[0].input.server_version,"2.3.2");
    pending=[];emit("permission.replied",{requestID:"P"});await turn();
    emit("session.execution.started");emit("session.execution.succeeded");await turn();
    assert.deepEqual(duties(),[5,1,2]);
    assert.equal(fixture.waiters[1].input.server_version,"2.3.2");
    assert.deepEqual(recorded("reply","host").filter(({input})=>input.session_id).map(({input})=>input.server_pid),[101,102,103]);
    fixture.setBeforeAuthorize(()=>{});
    fixture.waiters[1].answer();await turn();
    assert.equal(submissions.length,1);
    timeout=true;emit("session.inbox.delivered",{inboxID:submissions[0].id});await turn();
    assert.equal(fixture.receipts.at(-1).state,"native_accepted");
    timeout=false;emit("session.status",{status:{type:"idle"}});await turn();
    assert.equal(fixture.receipts.at(-1).state,"native_consumed","a transient timeout preserves original receipt proof");
    assert.equal(submissions.length,1,"receipt recovery never repeats the native send");
    assert.equal(recorded("reply","host").filter(({input})=>input.session_id).length,3,"a missed probe does not re-register the same host");

    emit("session.execution.started");emit("session.execution.succeeded");await turn();
    const oldWaiter = fixture.waiters.at(-1);
    let finishOldRead;
    hold = new Promise(resolve=>{finishOldRead=resolve;});
    emit("session.status",{status:{type:"idle"}});await turn();
    context.client={...client,server:{info:async()=>({pid:104,version:"2.0.6"})}};
    emit("session.execution.started");emit("session.execution.succeeded");await turn();
    const newWaiter = fixture.waiters.at(-1);
    assert.notEqual(newWaiter,oldWaiter,"a new native connection takes a new source");
    assert.equal(newWaiter.input.server_version,"2.0.6");
    oldWaiter.answer();hold=undefined;finishOldRead();await turn();
    assert.equal(submissions.length,1,"late work from the old connection cannot mutate the replacement");
    assert.deepEqual(recorded("reply","host").filter(({input})=>input.session_id).map(({input})=>input.server_pid),[101,102,103,104]);
  } finally { stop(); }
}

async function testOpenCodeSparseRequestCaches() {
  for (const change of ["idle","permission","child-form","unavailable","malformed","new-input","missing-root","late-permission","late-change","late-failure"]) {
    const fixture = cli(), handlers = new Map(), submissions = [], reads = [];
    const plugin = await adapter("opencode/tui.js", {spawn:fixture.spawn});
    const location = {directory:"/fixture"}, session = {id:"S",location};
    const memory = {instance:"fixture",seen:[]}, gate = Promise.withResolvers();
    let pending = change === "permission", unavailable = change === "unavailable", sequence = 0;
    const list = kind => async ({sessionID}, {signal}) => {
      assert.ok(signal instanceof AbortSignal);
      reads.push([kind,sessionID]);
      if (change === "new-input") await gate.promise;
      if (unavailable) throw Error("unavailable");
      if (change === "malformed") return {};
      if (kind === "form" && sessionID === "child" && change === "child-form") return [{id:"F"}];
      if (kind === "permission" && sessionID === "S" && pending) return [{id:"P"}];
      return [];
    };
    const client = {
      server:{info:async()=>({pid:101,version:"2.6.6"})},
      permission:{list:list("permission")},
      session:{get:async()=>session,active:async()=>({}),inbox:{list:async()=>[]},form:{list:list("form")},
        prompt:async input => { submissions.push(input); return {...input,type:"user",payload:{text:input.text}}; }},
    };
    const family = change === "missing-root" ? ["child"] : ["S","child"];
    const stop = plugin.default.setup({
      app:{version:"2.6.6",channel:"latest"}, client, storage:{memory:()=>[memory,mutate=>mutate(memory)]},
      ui:{router:{current:()=>({type:"session",sessionID:"S"})},toast:{show:()=>{}}},
      data:{on:(name,callback)=>{handlers.set(name,callback);return ()=>handlers.delete(name);},session:{
        get:id=>id==="S"?session:{id,location,parentID:"S"}, root:()=>"S",family:()=>family,
        permission:{list:()=>undefined},form:{list:id=>id==="global"?[]:undefined}}},
    });
    const emit = type => handlers.get(type)({type,id:"evt_"+(++sequence),
      durable:{aggregateID:"S",version:1,seq:sequence},location,data:{sessionID:"S"}});
    try {
      emit("session.execution.started");emit("session.execution.succeeded");await turn();
      if (change === "missing-root") {
        assert.equal(fixture.waiters.length,0);
        assert.equal(reads.length,0);
        continue;
      }
      assert.deepEqual(reads.slice(0,4),[["form","S"],["permission","S"],["form","child"],["permission","child"]]);
      if (change === "new-input") {
        emit("session.inbox.enqueued");await turn();gate.resolve();await turn();
      }
      if (!["idle","late-permission","late-change","late-failure"].includes(change)) {
        assert.equal(fixture.waiters.length,0,change);
        continue;
      }
      assert.equal(fixture.waiters.length,1);
      fixture.setBeforeAuthorize(()=>{
        if (change === "late-permission") pending = true;
        if (change === "late-change") family.push("new-child");
        if (change === "late-failure") unavailable = true;
      });
      fixture.waiters[0].answer();await turn();
      assert.equal(submissions.length,change==="idle"?1:0,change);
      assert.equal(fixture.receipts[0].state,change==="idle"?"native_accepted":"not_dispatched");
    } finally { stop(); }
  }
}

export async function testNativeReply() {
  await testOpenCodeServerChanges();
  await testOpenCodeSparseRequestCaches();
  const policy = await import("data:text/javascript;base64," + Buffer.from(minimum + "\nexport {minimums, atLeast};").toString("base64"));
  for (const floor of Object.values(policy.minimums)) {
    const stable = floor.join(".");
    const future = [floor[0] + 1, 0, 0].join(".");
    for (const version of [stable, stable + "+build.01", future, future + "-preview.1"])
      assert.equal(policy.atLeast(version, floor), true, version);
    for (const version of ["", "0.0.0", stable + "-rc.1", future + "-rc.01", future + "-bad..id", stable + "\n"])
      assert.equal(policy.atLeast(version, floor), false, version);
  }
  await testPiInputBeforeSettlement();
  await testClaudeConversationChange();
  for (const change of ["unknown-pending","question-before","compact-before","send","limit","busy","switch","tree","question","input","reload","late-authorize","moved-file","new-leaf"]) {
    const fixture = cli(), handlers=new Map(), submitted=[];
    const originalText=answer.text;
    if (change==="limit") answer.text="\u0001".repeat(16*1024);
    const plugin = await adapter("pi/mobterm-jumpto.ts",{spawn:fixture.spawn,VERSION:"1.5.3-rc.1"});
    const state={mode:"tui",sessionManager:{getSessionId:()=>"S"}, isIdle:()=>true,hasPendingMessages:()=>false};
    if (change==="moved-file" || change==="new-leaf") {
      state.sessionManager.getSessionFile=()=>"/fixture/original";
      state.sessionManager.getLeafEntry=()=>({id:"leaf",type:"message",message:{role:"assistant",stopReason:"stop"}});
    }
    plugin.default({on:(name,f)=>handlers.set(name,f),sendUserMessage:(...args)=>submitted.push(args)});
    const emit=(name,data={})=>handlers.get(name)(data,state);
    emit("session_start");emit("agent_start");
    if(change==="question-before")emit("ui_prompt_start",{kind:"custom",reason:"ui_prompt"});
    if(change==="compact-before")emit("session_before_compact");
    if(change==="unknown-pending")state.hasPendingMessages=()=>undefined;
    emit("agent_settled",{aborted:false});
    if(["question-before","compact-before","unknown-pending"].includes(change)){
      await turn();
      assert.ok(fixture.calls.some(call=>call.input.event==="agent_settled"),"existing settled notification survives "+change);
      assert.equal(fixture.waiters.length,0,"no reply during "+change);
      emit("session_shutdown");continue;
    }
    assert.equal(fixture.waiters.length,1);
    emit("agent_settled",{aborted:false});assert.equal(fixture.waiters.length,1);
    if(change==="busy") state.hasPendingMessages=()=>true;
    if(change==="switch")emit("session_before_switch");
    if(change==="tree")emit("session_before_tree");
    if(change==="question")emit("ui_prompt_start",{kind:"custom",reason:"ui_prompt"});
    if(change==="input") emit("input");
    if(change==="moved-file")fixture.setBeforeAuthorize(()=>{state.sessionManager.getSessionFile=()=>"/fixture/moved";});
    if(change==="new-leaf")fixture.setBeforeAuthorize(()=>{state.sessionManager.getLeafEntry=()=>({id:"another",type:"message",message:{role:"assistant",stopReason:"stop"}});});
    if(change==="reload"){ emit("session_shutdown"); emit("session_start"); }
    if(change==="late-authorize") fixture.setBeforeAuthorize(() => {
      emit("input");
      emit("agent_start");
      emit("agent_settled",{aborted:false});
    });
    fixture.waiters[0].answer();await turn();
    assert.deepEqual(submitted,["send","limit"].includes(change)?[[answer.text,{expandPromptTemplates:false}]]:[]);
    if (["send","limit"].includes(change)) assert.equal(fixture.receipts[0].state,"delivery_unknown");
    if (change==="late-authorize") {
      assert.equal(fixture.waiters.length, 2);
      assert.equal(fixture.receipts[0].source_id, answer.source_id);
      assert.equal(fixture.receipts[0].state, "not_dispatched");
      fixture.setBeforeAuthorize(() => {});
      fixture.waiters[1].answer({...answer, source_id:"next-source", decision_id:"next-decision"});
      await turn();
      assert.deepEqual(submitted, [[answer.text,{expandPromptTemplates:false}]]);
      assert.equal(fixture.receipts[1].source_id, "next-source");
      assert.equal(fixture.receipts[1].state, "delivery_unknown");
    }
    emit("session_shutdown"); answer.text=originalText;
  }

  for (const change of ["invalid-active","late-execution","global-before","permission-before","send","permission","new-input","new-execution","dispose","late-route"]) {
    const fixture=cli(),handlers=new Map(),submissions=[];
    const plugin=await adapter("opencode/tui.js",{spawn:fixture.spawn});
    let route="S",pending=[],seq=0;
    const location={directory:"/project",workspaceID:"ws"};
    const session={id:"S",location,time:{}};
    const api={get:async()=>session,active:async()=>change==="invalid-active"?[]:{},inbox:{list:async()=>[]},form:{list:async()=>[]},
      prompt:async r=>{submissions.push(r);return {id:r.id,sessionID:r.sessionID,type:"user",payload:{text:r.text},delivery:r.delivery};}};
    const memory={instance:"old",seen:[]};
    const dispose=plugin.default.setup({app:{version:"3.0.0-beta.1+build",channel:"latest"},storage:{memory:()=>[memory,f=>f(memory)]},
      ui:{router:{current:()=>({type:"session",sessionID:route})},toast:{show:()=>{}}},
      data:{on:(name,f)=>{handlers.set(name,f);return ()=>handlers.delete(name);},session:{get:()=>session,root:id=>id,family:id=>[id],
        permission:{list:()=>pending},form:{list:id=>id==="global" && change==="global-before"?[{id:"G"}]:[]}}},
      client:{server:{info:async()=>({pid:1000,version:"2.3.2"})},session:api,permission:{list:async()=>pending}}});
    const emit=(type,data={},sequence)=>handlers.get(type)?.({type,id:"event-"+(++seq),durable:{aggregateID:"S",version:1,seq:sequence??seq},location,data:{sessionID:"S",...data}});
    if(change==="late-execution"){
      emit("session.execution.started",{},10);
      emit("session.execution.started",{},3);
      emit("session.execution.failed",{},4);
      emit("session.execution.succeeded",{},5);await turn();
      assert.equal(fixture.waiters.length,0,"earlier execution cannot gain a new waiter");
      emit("session.execution.succeeded",{},11);await turn();
      assert.equal(fixture.waiters.length,1,"older events cannot close the newer execution");
      emit("session.execution.started",{},8);
      fixture.waiters[0].answer();await turn();
      assert.equal(submissions.length,1,"replayed start cannot cancel the newer source");
      dispose();continue;
    }
    emit("session.execution.started");
    if(change==="permission-before")pending=[{id:"P",sessionID:"S"}];
    emit("session.execution.succeeded");await turn();
    if(change==="global-before" || change==="permission-before"){
      assert.equal(fixture.waiters.length,0,"no reply during "+change);
      dispose();continue;
    }
    assert.equal(fixture.waiters.length,1);
    if(change==="permission")pending=[{id:"P",sessionID:"S"}];
    if(change==="new-input")emit("session.inbox.enqueued",{inboxID:"I"});
    if(change==="new-execution")emit("session.execution.started");
    if(change==="dispose")dispose();
    if(change==="late-route")fixture.setBeforeAuthorize(()=>{route="other";});
    fixture.waiters[0].answer();await turn();
    assert.equal(submissions.length,change==="send"?1:0,change);
    if(change==="send"){
      assert.deepEqual(submissions[0],{id:"msg_mobterm_source-original",sessionID:"S",text:answer.text,delivery:"queue"});
      assert.equal(fixture.receipts[0].state,"native_accepted");
      emit("session.inbox.delivered",{inboxID:"wrong"});assert.equal(fixture.receipts.length,1);
      emit("session.inbox.delivered",{inboxID:submissions[0].id});await turn();
      assert.deepEqual(fixture.receipts.map(r=>r.state),["native_accepted","native_consumed"]);
      emit("session.execution.started");emit("session.execution.succeeded");await turn();
      fixture.waiters[1].answer({...answer,source_id:"another-source",decision_id:"decisionoriginal"});
      await turn();
      assert.equal(submissions[1].text,submissions[0].text);
      assert.notEqual(submissions[1].id,submissions[0].id,"independent sources never share a native ID");
    }
    dispose();
  }

  for (const [info,accepted] of [
    [{state:{status:"idle"},isWorkspaceRemote:false},true],
    [{state:{status:"waiting",waitingFor:"permission prompt"}},false],
    [{state:{status:"busy"}},false], [{state:{status:"unknown"}},false],
    [{isWorkspaceRemote:true},false], [{transcriptPath:"/different"},false],
  ]) {
    const {emit,waiters,receipts,sent,host,rootTurn} = await claudeFixture();
    host.version = "2.1.353";
    await emit("session.start",{surface:"terminal",isInteractive:true});
    await rootTurn();
    host.authorize = () => { host.info = info; };
    waiters[0].answer();await turn();
    assert.equal(sent.length,accepted?1:0);
    assert.equal(receipts[0].state,accepted?"native_accepted":"not_dispatched");
  }

  for (const change of ["send","drop","clear","stop","new-prompt","child","reload","missing-native-fields"]) {
    const {emit,waiters,receipts,sent,host} = await claudeFixture(change);
    await emit("session.start",{surface:"terminal",isInteractive:true});
    if(change==="missing-native-fields")await emit("turn.complete",{reason:"answer"});
    await emit("turn.start",{turnId:"T"});
    if(change==="missing-native-fields"){
      await emit("turn.complete",{turnId:"T",reason:"answer"});await turn();
      assert.equal(waiters.length,0);continue;
    }
    await emit("turn.complete",{turnId:"T",reason:"answer",isAborted:false,...(change==="child"?{agentId:"child"}:{})});await turn();
    if(change==="child"){assert.equal(waiters.length,0);continue;}
    assert.equal(waiters.length,1);assert.equal(waiters[0].request.event_id,"P");
    if(change==="clear"){await emit("session.end",{reason:"clear",sessionId:host.session});host.session="new";}
    if(change==="stop")await emit("session.stop");
    if(change==="new-prompt"){await emit("prompt.submit");host.prompt="new";}
    if(change==="reload")await emit("session.start",{surface:"terminal",isInteractive:true});
    waiters[0].answer();await turn();await turn();
    assert.deepEqual(sent,["send","drop"].includes(change)?[{text:answer.text,asUser:true}]:[],change);
    if(change==="send"||change==="drop")assert.equal(receipts[0].state,change==="drop"?"native_rejected":"native_accepted");
  }
  console.log("PASS source-bound native reply contract (Pi, OpenCode V2, Claude Mod)");
}
