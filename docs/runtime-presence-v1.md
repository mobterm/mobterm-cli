# Remote Runtime presence v1

Presence authenticates one host response to a fresh controller challenge. A route hint or a previous connection cannot establish that the same host is reachable now. Presence grants are per Pair, independent of notifications and native interaction permissions. This presence protocol defines only the two schemas below and carries no terminal content, business request or Agent reply. The separately authorized [business wire v1](runtime-business-v1.md) uses its own encrypted schemas and domains on compatible connectors. Batch hints carry a per-target `availability` of `connected`, `disconnected` or `unknown`. Older clients receive the existing `connected` boolean; only a connected route sets it to true. An unknown outcome does not revoke another target's unexpired proof.

A management CLI checks the running daemon's PID, UID, birth identity, scope
and epoch on its private status socket. A single byte of value 1 asks the peer
to append its supported business protocol, operations and enrollment-confirmation
support. A passive reader receives the original strict status format. A legacy
peer returning only that format can still report its running state. Until a
compatible daemon starts, its business capabilities are unknown and the CLI
refuses additional business grants. A stopped scope advertises the installed
CLI's next-start capabilities. Matching version strings do not establish support.

## Confirming enrollment

When authenticated host status advertises `confirm_enrollment:true`, persist the
original host enrollment receipt, commit the identical binding at the API, and
verify the returned Pair, installation, grant, credential and capabilities. Then
send `daemon confirm-enrollment --stdin-frame --json` over the trusted connection
with the original enrollment identity and capability set. Mark setup complete
after matching the host confirmation. A lost API or host receipt can be recovered
by repeating the same transaction. An older CLI without this advertisement keeps
the original enrollment exchange.

The confirmation wakes a connector whose initial dial encountered an unregistered
binding. A matching grant can trigger one wake across retries. A revoked,
replaced or mismatched grant is rejected. A healthy shared socket continues
serving its other Pairs, and a stopped daemon stays stopped. A new signed
challenge is still required to prove that the daemon is online.

## Authentication

Use a new random lowercase UUID for each challenge nonce and the exact canonical HTTPS origin verified at enrollment. Pair and installation IDs retain their original case. Times are Unix seconds. Set the deadline to exactly 30 seconds after issuance and accept them only within the half-open interval from issued_at to deadline. The controller matches the exact outstanding nonce, ownership, generations and target at receipt time.

Both messages contain type, runtime_id, installation_id, pair_id, nonce, credential_generation, grant_generation, issued_at, deadline and proof. The receipt also supplies run_epoch and stop_generation. Generations and timestamps are JSON integers. The public routing metadata contains no secret key.

1. Select the domain by direction, either `mobterm/runtime/presence/1/presence` or `mobterm/runtime/presence/1/presence_receipt`.
2. Derive a 32-byte HMAC key with HKDF-SHA256. Input key material is the 32-byte Pair key, salt is the UTF-8 Pair ID and info is the UTF-8 domain.
3. Encode the domain, origin (without a trailing slash), runtime ID, installation ID, Pair ID, nonce, credential generation, grant generation, issued_at and deadline in that order. A receipt appends run epoch and stop generation. Each value is UTF-8 prefixed by its unsigned 32-bit big-endian byte count. Integers use unsigned decimal text without leading zeroes.
4. Compute HMAC-SHA256 over the resulting bytes. Encode the tag as canonical unpadded base64url. Check the full tag using constant-time comparison.

The host checks the locally granted Pair and its current key, runtime identity and enabled generation before signing. Consumer and connector credentials authenticate distinct roles at the relay. Anyone with the Pair secret can produce a Pair proof. Restart and revocation invalidate cached evidence. A session-supervised recovery acquires the installation lifetime lock and advances the epoch and stop generation before a new proof can be signed. The [synthetic vector](../testdata/runtime-presence-v1.json) contains a request and its matching receipt.
