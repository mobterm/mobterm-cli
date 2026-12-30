# Mobterm CLI documentation

## Using the CLI

| I want to… | Guide |
| --- | --- |
| Install on a remote host, upgrade, or remove the CLI | [Installation](install.md) |
| Pair a connection, activate an Agent, or diagnose a missing notification | [Usage and troubleshooting](usage.md) |
| Manage the Runtime, check its service level or recover a connection | [Remote Runtime](usage.md#optional-remote-runtime) |
| Check or select an API route for this host | [API endpoints](cli-reference.md#api-endpoints) |
| Find a command or interpret its output and timeouts | [CLI reference](cli-reference.md) |
| Check an Agent version, session mode, or navigation requirement | [Agent compatibility](compatibility.md) |
| Check which approvals, questions and replies an Agent supports | [Native interaction support](native-interactions.md) |
| Understand what leaves the host or what a paired phone may access | [Security and privacy](security.md) |

## Implementing a protocol client

Use the contract for the operation you need. Notification envelopes, native
interactions and replies negotiate their versions independently.

| Operation | Contract |
| --- | --- |
| Pair an installation, send an event, inspect a target or reconcile hooks | [Setup, notifications and targets v1](protocol-v1.md) |
| Receive state, inbox and badge updates or use Codex or Claude approval | [Notification protocol v2](protocol-v2.md) |
| Receive an asynchronous Quick Command completion | [Notification envelope v3](notification-v3.md) |
| Submit a Quick Command or read its result | [Job control](quick-command-job-v1.md) and [result receipt](quick-command-result-v1.md) |
| Discover workspaces | [SSH discovery](workspace-discovery.md) and [encrypted directory pages](runtime-business-v1.md#workspace-directory) |
| Configure remote interactions for one Pair | [Remote access v1](remote-access-v1.md) |
| Answer a native request | [Interaction wire v1](interaction-v1.md) and [Runtime interaction v3 grants](runtime-business-v1.md#notification-source-and-human-decisions) |
| Find, search and manage Agent chats | [Agent workspace v1](agent-workspace-v1.md) |
| Start, inspect or close an Agent session | [Managed conversations v2](agent-session-v2.md) and [foreground or legacy sessions v1](agent-session-v1.md) |
| Reply to a running Agent or append to a verified Codex thread | [Ordinary replies v1](reply-v1.md) and [Codex thread append v2](reply-v2.md) |
| Authenticate optional runtime presence | [Presence v1](runtime-presence-v1.md) and [local lifecycle](cli-reference.md#local-remote-runtime-management) |
| Check which operations a Pair can relay | [Business wire v1 and capability table](runtime-business-v1.md#capabilities-and-operations) |
| Manage a verified installation | [Inventory](runtime-business-v1.md#installation-inventory), [encrypted status snapshots](runtime-business-v1.md#proactive-runtime-snapshots), [integrations](runtime-business-v1.md#managed-agent-integrations), [service lifecycle](runtime-business-v1.md#installed-service-maintenance) and [upgrades](runtime-business-v1.md#managed-upgrades) |
| Check a notification, its delivery or an existing job | [Body pages](runtime-business-v1.md#read-a-selected-notification-body), [delivery](runtime-business-v1.md#paired-notification-delivery) and [job recovery](runtime-business-v1.md#existing-quickcommand-jobs) |
| Request a diagnostic or a scoped repair | [Doctor v1](doctor-v1.md) |

## Developing and verifying

Follow the [contributor guide](../CONTRIBUTING.md) and
[engineering guidelines](../AGENTS.md). The [verification guide](validation.md)
includes the native CI matrix, installer checks and Agent lifecycle commands.
[Release notes](https://github.com/mobterm/mobterm-cli/releases) describe published versions.
