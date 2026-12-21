# Pair remote access v1

Each active Pair starts with its existing policy and local activations. A client
can offer one explicit upgrade to `standard-v1` when the service and the
verified SSH installation both support it. Notification preferences, device
capabilities and Runtime enrollment each have their own authority.

| Standard capability IDs | Conditions |
| --- | --- |
| `codex.approval`, `codex.async-question`, `codex.append` | Original native approval or verified shared daemon/thread. Append also supports a verified embedded TUI on its original queue. Synchronous questions remain in the terminal. |
| `claude.approval`, `claude.question`, `claude.elicitation`, `claude.reply` | Classic Hook, supported form schema or current completed source with loaded Mod. |
| `opencode.approval`, `opencode.form`, `opencode.reply` | Verified request, session and host. Deny additionally requires its complete affected scope. |
| `pi.reply` | Verified settled run and loaded extension. |

The catalog also describes `pi.tool-gate`. It requires separate consent:
enabling the gate installs an additional decision point in the existing
extension, and failure or timeout can block a tool. Opening standard access
after a revoke starts with this gate off. Each actual action still checks its
original request and requires a decision. Unsupported requests return to the
terminal. See [native support](native-interactions.md) for host restrictions.

The [Agent workspace](agent-workspace-v1.md) uses a separate confirmed
grant. An explicit access revocation disables it. Turning off notifications
does not revoke that grant. The table describes the original integration
routes. Workspace-native questions and private managed tasks use the
[provider actions](agent-workspace-providers.md) available for the current
session. The independent Pi terminal extension still requires consent.

## SSH exchange

Discover `remote_access_protocols:[1]` through `capabilities --json` or
`status --installation-json --read-only`. Commands use a big-endian uint32
length, at most 8192 bytes of strict JSON, then EOF:

```sh
mobterm-cli access configuration --stdin-frame --json
mobterm-cli access apply --stdin-frame --json
```

Both frames contain `v:1,api_url,installation_id,pair_id,nonce,expires_at,proof`.
Use the exact paired HTTPS origin without a trailing slash. The nonce is an
opaque ID and expiry is a Unix second in the next 60 seconds. Apply also takes
`operation_id,expected_revision,policy_generation,enabled,pi_gate`. The first
is the same UUID submitted to the service. The expected revision identifies
the local snapshot (zero on first migration). A full revoke uses two false
booleans. For an offline revoke use the last observed policy generation.

Derive a 32-byte key using HKDF-SHA256 with the Pair encryption key, UTF-8
Pair ID as salt and UTF-8 `mobterm/access/1` as info. MAC each of these UTF-8
values with HMAC-SHA256, prefixing each value by its own uint32 BE byte length,
and encode the result in standard base64:

```text
mobterm/access/1, configuration|apply, api_url, installation_id, pair_id,
operation_id, expected_revision, policy_generation, enabled, pi_gate, nonce, expires_at
```

For configuration the five apply-only values are empty strings. Use decimal
integers and lowercase `true`/`false` for apply. The read checks the same active
Pair and installation as apply and has no configuration side effect.

The SSH JSON response contains `v,api_url,installation_id,pair_id,nonce,mode,
revision,policy_generation,operation_id,enabled,pi_gate,configuration_saved,
projection_complete,loaded,capabilities`. Mode `legacy` reports zero revisions,
empty operation ID and no unified consent. The maps `legacy_approvals`,
`legacy_interactions` and `legacy_replies` contain the previous local scopes and
generations, excluding activation secrets. A damaged legacy file yields
`legacy_configuration_known:false` and omits these maps; a local revoke can still commit. The special append key in
`legacy_replies` is `codex.append`. In unified mode the operation ID and local
revision identify a single durable commit. `loaded:"unknown"` describes the
limit of configuration evidence; Doctor and a verified native source provide
independent evidence.

## Migration and recovery

1. Read the current service snapshot and local configuration. Freeze user
   consent for this Pair, cloud generation, local revision and operation ID.
2. Submit one management PATCH to `/v2/pairs/{pair}/remote-access` with
   `v:1,installation_id,expected_revision,operation_id,profile,pi_gate`.
   Profile is `standard-v1` or `off`. Query a lost ACK at
   `/v2/pairs/{pair}/remote-access/{operation_id}` using the
   management identity; compare the result to the current head. A competing
   newer decision supersedes the old one.
3. Apply once. Use trusted SSH to grant or expand access. An authorized
   [Runtime connection](runtime-business-v1.md#directory-account-settings-and-existing-jobs)
   also supports disabling access or removing an existing Pi gate.
   For an enable, the CLI checks the current
   sender-authenticated GET on `/v2/pairs/{pair}/remote-access`: Pair,
   installation, device, exact operation, policy generation, standard profile,
   special consent, notification state and expiration. While notifications
   are muted, an existing standard configuration can remove its Pi gate.
   Initial activation, reactivation and adding the Pi gate require enabled
   notifications. A full local disable can commit while the service is offline.
4. The CLI commits all effective scopes and source activation under its store
   lock by atomic replacement. The old local files receive only restrictive
   cleanup. After interrupted cleanup, repeat the same signed intent with a
   fresh nonce/expiry, original operation and revisions. Duplicate successful
   application preserves the source token. New grants and queryable prior
   decisions retain separate lifetimes.

On the host, a migrated Pair derives its effective approvals, interactions and
reply activations from its bound unified record even if a legacy policy file
becomes unreadable. Affected legacy Pairs cannot use those grants. Doctor
reports the damaged configuration when inspecting an affected legacy Pair.
A damaged unified record prevents fallback to previous grants.

A migrated sender attaches `?access_generation=<its committed policy_generation>`
to the two existing approval/interaction capability GETs. The negotiated
projection requires an exact match. Old senders and a host still waiting for
local apply receive no migrated business rights. Pure notification preference
updates have an independent service revision and preserve pending requests.
Revoking a legacy scope removes that Pair's authority. A pending request stays
available to its other original, still-authorized recipients, including either
wire audience of a shared OpenCode permission. When its last recipient loses
access, the host releases or cancels the request. An already recorded choice
remains bound to its original winner.
Changing access, retiring the Pair or replacing the installation invalidates
outstanding authority. Before each new POST of an actionable reminder, the outbox checks the original
request, current local and cloud authority, live source and expiry. A queued
pre-upgrade reminder supplies its original hint through authenticated local
decoding. After service handoff the host only queries the original event.
The original decision's receipt survives business
disable while the same Pair remains active. There is no retraction after an
operation has crossed its durable dispatch boundary.

Upgrade the additive service first, then CLI, then client. Keep legacy
pairings unchanged until confirmed. Old bundled policy and individual CLI
configure commands cannot manage a migrated Pair. Keep the service-side
generation fence in place on rollback. CLI downgrade retains records and
notification/navigation access while new remote actions need a compatible
binary. Runtime transport grants, daemon startup and the relay allowlist are
independent. The `management.access/v1` grant permits only inspection and
restriction of existing access. Granting or expanding access requires the
trusted configuration flow.
