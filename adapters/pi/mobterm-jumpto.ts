// @ts-nocheck -- shipped as standalone host extension; contract tested by endpoint fixtures.
// Installed by mobterm-cli. No event content is persisted or printed.
import { spawn } from "node:child_process";
import { watch as watchReplyStore, lstatSync as wakeStat, openSync, fstatSync, readSync, closeSync, constants as fsFlags } from "node:fs";
import { randomUUID } from "node:crypto";
const executable = __MOBTERM_CLI_JSON__;
const store = __MOBTERM_STORE_JSON__;
const validID = (value) => typeof value === "string" && value.length > 0 && Buffer.byteLength(value) <= 1024 && !/[\u0000-\u001f\u007f]/.test(value);
__MOBTERM_MINIMUM_JS__
__MOBTERM_REPLY_JS__

// Bounded prose only. The CLI applies the same final wire limits before storage.
const messageSummary = (content) => {
  if (!Array.isArray(content)) return;
  for (const part of content.slice(0, 128)) {
    if (part?.type !== "text" || typeof part.text !== "string") continue;
    const clean = part.text.slice(0, 16384)
      .replace(/\x1b\][^\x07\x1b]*(?:\x07|\x1b\\|$)/g, "")
      .replace(/\x1b\[[0-?]*[ -/]*[@-~]/g, "")
      .replace(/\r\n?/g, "\n")
      .replace(/[\u0000-\u0008\u000b\u000c\u000e-\u001f\u007f-\u009f\u202a-\u202e\u2066-\u2069]/g, "");
    if (/^(?:[\[{]|<(?:think|thinking|analysis|reasoning)(?:\s|>))/i.test(clean.trimStart())) continue;
    let fence, paragraph = [];
    for (const line of clean.split("\n")) {
      const trimmed = line.trim();
      const marker = /^(\x60{3,}|~{3,})/.exec(trimmed)?.[0]?.[0];
      if (marker) { if (paragraph.length) break; fence = fence === marker ? undefined : fence ?? marker; continue; }
      if (fence) continue;
      if (!trimmed) { if (paragraph.length) break; continue; }
      if (/^(?:[\[{]|!\[)/.test(trimmed) || /^(?: {4}|\t)/.test(line)) { if (paragraph.length) break; continue; }
      paragraph.push(trimmed);
    }
    const text = paragraph.join(" ").replace(/\s+/gu, " ").trim();
    if (!text) continue;
    let result = "", scalars = 0, bytes = 0;
    for (const {segment} of new Intl.Segmenter(undefined, {granularity:"grapheme"}).segment(text)) {
      const count = [...segment].length, size = Buffer.byteLength(segment);
      if (scalars + count > 120 || bytes + size > 512) break;
      result += segment; scalars += count; bytes += size;
    }
    return result.trim() || undefined;
  }
};

// This optional extension belongs to the current completed assistant message.
// Reject oversized input before joining/encoding it. Preserve text-part order.
const completionBody = (parts) => {
  try {
    if (!Array.isArray(parts)) return;
    const chunks = [];
    let size = 0;
    for (const part of parts) {
      if (part?.type !== "text") continue;
      if (typeof part.text !== "string" || !part.text.isWellFormed()) return;
      if (!part.text.length) continue;
      if (/^<(?:think|thinking|analysis|reasoning)(?:\s|>)/i.test(part.text.trimStart())) return;
      size += Buffer.byteLength(part.text);
      if (size > 512 * 1024) return { completion_body_too_large: true };
      chunks.push(part.text);
    }
    if (size) return { completion_body_base64: Buffer.from(chunks.join("")).toString("base64") };
  } catch { /* The base event remains deliverable without the extension. */ }
};

// One child and at most eight queued jobs; callbacks never await remote HTTP.
function bridge(source, warn) {
  let stopped = false, active, warned = false;
  const queue = [];
  const diagnostic = () => { if (!warned && !stopped) { warned = true; try { warn(); } catch {} } };
  const drain = () => {
    if (stopped || active || !queue.length) return;
    const job = queue.shift();
    try {
      if (!job.valid()) { queueMicrotask(drain); return; }
      let body = JSON.stringify(job.payload);
      if (Buffer.byteLength(body) > 4096 && job.payload.summary) {
        const {summary, ...required} = job.payload; body = JSON.stringify(required);
      }
      if (Buffer.byteLength(body) > 4096) { diagnostic(); queueMicrotask(drain); return; }
      const child = spawn(executable, ["notify", "--source", source], {
        env: { ...process.env, MOBTERM_CONFIG_DIR: store, MOBTERM_NATIVE_COMPLETION: job.extension ? "1" : "0" },
        stdio: ["pipe", job.extension ? "pipe" : "ignore", "ignore"], shell: false,
      });
      const running = { child, cancelled: false };
      active = running;
      const timer = running.timer = setTimeout(() => { diagnostic(); child.kill("SIGKILL"); }, 10000);
      let finished = false, handshake;
      const finish = (failed) => {
        if (finished) return;
        finished = true; clearTimeout(timer); clearTimeout(handshake);
        if (failed && !running.cancelled) diagnostic();
        if (active === running) active = undefined;
        queueMicrotask(drain);
      };
      child.once("error", () => finish(true));
      child.once("close", (code) => finish(code !== 0));
      child.stdin.on("error", () => { if (!running.cancelled) diagnostic(); child.kill("SIGKILL"); });
      if (!job.extension) {
        child.stdin.end(body);
      } else {
        // Negotiate with this exact child. A binary replaced between events
        // cannot receive fields its strict parser rejects. Write stdin once.
        let sent = false, reply = "";
        const send = (extended) => {
          if (sent || finished || running.cancelled) return;
          sent = true;
          clearTimeout(handshake);
          if (!job.valid()) { running.cancelled = true; child.kill("SIGKILL"); return; }
          if (extended) {
            try {
              const candidate = JSON.stringify({...JSON.parse(body), ...job.extension});
              if (Buffer.byteLength(candidate) <= 1024 * 1024) body = candidate;
            } catch { /* Keep the bounded old-shape event. */ }
          }
          child.stdin.end(body);
        };
        handshake = setTimeout(() => send(false), 500);
        child.stdout.on("data", chunk => {
          if (sent || chunk.length + reply.length > 64) { send(false); return; }
          reply += chunk.toString("ascii");
          if (reply.includes("\n")) send(reply === "mobterm/message-body/1\n");
        });
      }
    } catch { active = undefined; diagnostic(); queueMicrotask(drain); }
  };
  return {
    enqueue(payload, valid, extension) {
      if (stopped) return;
      const critical = ["session.execution.succeeded","session.execution.failed","session.execution.interrupted","permission.asked","form.created","agent_settled","ui_prompt_start"].includes(payload.event);
      if (queue.length >= 8) {
        const replace=queue.findIndex(job=>!job.critical);
        if(critical&&replace>=0)queue.splice(replace,1);else{diagnostic();return;}
      }
      const job={payload,valid,critical,extension};
      // Keep chronological events in a run; reserve capacity by dropping only
      // intermediate observations, never preempt a pending business reminder.
      queue.push(job); queueMicrotask(drain);
    },
    cancel() { queue.length = 0; if (active) { active.cancelled = true; clearTimeout(active.timer); active.child.kill("SIGKILL"); } },
    stop() { stopped = true; this.cancel(); },
  };
}
import { VERSION } from "@earendil-works/pi-coding-agent";

export default function mobtermJumpTo(pi) {
  const supported = atLeast(VERSION, minimums.pi);
  let alive = true, epoch = 0, round, context;
  const instance = randomUUID();
  let navigatingSession = false;
  const mailbox = replyWakeMailbox("pi", () => alive && !navigatingSession && context?.mode === "tui"
    ? {id:session(context), epoch, storage:context.sessionManager.getSessionFile?.()} : undefined);
  let stopReply;
  const invalidateReply = () => { stopReply?.(); stopReply = undefined; };
  const pendingGates = new Map();
  const openPrompts = new Map();
  let confirmQueue=Promise.resolve();
  const settleGates=()=>{for(const gate of pendingGates.values())gate.cancel();pendingGates.clear();};
  function interactionCommand(args, body, deadline, signal) {
    return new Promise(resolve => {
      if (signal?.aborted || Date.now() >= deadline) { resolve(); return; }
      let child, timer, finished = false;
      const finish = value => {
        if (finished) return;
        finished = true;
        clearTimeout(timer);
        signal?.removeEventListener("abort", cancel);
        resolve(value);
      };
      const cancel = () => { child?.kill("SIGKILL"); finish(); };
      try {
        child = spawn(executable, ["interaction", ...args], {env:{...process.env,MOBTERM_CONFIG_DIR:store},stdio:["pipe","pipe","ignore"],shell:false});
        signal?.addEventListener("abort",cancel,{once:true});
        timer = setTimeout(cancel, Math.max(1, deadline-Date.now()));
        let output = "";
        child.stdout.on("data", bytes => { output += bytes; if (Buffer.byteLength(output)>65536) cancel(); });
        child.once("error",cancel);
        child.stdin.on("error",cancel);
        child.once("close",code => {
          try { finish(code===0 ? JSON.parse(output) : undefined); } catch { finish(); }
        });
        child.stdin.end(body);
      } catch { cancel(); }
    });
  }
  const decisionCommand = (command, decision, state) => {
    if (!decision?.owner_token || !decision?.request_id) return;
    const body = Buffer.from(JSON.stringify({v:1,request_id:decision.request_id,owner_token:decision.owner_token,state}));
    const header = Buffer.alloc(4);
    header.writeUInt32BE(body.length);
    return interactionCommand([command,"--stdin-frame"],Buffer.concat([header,body]),Date.now()+(command==="authorize" ? 5000 : 3000));
  };
  const receipt = (decision,state) => decisionCommand("receipt",decision,state);
  const authorize = async decision => (await decisionCommand("authorize",decision))?.allowed===true;
  const transport = bridge("pi", () => {
    if (context?.mode === "tui") context.ui.notify("MobTerm notification unavailable. Check integration.", "warning");
  });
  const session = (ctx) => ctx.sessionManager.getSessionId();
  const reset = (ctx) => { invalidateReply(); openPrompts.clear(); context = ctx; epoch++; round = undefined; transport.cancel(); settleGates(); };
  // A session filename identifies the storage independently of the pane. Only
  // a completed assistant entry on the current native branch can renew a reply.
  const completedEntry = ctx => {
    let entry = ctx.sessionManager.getLeafEntry?.();
    // Pi may append this preference on opening an existing file.
    for (let n = 0; n < 32 && entry?.type === "thinking_level_change"; n++)
      entry = ctx.sessionManager.getEntry?.(entry.parentId);
    return entry?.type === "message" && entry.message?.role === "assistant" &&
      entry.message.stopReason === "stop" && validID(entry.id) ? entry.id : undefined;
  };
  const submitReply = decision => {
    pi.sendUserMessage(decision.text, {expandPromptTemplates:false});
    return "delivery_unknown";
  };
  let inputEpoch = 0, registeredStorage, registerCurrent;
  const registerStorage = async (id,storage,turn) => {
    const generation = epoch;
    const host = await registerCurrent?.({session_id:id,storage,turn});
    if (host && alive && generation === epoch) registeredStorage = storage;
    return host;
  };
  pi.on("session_start", async (_event, ctx) => {
    alive = true; navigatingSession = false; registeredStorage = undefined; reset(ctx);
    if (ctx.mode !== "tui") return;
    registerCurrent = newHostActivation("pi");
    mailbox.start();
    const id = session(ctx), storage = ctx.sessionManager.getSessionFile?.(), turn = completedEntry(ctx);
    if (!storage) return;
    const activation = epoch, input = inputEpoch;
    const host = await registerStorage(id,storage,turn);
    const valid = () => alive && epoch === activation && inputEpoch === input && !navigatingSession &&
      session(ctx) === id && ctx.sessionManager.getSessionFile() === storage && completedEntry(ctx) === turn &&
      !pendingGates.size && !openPrompts.size && ctx.isIdle?.() === true && ctx.hasPendingMessages?.() === false;
    if (supported && turn && /^[a-f0-9]{64}$/.test(host?.source_id) && valid() &&
        typeof pi.sendUserMessage === "function") {
      stopReply = replyOpportunity(mailbox,"pi",{session_id:id,storage,turn},valid,()=>true,submitReply,host.source_id);
    }
  });
  pi.on("session_shutdown", (_event, ctx) => { alive = false; reset(ctx); mailbox.stop(); registerCurrent=undefined; newHostActivation("pi"); });
  for (const event of ["input", "session_before_switch", "session_before_fork", "session_before_tree", "session_before_compact"]) {
    pi.on(event, () => {
      inputEpoch++;
      if (event === "session_before_switch" || event === "session_before_fork") navigatingSession = true;
      invalidateReply();
      if (round) round.replyInvalidated = true;
    });
  }
  pi.on("agent_start", (_event, ctx) => {
    invalidateReply();
    context = ctx;
    round = undefined;
    const id = session(ctx);
    if (!alive || ctx.mode !== "tui" || !supported || !validID(id)) return;
    round = { session: id, id: randomUUID(), epoch, sent: false };
    send("agent_start", ctx);
  });
  const send = (name, ctx, extra = {}) => {
    const current = round;
    if (!alive || ctx.mode !== "tui" || !current || current.epoch !== epoch || session(ctx) !== current.session) return;
    transport.enqueue({ adapter_revision: 2, runtime_version: VERSION, event: name,
      session_id: current.session, run_id: current.id, event_id: randomUUID(), instance_id: instance, native_storage:ctx.sessionManager.getSessionFile?.(), ...extra },
      () => alive && ctx.mode === "tui" && epoch === current.epoch && session(ctx) === current.session);
  };
  // A disabled grant is reusable only while every input to pi-gate has the
  // same filesystem identity. Atomic replacement, in-place edits, chmod and
  // installation/Pair changes all invalidate it without polling or a watcher.
  let disabledGateStamp, observedEnabled = false;
  const gateStamp = () => {
    try {
      const dir = wakeStat(store, {bigint:true, throwIfNoEntry:false});
      if (!dir) return {stamp:"absent", noPolicy:true};
      if (!dir.isDirectory() || (dir.mode & 0o077n) !== 0n || dir.uid !== BigInt(process.getuid())) return;
      const parts = [dir.dev, dir.ino, dir.mode];
      for (const name of ["remote-access-v1.json","interaction-policy-v1.json","pairs.json","installation.json"]) {
        const file = wakeStat(store+"/"+name, {bigint:true, throwIfNoEntry:false});
        if (file && !file.isFile()) return;
        parts.push(file ? [file.dev,file.ino,file.size,file.mode,file.ctimeNs,file.mtimeNs].join(",") : "-");
      }
      return {stamp:parts.join("/"),noPolicy:parts[3] === "-" && parts[4] === "-"};
    } catch { return; }
  };
  pi.on("tool_call", async (event,ctx) => {
    invalidateReply();
    if(!alive||ctx.mode!=="tui")return;
    if(!["bash","read","write","edit","grep","find","ls"].includes(event.toolName))return;
    const state = gateStamp(), stamp = state?.stamp;
    if (state?.noPolicy) {
      if (observedEnabled) return {block:true,reason:"MobTerm cannot verify this tool approval"};
      return;
    }
    if (stamp !== undefined && stamp === disabledGateStamp) return;
    disabledGateStamp = undefined;
    const captured={
      session:session(ctx), epoch, signal:ctx.signal, deadline:Date.now()+120000,
      round:round?.id??randomUUID(), toolCallId:event.toolCallId, tool:event.toolName,
      storage:ctx.sessionManager.getSessionFile?.(), cwd:ctx.cwd
    };
    const valid=()=>alive&&epoch===captured.epoch&&session(ctx)===captured.session&&!captured.signal?.aborted&&Date.now()<captured.deadline;
    // Pi exposes mutable input and signal. Capture them before the local
    // authority check; only an enabled gate sends the input to the CLI.
    let snapshot;
    try { snapshot=JSON.parse(JSON.stringify(event.input)); } catch {}
    const key=randomUUID(), controller=new AbortController();
    const cancel=()=>controller.abort();
    captured.signal?.addEventListener("abort",cancel,{once:true});
    if (captured.signal?.aborted) cancel();
    pendingGates.set(key,{cancel});
    let result;
    try {
      const gate=await interactionCommand(["pi-gate"],undefined,Date.now()+5000,controller.signal);
      if (gate?.gate_enabled === false && stamp !== undefined && stamp === gateStamp()?.stamp) {
        observedEnabled = false;
        disabledGateStamp = stamp;
        return;
      }
      if(gate?.gate_enabled!==true||!valid())return {block:true,reason:"MobTerm cannot verify this tool approval"};
      observedEnabled = true;
      if (!supported) return {block:true,reason:"MobTerm tool approval requires Pi " + minimums.pi.join(".") + " or later"};
      if(!validID(captured.session)||!validID(captured.toolCallId))return {block:true,reason:"MobTerm cannot bind this tool request"};
      if(snapshot===undefined)return {block:true,reason:"MobTerm cannot inspect this tool input"};
      const body=JSON.stringify({
        adapter_revision:2, runtime_version:VERSION, event:"tool_gate", native_storage:captured.storage,
        session_id:captured.session, run_id:captured.round, event_id:key, instance_id:instance,
        request_id:captured.toolCallId, tool_use_id:captured.toolCallId, tool_name:captured.tool, tool_input:snapshot, cwd:captured.cwd
      });
      if (Buffer.byteLength(body)>24576 || pendingGates.size>8) return {block:true,reason:"MobTerm tool approval exceeds its limits"};
      result=await interactionCommand(["wait","--source","pi"],body,captured.deadline,controller.signal);
    } finally {
      pendingGates.delete(key);
      captured.signal?.removeEventListener("abort",cancel);
    }
    if(result?.gate_enabled===false)return {block:true,reason:"MobTerm approval was disabled while this request was pending"};
    if(result?.action==="release") {
      const confirm=async()=>{
        if(!valid())return false;
        const own=new AbortController();const abort=()=>own.abort();pendingGates.set(key,{cancel:abort});captured.signal?.addEventListener("abort",abort,{once:true});
        const timer=setTimeout(abort,Math.max(1,captured.deadline-Date.now()));
        try {
          // This is this extension's own confirmation, never a third-party UI resolver.
          const cancelled=new Promise(resolve=>own.signal.addEventListener("abort",()=>resolve(false),{once:true}));
          return await Promise.race([ctx.ui.confirm("MobTerm tool approval",captured.tool+"\n"+JSON.stringify(snapshot),{signal:own.signal,timeout:Math.max(1,captured.deadline-Date.now())}),cancelled])===true&&valid();
        }catch{return false;}finally{clearTimeout(timer);pendingGates.delete(key);captured.signal?.removeEventListener("abort",abort);}
      };
      const allowed=confirmQueue.then(confirm,confirm);confirmQueue=allowed.then(()=>{},()=>{});
      return await allowed && await authorize(result) && valid()?undefined:{block:true,reason:"MobTerm tool approval was not granted"};
    }
    if(!valid()||result?.action!=="allow_once"){await receipt(result,"response_written");return {block:true,reason:"MobTerm tool approval denied, expired or unavailable"};}
    if(!await authorize(result)||!valid()){await receipt(result,"native_cancelled");return {block:true,reason:"MobTerm authorization expired or was revoked"};}
    // Do not introduce an await between the final grant check and native return.
    void receipt(result,"response_written");
    // undefined deliberately permits the next extension gate to decide.
    return undefined;
  });
  const clearSummary = (ctx) => {
    if (round && round.epoch === epoch && session(ctx) === round.session) {
      round.summary = undefined; round.body = undefined; round.message = undefined;
    }
  };
  pi.on("message_start", (event, ctx) => {
    if (event.message?.role === "user") { inputEpoch++; invalidateReply(); }
    if (["assistant", "user"].includes(event.message?.role)) clearSummary(ctx);
    if (round && session(ctx) === round.session && event.message?.role === "assistant") round.message = { reference: new WeakRef(event.message), timestamp: event.message.timestamp };
  });
  pi.on("message_end", (event, ctx) => {
    const current = round;
    if (!alive || ctx.mode !== "tui" || !current || current.sent ||
        current.epoch !== epoch || session(ctx) !== current.session || event.message?.role !== "assistant") return;
    current.summary = messageSummary(event.message.content);
    const start = current.message;
    const sameMessage = start?.reference.deref() === event.message ||
      (Number.isSafeInteger(start?.timestamp) && start.timestamp === event.message.timestamp);
    current.body = sameMessage && event.message.stopReason === "stop"
      ? completionBody(event.message.content) : undefined;
    current.message = undefined;
  });
  pi.on("tool_execution_start", (event, ctx) => {
    clearSummary(ctx);
    if (validID(event.toolCallId) && typeof event.toolName === "string")
      send("tool_execution_start", ctx, {tool_id:event.toolCallId,tool_name:event.toolName});
  });
  pi.on("tool_execution_end", (event, ctx) => {
    if (validID(event.toolCallId) && typeof event.toolName === "string" && typeof event.isError === "boolean")
      send("tool_execution_end", ctx, {tool_id:event.toolCallId,tool_name:event.toolName,tool_status:event.isError?"failed":"succeeded"});
  });
  for (const name of ["ui_prompt_start", "ui_prompt_end"]) pi.on(name, (event,ctx) => {
    if (!alive || ctx.mode !== "tui" || event.reason !== "ui_prompt") return;
    const key = JSON.stringify([session(ctx), event.kind]);
    const count = openPrompts.get(key) ?? 0;
    if (name === "ui_prompt_start") {
      openPrompts.set(key, count + 1);
      invalidateReply();
    } else if (count > 1) openPrompts.set(key, count - 1);
    else openPrompts.delete(key);
    if (["select","confirm","input","editor","custom"].includes(event.kind)) send(name,ctx);
  });
  pi.on("agent_settled", (event, ctx) => {
    context = ctx;
    const current = round;
    if (typeof event.aborted !== "boolean") return;
    if (!alive || ctx.mode !== "tui" || !current || current.sent ||
        current.epoch !== epoch || session(ctx) !== current.session) return;
    current.sent = true;
    const source = { adapter_revision: 2, runtime_version: VERSION, event: "agent_settled",
      session_id: current.session, run_id: current.id, event_id: current.id, instance_id: instance, aborted: event.aborted,
      ...(!event.aborted && current.summary ? {summary:current.summary} : {}) };
    const storage = ctx.sessionManager.getSessionFile?.();
    // Fresh sessions may create their file only during the first turn.
    if (storage && registeredStorage !== storage) void registerStorage(current.session,storage);
    transport.enqueue({...source,native_storage:storage},
      () => alive && ctx.mode === "tui" && epoch === current.epoch && session(ctx) === current.session, event.aborted ? undefined : current.body);
    if (!event.aborted && typeof pi.sendUserMessage === "function"
        && typeof ctx.isIdle === "function" && typeof ctx.hasPendingMessages === "function") {
      // A restored or moved session can keep its logical ID. Do not carry
      // a pending reply across a storage or native branch change.
      const turn = completedEntry(ctx);
      const valid = () => alive && round === current && current.epoch === epoch && ctx.mode === "tui"
        && !current.replyInvalidated && session(ctx) === current.session && !pendingGates.size && !openPrompts.size
        && ctx.sessionManager.getSessionFile?.() === storage && completedEntry(ctx) === turn
        && ctx.isIdle() === true && ctx.hasPendingMessages() === false;
      if (valid()) {
        invalidateReply();
        stopReply = replyOpportunity(mailbox, "pi", {...source, storage, turn}, valid, () => true, submitReply);
      }
    }
    current.body = undefined;
  });
}
