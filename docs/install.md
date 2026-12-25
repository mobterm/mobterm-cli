# Install mobterm-cli

Install on the Linux, macOS or FreeBSD host where the Agent runs. Use the same OS account
for installation, the Agent and the saved SSH connection in Mobterm.

## Host requirements

The installer and `upgrade` require a release containing all seven
[platform archives](#manual-installation) and `checksums.txt`. They verify
the target archive and its `build-info.json`, including the version, OS,
architecture, `install_index: 1` and `runtime_install: 1`. Linux also
requires `runtime_system_upgrade: 1`. ARMv7 requires the matching Go ARM
target. Missing or inconsistent metadata stops replacement.

- Linux amd64 and arm64 use the baseline Go CPU targets. Linux ARMv7 uses
  32-bit little-endian ARM with VFPv3 (`GOARCH=arm GOARM=7`). The installer
  accepts `armv7l` and 32-bit `armv8l`, never ARMv6, big-endian ARM or a
  bare `arm`. It checks the 32-bit Linux hardware capabilities in
  `/proc/self/auxv`, falling back to explicit VFPv3 or VFPv4 features in
  `/proc/cpuinfo`. If neither confirms support, installation stops before
  download. An `aarch64` or `arm64` kernel selects the arm64 executable.
- The [Go 1.27 runtime floors](https://go.dev/wiki/MinimumRequirements)
  are Linux kernel 3.2 and macOS 13. Check the [native test environments](validation.md#native-ci-runners)
  separately. Process and session verification needs access to the account's
  processes and on Linux to procfs. Restricted containers and NAS systems
  can lack those interfaces or a user service manager.
- FreeBSD amd64 and arm64 target [maintained releases](https://www.freebsd.org/security/)
  starting with 14.5. Process queries use native sysctl. A jail can restrict
  visibility and cannot establish host boot policy.
- Windows is unsupported. Ordinary SSH and Mosh do not depend on the CLI.
  See [Agent and terminal availability](compatibility.md#host-availability).

## Install a release

The [installer](../install.sh) uses POSIX sh, curl, tar, a SHA-256 utility
(`sha256sum`, `shasum` or `sha256`) and standard Unix utilities including
`stat`, `od`, `link` and `unlink`. Replacing an existing binary also uses
`mkfifo`. FreeBSD uses `getfacl` for active runtime registrations and
`lockf` for locks. Linux and macOS use `flock` or Perl for locks. On minimal
BusyBox images check the available applets and install missing utilities
or use the manual archive. The installer needs no Go toolchain or jq.

Run the installer as the ordinary account that will run the daemon.
The installer starts the daemon and registers it for automatic startup
where supported. Linux with systemd first checks if the account can already
run a persistent user service at boot with linger. Otherwise it checks for
permission to install a system service. If your administrator permits this
and sudo requires authentication, run `sudo -v` in the installation terminal
first. Without this authorization a new installation tries user startup.
To skip the sudo check, run `sh install.sh --user-service`.

To install the latest published stable release:

```sh
curl -fsSL https://raw.githubusercontent.com/mobterm/mobterm-cli/main/install.sh | sh
```

To review the script first, download it to an empty working directory and
inspect that copy before executing it:

```sh
curl -fsSL -o install.sh https://raw.githubusercontent.com/mobterm/mobterm-cli/main/install.sh
less install.sh
```

The shell parses the complete installer before making changes. During
installation and `mobterm-cli upgrade`, a dropped connection, interrupted
download or HTTP 408, 502, 503 or 504 can trigger one more GET within the
original download deadline. Rate limits, errors carrying `Retry-After`
and source or checksum failures stop the download. This retry applies
only to release downloads.

Run `sh install.sh` for the latest stable binary. To choose a specific binary,
replace `vX.Y.Z` with an existing stable tag from [Releases](https://github.com/mobterm/mobterm-cli/releases):

```sh
sh install.sh --version vX.Y.Z
```

Read back the installed version, platform and daemon status from the destination.
Use the same origin as the installation if you changed it.

```sh
"$HOME/.local/bin/mobterm-cli" version
"$HOME/.local/bin/mobterm-cli" daemon status --origin https://api.mobterm.app --json
```

Check for `state=running` and read [`service_level`](#session-recovery) to
see when the daemon starts. A manual stop persists across reinstallations.
The unpaired daemon needs no network connection.

The script from `main` selects a published release and installs its binary
with mode 0755. The installed binary's own upgrade behavior depends on that
release. The installer leaves existing directory permissions unchanged. It
supports group-writable directories such as a mode 0775 `~/.local/bin` and
preserves directory aliases for `~/.local` and `~/.local/bin`. Use a path
where you trust everyone who can replace the executable.

The account needs to traverse the path, create files in the destination
and rename or remove them for updates and uninstall. A read-only executable
can be replaced when the directory permits it. The installer rechecks the
physical destination before replacement. Clients can confirm the target with
`--expected-install-state absent` for an empty slot, or the lowercase SHA-256
of the verified install record’s original bytes for an update. The installer
checks the existing record under the installation lock after download
and checks again before publishing the binary or handing off a Runtime update.
A timestamp change alone is harmless when the file and digest still match.
By default a changed binary or a binary without an installation record stays
in place. To replace that file explicitly, run `sh install.sh --adopt` after
reviewing the destination. This binds the existing regular executable and
any previous record before downloading. Stop any active services using
that executable first. The installer refuses a changed target or a symlink
at the executable itself. For package-managed files, use the package manager.
macOS release binaries are unsigned and not notarized.
See [Release source verification](security.md#release-source-verification)
for the trust boundary and what to check after a failed or interrupted install.

### PATH and Agent hooks

Agent hooks use an absolute executable path. After moving the CLI, run
`mobterm-cli hooks install --agent NAME` from the intended installation for
each affected Agent. See [moving Agent settings](compatibility.md) for
the ownership checks. For the current shell, run:

```sh
export PATH="$HOME/.local/bin:$PATH"
```

A non-interactive SSH session may load different startup files.
Configure its PATH separately or use an absolute executable path in that
environment. With a nonempty PATH, MobTerm also checks the account's
`~/.local/bin` for a missing [Agent launcher](compatibility.md#notification-version-policy-and-fixed-samples).
Installation leaves shell and SSH configuration and pairing state untouched.
You can [select optional Agent integrations](#updating-existing-agent-integrations)
for that account during installation or later.
Use the same Agent configuration environment you use in interactive shells.
Continue with [pairing and Agent setup](usage.md).

## Manual installation

Download the archive for your host and `checksums.txt` from **the same stable tag**
in [Releases](https://github.com/mobterm/mobterm-cli/releases).

| Host | Archive |
| --- | --- |
| Linux amd64 | `mobterm-cli_vX.Y.Z_linux_amd64.tar.gz` |
| Linux arm64 | `mobterm-cli_vX.Y.Z_linux_arm64.tar.gz` |
| macOS amd64 | `mobterm-cli_vX.Y.Z_darwin_amd64.tar.gz` |
| macOS arm64 | `mobterm-cli_vX.Y.Z_darwin_arm64.tar.gz` |
| Linux armv7 | `mobterm-cli_vX.Y.Z_linux_armv7.tar.gz` |
| FreeBSD amd64 | `mobterm-cli_vX.Y.Z_freebsd_amd64.tar.gz` |
| FreeBSD arm64 | `mobterm-cli_vX.Y.Z_freebsd_arm64.tar.gz` |

Put only those two files in an empty download directory. From that directory,
run `sha256sum --check --ignore-missing checksums.txt` on Linux or
`shasum -a 256 --check --ignore-missing checksums.txt` on macOS. Confirm the
chosen archive reports `OK`. On FreeBSD compare `sha256 -q ARCHIVE` with the
single line for that exact filename in `checksums.txt`. Verify before extracting. Install its `mobterm-cli`
executable with mode 0755 in a user-owned directory and read back its version.
Copying a binary does not register a service. For manual builds or archives,
run `mobterm-cli daemon start --origin https://api.mobterm.app --json` as the
same user to start the local daemon. Run `mobterm-cli hooks choose`
to select optional Agent integrations after a manual copy. Use the verified installer
for managed automatic startup.

## Build from source

From the repository root with the toolchain in [go.mod](../go.mod):

```sh
go build -trimpath -o mobterm-cli .
install -d -m 700 "$HOME/.local/bin"
install -m 755 mobterm-cli "$HOME/.local/bin/mobterm-cli"
"$HOME/.local/bin/mobterm-cli" version
```

See [Verifying mobterm-cli](validation.md) for independent build and installer checks.

## Upgrade

The App can [update a running official installation](runtime-business-v1.md#managed-upgrades)
with a separate upgrade grant. This requires one configuration in use
and one managing API origin. An absent configuration directory or an
unused identity created by a status query does not count as a second owner.
Supported installations include user-managed runtimes and
[Linux system services](#system-service-upgrades). Choose a newer stable
release and confirm it once. The current CLI downloads and verifies the
release. The downloaded CLI then checks compatibility, replaces the
executable and verifies the new service and relay connection. The host
keeps the original pairing. If the new service fails verification, the host
attempts to restore the previous binary and service. A lost connection
requires checking the original operation before taking further action.

Run this command as the account that installed the CLI to upgrade to the
latest stable GitHub Release. A local upgrade selects the running
`mobterm-cli`, including a manual build or one moved to a custom directory.
It verifies the file and any previous record again before replacing the binary.
The account needs permission to stage and replace files in that directory.
The old executable may be read-only. A manual install stays manual. For
package-managed installs, use the package manager.

```sh
mobterm-cli upgrade
```

If the installed stable version is already current or newer, the command
leaves the binary and running services in place. To select a specific
stable release, including a reinstall or downgrade, replace `vX.Y.Z` with
its tag. The target must satisfy the same package checks.

```sh
mobterm-cli upgrade --version vX.Y.Z
```

Plain upgrade verifies the platform archive and atomically replaces the running
CLI's executable. A download, checksum, extraction or pre-replacement write
failure leaves the old executable in place. Upgrade executes no remote
scripts. It preserves pairing, user settings and third-party hooks. After
replacement it only updates or adds the [Agent integrations you selected](#updating-existing-agent-integrations).
For progress and JSON output see [Terminal output](cli-reference.md#terminal-output).

When this account has started runtimes for the installed executable, upgrade
checks live registrations for the executable across this account’s config stores. It verifies support
and checks that the user service manager can identify each supervised process
before draining active processes. After replacing the binary, it starts the
previously running scopes with fresh epochs before waiting for their relay
connections. Manually stopped scopes stay stopped. A local upgrade leaves
unused identities from status queries alone. The installer checks the recorded digest of the existing absolute
executable before coordinating a replacement. For a running Linux system
service, see [system service upgrades](#system-service-upgrades). A version or
transition error requires checking both the installed CLI and each scope's
running version with `daemon status`. A private kernel-locked registration identifies each live scope. A stale
registration from a dead process cannot block replacement. Unverifiable live
registrations require checking and stopping the owning process before replacement.

<a name="session-recovery"></a>

### Runtime startup and service registration

The installer applies local runtime policy after installation. The default origin is
`https://api.mobterm.app`. Use `--runtime-origin HTTPS_ORIGIN` when installing
for a different environment. The unpaired runtime stays local. A new installation or user-initiated install/update
adopts eligible local state. Status queries leave the policy alone. Explicit stop,
recorded supervision opt-outs, maintenance fences and revoked grants survive adoption.

| Host state | Registration and observed level |
| --- | --- |
| Linux with a reachable systemd user manager, [linger](https://www.freedesktop.org/software/systemd/man/latest/loginctl.html) and a verified persistent unit directory | Prefer the account's user service at `default.target` without checking sudo. Status reports `boot`. |
| Other Linux systemd hosts with permission to register a system service | A root-owned unit under `/etc/systemd/system/` starts at `multi-user.target` as the installation UID. Successful registration reports `boot`. |
| Linux with a user manager when system registration is unavailable or `--user-service` was requested | A persistent user unit starts at `default.target`. Linger permits `boot`. Otherwise the level is `login`. A unit or enable link in a runtime directory only provides `session`. |
| macOS GUI domain available | A persistent plist under the account’s Library/LaunchAgents. It starts at login and reports `login`. |
| FreeBSD | Detached by default. An administrator can register an rc.d service for a fixed account. |
| Linux without an available system or user manager | Start a detached process for the current scope. Status reports `manual` and the manager limitation. |
| User service mode with an unwritable service directory or enable link | The installer starts a detached process. The directory permissions stay unchanged. |
| Effective UID zero | The daemon cannot run as root. Status reports `unsupported`, and Linux system registration rejects the installer. Use the nonprivileged installation account. |

#### Linux system service

An existing or pending administrator registration stays with the system
manager. For a new registration, if user boot startup cannot be verified
and `/run/systemd/system` exists, the CLI checks the system manager, sudo
credentials and permission to publish, reload and enable the exact unit
before stopping an eligible user service or detached process. The installer
retains explicit stops and supervision choices.
It uses `sudo -n` to publish a new unit, reload systemd and run
`systemctl --system enable --now`. The daemon runs with `User=<installation UID>`.
New units start after scheduled remote filesystem mounts and the network
target. A working relay is optional at startup. The executable, home and
private configuration must be accessible at boot.
The installer leaves linger unchanged.

If the system manager or noninteractive sudo is unavailable during those
checks, the installer uses the [user service](#user-services) path. It never
prompts for a password over SSH. Once a system service is registered or its
installation has begun, errors require checking `daemon status`. The CLI
binary stays installed and the installer never starts a competing daemon.

To promote an automatically selected login-only service to a system service or
finish a pending registration, use the same account, configuration directory
and origin in an authorized terminal. Promotion restarts the daemon.

```sh
sudo -v
"$HOME/.local/bin/mobterm-cli" daemon adopt-install --origin https://api.mobterm.app --json
"$HOME/.local/bin/mobterm-cli" daemon status --origin https://api.mobterm.app --json
```

Check for `state=running` and `service_level=boot`. A system service reports
`policy_source=administrator`. An automatically selected user service with
linger reports `policy_source=install`.

#### System service controls

Run `daemon stop`, `daemon start` or `daemon restart` for the same origin as
the installation account. These commands verify the registered Linux system
unit and check the account's existing `sudo -n` permissions for the exact
systemctl commands. Restart requires stop and start. No password is requested.
A manual stop persists through an automatic startup attempt.

Use `daemon disable-supervision` to disable and stop the verified unit with
`systemctl --system disable --now`. A running daemon continues in a new
detached process. The root-owned unit remains available for
`daemon enable-supervision`, which enables the same unit and starts it only
if the daemon was running. Changing policy leaves a manual stop in effect.

The App can request these changes through trusted SSH. With an authorized
lifecycle connection it can also stop, restart, disable supervision or
restore the retained system unit while the daemon is running. Each change
requires confirmation. Start a stopped instance through SSH or locally.
Reinstalling the identical release can reuse a live system service.

#### System service upgrades

A running Linux system service can upgrade in place with administrator
authorization. Keep the service enabled and use the installation account.
Both the installer and `mobterm-cli upgrade` verify the Linux target's
system upgrade metadata before handing off a running service.

The App can also request the upgrade over Runtime when the running CLI
supports this operation. The host checks the enabled MobTerm unit and
the installation account's existing permission to stop and start that
unit with noninteractive `sudo`. The App shows the target release and
warns about the brief service interruption before confirmation.
No password is collected or stored. An older daemon that refuses this
request needs one upgrade through SSH or the local installer first.

Each path keeps the root-owned unit and boot settings in place and
verifies the running version and process identity after startup. If
startup fails, the CLI attempts to restore the previous executable and
start the original service. An online upgrade also requires a restored
relay connection. Local and installer upgrades can keep a working new
service during a relay outage.

If the App reports that administrator authorization is required, check that
the target release supports the transition. Run `sudo -v` in an authorized
interactive terminal and run the current installer in that same terminal,
using the registered `--runtime-origin` for a custom environment. An SSH
management channel may have a separate sudo context. No password is read
by the installer. The `--user-service` option cannot convert or replace a
running system unit.

For a manually modified unit or unsupported replacement,
follow the [administrator cleanup steps](#administrator-provisioned-boot-service).

#### User services

On Linux the CLI checks the user manager's [unit search path](https://www.freedesktop.org/software/systemd/man/latest/org.freedesktop.systemd1.html)
with `busctl`. It checks `$XDG_CONFIG_HOME/systemd/user` and
`~/.config/systemd/user`. A manager with a different configuration under
the account's home can identify it through matching `systemd/user.control`
and `systemd/user` entries. The CLI records the selected configuration
directory and verifies its physical destination on later SSH logins.
A host without the structured query keeps the original XDG lookup
for user registration. If SSH omitted `XDG_RUNTIME_DIR`, manager commands
can use a verified private `/run/user/<uid>` for this account. The CLI
never creates that directory.

Check `loginctl show-user "$(id -u)" --property=Linger --value` if a
persistent user service reports `login`. When the account owner and host
administrator want the whole user manager to stay up after logout, an
authorized operator can run `loginctl enable-linger "$(id -u)"` as that
account. This applies to all its user services. Recheck `daemon status`
afterward. An already enabled persistent unit needs no reinstall.

User service directories and their parents may be group-writable, including
mode 0775. The CLI checks the account's access to the service directories
and verifies its own definition and enable link. It leaves existing directory
permissions unchanged.

If an older installation selected automatic supervision but could not install
its service definition, a trusted `daemon start` can use the same detached
fallback after verifying retirement of any prior service. Explicit supervision
requires a usable manager and service directory. A failed registration or a
manager timeout after submission requires a status check before another start.

User service registration leaves linger and system configuration unchanged.
The service starts with a restricted environment. To preserve a custom Pi
package across restarts, use a clean absolute `PI_PACKAGE_DIR` at registration.
The Runtime revalidates the installation, scope, current service and stop
intent on each launch. A persistent definition and its private digest
survive temporary runtime directory cleanup. Stop and
uninstall verify the manager's exact definition before removing user-owned assets.
If a definition has changed, inspect the local changes before retrying cleanup.

The supervised Runtime monitors each worker against its
[request deadline](cli-reference.md#local-remote-runtime-management).
Doctor and integration probes can take longer than an ordinary request.
The service allows time for the host to record and return the result
before treating a worker as stalled.

#### Administrator-provisioned boot service

For manual administrator registration with Linux systemd, macOS system launchd or FreeBSD rc.d,
the installation account first runs `daemon stop --origin HTTPS_ORIGIN --json`,
then explicitly selects `daemon prepare-system --origin HTTPS_ORIGIN --json`.
This records a new desired start and returns the proposed definition, absolute
destination, SHA-256 and target UID. A system administrator must independently
verify the definition, executable, accessible home/configuration, fixed non-root
account and permissions before installing or enabling anything. Create a
root-owned, non-group/world-writable file at the returned path. For systemd,
reload the system manager and enable/start the named service. For launchd,
bootstrap the plist into the system domain. Each manager runs the supervised
foreground process under the specified account. Check `daemon status` for the
verified service level, actual running version and local health. Account
permissions and any encrypted home must support access before user login.

On FreeBSD the administrator installs the reviewed definition as an executable
(mode 0755) under `/usr/local/etc/rc.d`. Use its exact basename as `name`
in the following commands. Check both the service and the account's
`daemon status` after starting it.

```sh
sysrc "${name}_enable=YES"
service "$name" start
service "$name" status
```

The system's `daemon(8)` drops privileges before running the account's
service. A failed child is retried after five seconds subject to Runtime
admission. A clean stop ends recovery. The CLI checks the enabled definition,
supervisor PID file, process ancestry and live image before reporting `boot`.
For maintenance use `service "$name" stop` and `sysrc -x "${name}_enable"`
before removing the verified script. After an upgrade, repeat the explicit
preparation and administrator registration to restore boot startup.

An uninstall preview covering a Linux system unit sets
`requires_system_service_removal` even if supervision is disabled.
Confirmation authorizes disabling and stopping that unit, unlinking its
verified definition and reloading the manager. The account must already have
noninteractive sudo permission for those commands. Preflight runs before
the installation enters maintenance.

For other administrator-managed services or a unit the CLI cannot verify,
have the administrator stop and unload the service and remove the exact
definition. Retry the local stop or uninstall to finish pending cleanup.

See the [management commands](cli-reference.md#local-remote-runtime-management).

## Updating existing Agent integrations

The installer and `mobterm-cli upgrade` offer the same optional selection
as `mobterm-cli hooks choose`. The prompt lists all six integrations with
their effects on manually started terminals. Press **Enter** to install or
update all eligible entries. To select just Claude Code and Pi, type `2,4`,
press **Enter** to review, then **Enter** again to apply. Type `a` to select
all or `0` to skip. Skipping or deselecting leaves existing files in place.

| Name | What changes | Features that depend on this integration |
| --- | --- | --- |
| `codex` | Hooks and notifier | Detailed terminal events, hook approvals and follow-ups |
| `claude` | Hooks and reply Mod | Detailed alerts, permissions, questions, forms and replies |
| `opencode` | TUI plugin | Terminal alerts, permissions, forms and replies |
| `pi` | Extension | Terminal alerts and replies. The tool gate requires separate consent. |
| `antigravity` | Stop hook | Terminal completion alerts |
| `omp` | Extension | Terminal completion alerts |

SSH, pairing, Quick Commands and App-created chats work independently.
With workspace permission the daemon may still report
[basic events for Codex, Claude Code and OpenCode](agent-workspace-providers.md#notifications-for-manually-started-sessions).
An integration adds no remote grants. The CLI checks the selected launchers
against the [minimum versions](compatibility.md), skips missing Agents and
never installs an Agent itself. Restart updated Agents and review Codex trust
in `/hooks`.

For `curl ... | sh` the installer reads the choice from the controlling
terminal. A missing terminal, redirected output, CI, `upgrade --json` or
end of input skips optional setup by default. For scripts, pass an exact
comma-separated list, `all` or `none` to the installer or upgrade command.

```sh
sh install.sh --agents codex,claude
mobterm-cli upgrade --agents none
mobterm-cli upgrade --agents opencode,pi --json
```

The CLI verifies the target even if the installed version is already current.
The daemon's adoption, start and restart commands never install or update
integrations. Clients handling setup separately can suppress the installer's
prompt with `MOBTERM_DEFER_INTEGRATIONS=1`.

To preview a subset and then apply it, use the following commands.
Use `--all` instead of `--agents LIST` to include all supported Agents.

```sh
mobterm-cli hooks reconcile --agents codex,claude --check
mobterm-cli hooks reconcile --agents codex,claude
```

### Remove one Agent integration

To remove only Codex hooks and restore its previous notifier, run the
following command with the same account and configuration paths.

```sh
mobterm-cli hooks uninstall --agent codex
```

Replace `codex` with any name in the table above. The CLI removes only
verified MobTerm entries for that Agent and preserves third-party changes,
other integrations and pairing. Restart the Agent to unload its integration.
Removal records an opt-out in the private store. Even if you select all
during the next upgrade, that Agent stays excluded from batch setup and
background observation. To enable it again, run
`mobterm-cli hooks install --agent codex`.

### Inspect and repair integrations

To inspect only existing integrations, run
`mobterm-cli hooks reconcile --check`. It reads the
invoking account's effective Agent configuration without initializing an
installation, repairing pending writes or contacting the notification API.
Use `mobterm-cli hooks reconcile` to apply safe updates. Components without
ownership records or journals are skipped. Review missing, disabled, edited
or ambiguous owned components. Reconciliation preserves third-party settings
and existing Codex notify chains. Setup for selected Agents can also migrate verified
notify-only Codex setups, add events to older complete Claude hook sets and
install a Claude Mod for direct launches while preserving a verified earlier
private copy used with `--plugin-dir`. It leaves manually removed owned
handlers, changed files and ambiguous ownership for review. Native trust
grants always require a separate decision.

Claude hooks and its reply adapter have separate results and respect the
account's hooks-disabled settings. Pi migration honors personal extension
filters, including exact overrides and common exclusion globs. An unknown
filter leaves the adapter and ownership record untouched.

After a CLI upgrade, check the OpenCode TUI plugin result and reload it.
New operations require both the TUI and the actual server versions from the
running adapter. A still-loaded older plugin only reports the TUI version.
On rollback, use the selected CLI to restore its matching plugin before reload.
Existing notification bodies and decision receipts remain readable.

Follow the Agent's restart or reload instructions and review changed Codex
native hooks in `/hooks`. Disk checks cannot confirm runtime loading or phone
delivery. After interruption, run the check again. Leave an incompatible
journal in place and use the original CLI to inspect or finish its operation.
Before downgrading, check pending operations and adapter revisions for
compatibility. SSH clients can inspect the [migration receipt](protocol-v1.md#integration-reconciliation-over-ssh).

## Uninstall

For a release advertising `uninstall_protocols: [1]`, preview the actual
installation as the same remote account that installed the CLI:

```sh
mobterm-cli uninstall --dry-run
mobterm-cli uninstall
```

Confirm the displayed mode at the terminal to remove the verified binary,
stop its registered runtimes and user-session services, and remove its managed
hook entries. Press Ctrl+C at the confirmation prompt to cancel. Reading the
preview takes no time away from execution. After confirmation the CLI
rechecks the plan under the installation lock. Standard retains credentials,
history, results and configuration.
On a supporting build the terminal preview lists each previously enrolled
runtime whose remote-management access will be withdrawn from every bound
Pair. Confirming this scope rotates its connector credential. Reinstalling
and starting the process requires a new explicit enrollment to use that
route again. A local status probe alone creates no route to withdraw.
It does not revoke cloud pairs. The account-local scope index covers at most
32 configurations registered by an indexed release installed with the official
installer. A copied executable, changed image, legacy unindexed installation,
unknown live dependency or conflicting configuration ownership requires manual inspection.
The index binds each configuration to its registered directory device/inode
and installation ID. A restored directory can still be used for ordinary
commands, including Agent integration. A new standard uninstall preview can
include the selected restored directory with the same installation ID and skip
missing directories. Purge still requires the original directory identity.
Only `scopes-v2.json` supplies registered owners. If `scopes.json` is present
beside it or on its own, the CLI refuses registration, paired upgrades and
automated removal with unverified ownership. It never reads the paths in that
file. See [switching from a path-only index](#switching-from-a-path-only-index).
Standard keeps receipts already handed off to the service.
Deliveries still waiting for a local submission block removal.

Both previews check the recorded ownership of session services. On macOS they
also verify the private launchd definition against its recorded contents.
A changed definition or mismatched registration blocks removal before the CLI
places the installation under maintenance. Check the affected service and run
the preview again after resolving its ownership.

For irreversible removal of verified private records, preview
`mobterm-cli uninstall --dry-run --purge`, revoke active pairs in the App,
and finish [Pair cleanup](usage.md#recover-pairing-or-queued-events) on the
original host. If the preview still reports `pair_revocation_required` with
no local Pairs, update the CLI and run `mobterm-cli pairs reconcile --json`
for the original account and configuration. Preview again to verify the
result. Complete pending decisions, jobs and deliveries before running
`mobterm-cli uninstall --purge`.

Removing the last Pair leaves the installation's Runtime identity in place
for route retirement. If a connector rotation was interrupted, use the
[original rotation journal](runtime-presence-v1.md#connector-rotation-recovery)
to check its outcome before removal.

If one integration cannot be removed, the terminal lists its reason among the
retained items. Confirming a plan with independent work removes only verified
integrations and stops the listed runtimes. The receipt records completed steps
and reports `partial` if any integration still needs the binary. The executable
and its required configuration remain usable after a settled partial result.
Unknown private data can block purge. The scope index,
maintenance fences, lock files/directories and non-secret receipt remain for
recovery. Purge never recursively deletes a configuration tree. No mode
terminates user jobs or deletes your Agent installation or shell profile.

After interruption, inspect the [uninstall receipt](cli-reference.md#uninstall-protocol-v1).
During Purge, a bounded private manifest next to the executable records the
approved files, directory identities and installation generation. The cursor
is synchronized before each staged file is unlinked. A lost SSH session can
leave an operation-specific staging name in its original private directory.
Leave it in place. Recovery matches its inode and the frozen plan even if the
installation identity or outbox index was already removed. A replacement,
unexpected entry or changed directory blocks further removal and preserves
the CLI. After the final unlink, an interrupted cleanup may retain this
private recovery journal alongside the receipt. It contains paths and file
identities. An older interrupted purge with no manifest may need manual inspection.

If the CLI remains, preview the remaining impact with
`mobterm-cli uninstall --resume OPERATION_ID --dry-run`. Fix the listed
blockers and explicitly confirm `mobterm-cli uninstall --resume OPERATION_ID`.
If the binary is already removed, verify the receipt and paths independently.
Reinstall explicitly with the installer when needed. If interrupted during the
final removal, the installer can finish the exact verified image handoff from
its private checkpoint. Re-enable runtime startup explicitly after reinstall.

After a completed removal, a manual copy at the same path can run commands
such as `hooks install` once the CLI verifies that the current process uses the
new file. The old receipt grants no authority to delete the replacement.
For a previously managed installation, use the current installer with
`--adopt` to replace the copy with an indexed release.

### Switching from a path-only index

Before replacing the CLI, check the installation metadata next to the binary.
The default directory is `$HOME/.local/bin/.mobterm-install-v1`. If it contains
`scopes.json`, use the original CLI and account to verify the installation,
finish pending operations and review its uninstall preview. Keep a protected
backup of the metadata, `$HOME/.config/mobterm` and each separate directory
selected through `MOBTERM_CONFIG_DIR`. These stores can contain credentials.
Verify each directory independently against the original host configuration.

Complete standard removal with the original CLI if it can verify ownership.
Otherwise follow the [manual cleanup steps](#manual-uninstall-for-unmanaged-versions)
for each confirmed configuration before switching. Once the old installation
has been removed and all recovery work is complete, archive its entire
metadata directory with the protected backup. The official installer can
then create fresh metadata in the default location. Never delete the index
to bypass an ownership check or copy paths into the current index.

### Manual uninstall for unmanaged versions

Stop the runtime for each managed API origin before removing its executable.
Use the same account and configuration directory as the running installation.

```sh
mobterm-cli daemon stop --origin https://api.example.invalid --json
```

Check the receipt for `manual_stop=true` and `state=stopped`. If the
process is still unconfirmed, keep the executable in place and check
`daemon status` for that origin before continuing.

Remove each installed integration while its recorded CLI executable is still
available. Choose the commands for your Agents:

```sh
mobterm-cli hooks uninstall --agent codex --json
mobterm-cli hooks uninstall --agent claude --json
mobterm-cli hooks uninstall --agent opencode --json
mobterm-cli hooks uninstall --agent pi --json
mobterm-cli hooks uninstall --agent antigravity --json
mobterm-cli hooks uninstall --agent omp --json
```

These commands remove CLI-owned additions and retain later user edits.
If a hook was edited, review it and keep the executable until all installed
integrations have been removed successfully. Then, for the default installation:

```sh
rm "$HOME/.local/bin/mobterm-cli"
```

Pair credentials remain in the private Mobterm directory. Revoke each Pair
separately in the App. Each paired device has its own credentials and
encryption key. The CLI cannot create a new receiver or revive a revoked Pair.
