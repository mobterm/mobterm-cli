# QuickCommand result receipt v1

An authenticated SSH client can read a previously sealed receipt with
`mobterm-cli job output --stdin-frame`. Discover the reader through
`quick_command_result_protocols: [1]` in `capabilities --json`. An omitted
field means that the client has no evidence of this capability. Execution
backends are advertised separately. The [one-shot native worker](quick-command-job-v1.md) seals a receipt from the real shell wait status and the tail of its two output streams before any optional completion notification.

An enrolled Pair can instead request [`quick.result/v1` `read`](runtime-business-v1.md#existing-quickcommand-jobs).
That encrypted request includes the original lookup identity and result key.
The host checks the key digest and any original notification or
[Runtime submission](runtime-business-v1.md#background-quickcommand-submission)
Pair binding before returning the same sealed receipt. A Runtime job keeps
its submitting Pair even when completion notifications were disabled.

## Read request

Send one unsigned four-byte big-endian length, one UTF-8 JSON object of that
length (1–16384 bytes) and EOF. The fields are:

| Field | Value |
| --- | --- |
| `v` | 1 |
| `installation_id` | The original CLI installation ID. |
| `job_id`, `command_id` | The original job and configuration UUIDs, lowercase with hyphens. |
| `request_digest` | The original frozen request's SHA-256 digest, 64 lowercase hex characters. |

The reader validates the current installation and loads one mode-private regular
file named `quick-result-<job_id>.json` inside the existing private CLI store.
It rejects symlinks, a different command or digest, and records whose completion
time is in the future. At `occurred_at + 604800` seconds the receipt expires.
Repeated reads leave the data and expiry unchanged.

On success, stdout contains one JSON object with the request fields plus integer
`occurred_at` (Unix seconds), `nonce`, and `ciphertext`. The 12-byte nonce and
the ciphertext including the 16-byte tag use standard padded Base64. Errors emit
a bounded v1 object with `ok: false` and exit status 1. Codes are
`invalid_request`, `identity_mismatch`, `result_unavailable`,
`result_expired`, and `invalid_result`. Missing and evicted records are both
unavailable. The client must retain the original lookup identity when retrying.

## Authentication and stream provenance

The producer seals the payload with AES-256-GCM and a fresh random nonce per
seal, using the original job's independent result key. The SSH reader needs no result
key, pairing credential or network access to the notification service. The
stored receipt, URL, SSH request and response all omit the key.

AAD is UTF-8 with these five lines and no trailing newline:

```text
mobterm/quick-command-result/1
<installation_id>
<job_id>
<command_id>
<request_digest>
```

The authenticated plaintext is one JSON object up to 8192 bytes. Its
`started_at` and `occurred_at` are Unix seconds. The client checks the
decrypted completion time against the outer field and the expected job and
terminal state. Both `exit_code` (0–255) and `signal` (1–127) are optional,
mutually exclusive integers. `succeeded` requires exit zero, `failed` requires
a nonzero exit, and `signaled` requires a signal. `timed_out` and `stopped`
can include the observed exit or signal. The v3 completion payload uses the
same state, exit and signal rules as this result.

`output` is standard padded Base64 containing the retained bytes in observation
order, at most 4096 combined for stdout and stderr. `stderr_mask` encodes
ceil(byte count / 8) bytes in the same format. Bit `i % 8` of mask byte
`i / 8` is one when output byte `i` came from stderr. Unused upper bits of the
last mask byte are zero. An empty output uses empty strings for both fields.
`truncated` records whether preceding output was discarded. Binary and partial
UTF-8 data remain intact on the wire.

The [cross-language fixture](../testdata/quick-command-result-v1.json)
contains public synthetic key material, expected AAD, receipt and decoded
payload. It exercises alternating streams, binary bytes, truncation and a
nonzero exit. See the [verification guide](validation.md) to run the fixture tests.

## Running output samples

An authorized [Runtime status read](runtime-business-v1.md#existing-quickcommand-jobs)
can return the worker's current rolling tail in `live` while the original
job is running. The outer sample has `v:1`, `installation_id`, `job_id`,
`command_id`, `request_digest`, integer Unix `occurred_at`, `nonce` and
`ciphertext`. Use the original job key and the AES-256-GCM and Base64
rules above. The five AAD lines use a separate purpose with no trailing LF.

```text
mobterm/quick-command-progress/1
<installation_id>
<job_id>
<command_id>
<request_digest>
```

The authenticated JSON contains exactly `state` (`running`), `started_at`,
`occurred_at`, `truncated`, `output`, `stderr_mask` and `bytes_seen`.
Both times are Unix seconds. Check the original identity, match the start
time to the running status and the sample time to the outer `occurred_at`,
and require `0 < started_at <= occurred_at <= server_time`.

`bytes_seen` is the cumulative byte count across both streams. The output
has `min(bytes_seen, 4096)` bytes with the same ownership mask as a final
receipt. `truncated` is true exactly when the count exceeds 4096. Each new
sample uses a fresh nonce. The worker can reuse an unchanged sealed sample.
Replace the previous tail when the count advances. Samples can overlap and
cannot establish completion. Always use the original terminal receipt for
the final output and exit status.

The [running sample vector](../testdata/quick-command-progress-v1.json)
uses the public synthetic key and job identity from the
[result fixture](../testdata/quick-command-result-v1.json), with an
independent nonce and the progress AAD.

## Output pages

For a [protocol 3 job](quick-command-job-v1.md#submit-protocol-3), send
`quick.result/v1` operation `page` with the same `identity` and `result_key`
as a status query plus an integer `offset` from 0 to 2^53 − 1. The cursor
counts combined bytes, including evicted bytes. Use the original submitting
Pair. The host verifies the current grant with `purpose=quick-output` and
checks the result key and owner. The usual encrypted Pair response covers
the entire result. See the [example](../testdata/runtime-quick-page-v1.json).

When the original [submission receipt](runtime-business-v1.md#foreground-and-background-quickcommand-execution)
advertises `page_limits: true`, the encrypted page frame can also carry
`max_bytes`, an integer from 0 through 65,536. Omit the field for the
original 65,536-byte limit. Null, fractional values and out-of-range limits
are invalid. A positive limit caps the combined output for this read
starting at the requested offset or the first retained byte. The mask
covers exactly the returned bytes with unused high bits cleared.

On success, the result contains `v:1`, `server_time`, the native status
`receipt`, actual starting `offset`, total `bytes_seen`, `output`,
`stderr_mask` and boolean `truncated`. Timestamps use Unix seconds.
The two byte arrays use standard padded Base64 and the same little-endian
per-byte mask as the original result. Each page holds at most 65,536 raw
bytes, sometimes fewer at an archive boundary. Both strings are empty at
the current end, even if the process is still running.

### Reading the latest output

For jobs advertising both `page_tail: true` and `page_limits: true`, the
client may add `tail: true` with an explicit `max_bytes` of 1 through
65,536. Set `offset` to zero for the latest sample or to the previous
`bytes_seen` to exclude already observed output. The host takes an
authenticated snapshot, verifies the cursor and returns exactly the
bytes from `max(offset, bytes_seen - max_bytes)` up to the snapshot end,
including across archive records. The returned `offset` gives this start
and `truncated` is true if it exceeds the requested cursor. A cursor at
the end gives two empty strings. A cursor past the end gives `invalid_offset`.

For example, with 100,000 bytes observed, a cursor of 20,000 and a limit
of 4096, the response starts at 95,904 and marks the gap. A cursor of
99,900 returns only the final 100 bytes without a gap. Reset any partial
decoder state across gaps. The next tail request can start at 100,000.
Running tail reads renew the same lease and observe output changes.
Omit `tail` for sequential or metadata-only reads and for older daemons.

### Subscribing to running samples

When the accepted receipt also advertises `page_stream: true`, add an
integer `stream_frames` from 1 through 8 to a `tail: true` page request.
Omit it to read once. A running page on a [negotiated connector](runtime-presence-v1.md#quickcommand-samples)
can deliver changed rolling samples for up to 20 seconds. Each sample
contains up to 4096 combined bytes, independently of the page's
`max_bytes`. Include this separate allowance in the client's traffic
budget. A later page for that job replaces the subscription. A zero-byte
page checks state and stops delivery.

Match the original Pair, grant and page request ID before opening a
sample. Reconstruct its identity using the original job, verify the
[running sample](#running-output-samples) with the job key and reject
stale or overlapping bytes already displayed. Samples can be delayed
or lost. Continue authenticated page reads to renew the lease, recover
missing data and verify the terminal state.

### State checks and sequential reads

Use `max_bytes: 0` for a state and lease check without downloading output.
The host validates the cursor and authenticates the page as usual. It
returns `offset` equal to `bytes_seen`, empty strings for both byte arrays
and `truncated` true exactly when the returned offset exceeds the requested
one. A live read renews the foreground lease and watches for completion
only. Keep a separate cursor for any skipped output you intend to read
later. A subsequent positive or ordinary page read restores output hints.

For sequential reads, start at zero. Advance by the decoded byte count from the returned offset.
If the host has evicted earlier output, `truncated` is true and the returned
offset is greater than requested. Mark the gap, discard any incomplete
decoder state and continue there. A terminal status can arrive with further
pages still to read. Continue until the cursor reaches `bytes_seen`.
Do not treat a quiet stream or an event hint as proof of completion.

A running worker provides encrypted pages over a private same-account
socket. The final archive retains the latest 8 MiB in independently sealed
chunks. The account store caps archives at 500 files, 128 MiB in aggregate,
and seven days. Eviction is oldest first on writes. This storage has an
independent budget from the native 4 KiB result, job identity and replay
protection. A missing archive leaves those available under their normal
retention rules. Page reads never extend archive expiry.

On failure, check the authenticated error before retrying. A response with
`v:1`, `server_time` and `error:progress_unavailable` can occur during
handoff. Recheck the same job. An unavailable terminal archive returns
`result_unavailable`. The original `read` and `status` operations remain
available. A successful live page also renews a foreground lease, including
when the output is empty. Closely spaced renewals are coalesced for up to
five seconds. A background request requires no lease.
