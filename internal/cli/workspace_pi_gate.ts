// Loaded explicitly by one isolated MobTerm RPC process. This file is never
// installed as a Pi user extension. No tool has an unattended approval path.
export default function (pi: any) {
    const marker = "mobterm-pi-__RUN__";
    const denied = {block: true, reason: "MobTerm did not approve this tool call."};
    const calls = new Set<string>();
    const tools = new Set(["read", "bash", "edit", "write", "grep", "find", "ls"]);
    const identity = (ctx: any) => ({session: ctx.sessionManager.getSessionId(), cwd: ctx.cwd});
    let ready = "";
    pi.on("tool_call", async (event: any, ctx: any) => {
        try {
            if (ctx.mode !== "rpc" || !ready || ctx.signal?.aborted ||
                !tools.has(event.toolName) || !event.toolCallId || calls.has(event.toolCallId) ||
                calls.size >= 512 || JSON.stringify(identity(ctx)) !== ready) return denied;
            calls.add(event.toolCallId);
            const snapshot = () => JSON.stringify({...identity(ctx),
                id: event.toolCallId, tool: event.toolName, input: event.input});
            const message = snapshot();
            if (Buffer.byteLength(message) > 24576) return denied;
            const accepted = await ctx.ui.confirm(marker, message, {timeout: 120000, signal: ctx.signal});
            if (accepted === true && !ctx.signal?.aborted && snapshot() === message) return;
        } catch {}
        return denied;
    });
    pi.on("session_start", (_event: any, ctx: any) => {
        if (ctx.mode !== "rpc") return;
        const active = pi.getActiveTools();
        if (!active.length || active.some((name: string) => !tools.has(name))) return;
        ready = JSON.stringify(identity(ctx));
        ctx.ui.notify(marker + ready);
    });
}
