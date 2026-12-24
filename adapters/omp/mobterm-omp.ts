// Installed by mobterm-cli. No transcript text or tool data leaves the host.
import { spawn } from "node:child_process";

export default function mobtermOMP(omp) {
  // A user may explicitly point both Pi and OMP at the same extension directory.
  const version = omp.pi?.VERSION;
  if (typeof version !== "string" || process.env.MOBTERM_MANAGED_AGENT === "omp") return;

  omp.on("agent_end", (event, ctx) => {
    // OMP can emit several loop ends per run, including an asynchronous pause.
    if (ctx.mode !== "tui" || ctx.agent?.kind !== "main" || event.willContinue ||
        event.awaitingAsyncWork || ctx.hasPendingMessages()) return;
    const last = event.messages?.at(-1);
    if (last?.role !== "assistant" || last.stopReason !== "stop" || last.errorMessage ||
        !Array.isArray(last.content) || last.content.some(part => part?.type === "toolCall")) return;
    const session = ctx.sessionManager.getSessionId();
    const leaf = ctx.sessionManager.getLeafId();
    if (typeof session !== "string" || session.length > 128 || typeof leaf !== "string" ||
        !leaf || leaf.length > 256 || version.length > 100) return;
    try {
      const child = spawn(__MOBTERM_CLI_JSON__, ["notify", "--source", "omp"], {
        env: { ...process.env, MOBTERM_CONFIG_DIR: __MOBTERM_STORE_JSON__ },
        stdio: ["pipe", "ignore", "ignore"], shell: false, timeout: 10000, killSignal: "SIGKILL",
      });
      child.once("error", () => {});
      child.stdin.once("error", () => {});
      child.stdin.end(JSON.stringify({ event: "agent_end", runtime_version: version,
        session_id: session, leaf_id: leaf, host_token: "__MOBTERM_HOST_TOKEN__" }));
    } catch { /* A notification failure must never interrupt the native loop. */ }
  });
}
