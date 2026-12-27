# Documentation DOX

## Purpose

- Own durable user, protocol, configuration, architecture, and release documentation.

## Local Contracts

- Commands and configuration examples must match executable behavior and embedded defaults.
- Diagnostic guidance distinguishes native process/run records, runtime session rotations and harness failures. Document bounded private stderr and parent-observed exit results without promising a cause for SIGKILL, OOM or host loss; a missing clean end has no established cause or termination timestamp. No private crash artifacts belong in documentation or releases.
- Keep public positioning aligned with the root product contract and `docs/vision.md`: Spynel is a classic non-AI orchestration program, external harnesses provide intelligence, and the single “agent” in the relationship slogan denotes the human-facing assistant interface. Adapt copy length to its surface without inventing product facts or treating conceptual scale as a resource guarantee.
- Keep root-README image assets under `.github/resources/`; `docs/` owns documentation content rather than repository-presentation artwork.
- Document `.spynel/config.yaml` as the canonical private configuration, workspace-root-relative path resolution, the fixed non-configurable `.spynel` state directory, and validation of current settings, ignored unused input keys, and their removal on the next canonical save.
- Keep `docs/agent-docs.md`, the curated `internal/agentdocs` catalog, concise `/help` metadata, harness prompt guidance, and CLI examples synchronized. Static documentation must remain offline, bounded, classified, and free of live/private workspace data.
- Clearly distinguish server-only operation, the interactive TUI, and the non-visual automation CLI.
- Document persistent per-agent instruction role mapping, precedence, fresh loading, safe file constraints, memory-edit behavior, and the content-free inspection command distinctly from prompts, DOX, workflows, history, and harness configuration.
- Document secret handling, fail-closed Telegram and WhatsApp access lists, required Telegram webhook verification, transport delivery/account modes, WhatsApp QR/session persistence, Codex, Claude Code, Agent Zero Connector, Pi, ACP-alias, and custom-ACP prerequisites, local Parakeet languages/formats/resource limits, startup registration, conversation branching, and extension trust.
- Describe autostart as one action selected from verified native state, with disable/enable repair and explicit errors. Require a reachable service manager, including in containers; failed native operations restore registration and leave saved settings unchanged. Distinguish a saved preference, verified registration, and running-process health; document root boot versus per-user login startup and preserved home/config/cache paths.
- Distinguish native A0 Lite pipe requirements, steering and shell permissions from Agent Zero Connector via ACP. Document A0 Lite, Pi, and OpenCode provider browsing, detected model reasoning/service capabilities and Custom model/effort entry when discovery is missing or incorrect, including provider validation of manual identifiers, dependent selection, inherit/reset semantics, invalidation behavior, and atomic dispatch snapshots. Preserve the ACP effort and capability-validated service boundaries.
- Document that WhatsApp setup automatically saves and enables the channel after access configuration, then opens pairing without a separate enable-choice step.
- Document that WhatsApp QR pairing uses a chrome-free full-terminal view exited by any key, expired/error sessions retry automatically without restarting Spynel, the manual retry action is only an immediate override, and phone-number linking codes are the supported non-QR alternative.
- Document transport-specific Markdown rendering and terminal limitations around pasted file data.
- Document response-delivery differences: global verbose defaults on and shows progress in all three channels, off hides subsequent progress in all three, and obsolete saved auto normalizes to on; explicit CLI streaming remains opt-in and independent.
- Document the human-facing communication boundary: routine delegation and completion confirmations are brief, natural, outcome-first, and hide internal paths/IDs/metrics; explicit detail requests and dedicated diagnostic commands remain precise, and remote routine confirmations never render local-path links.
- Distinguish bounded in-memory/display windows from complete disk-backed histories and attachments.
- Document plain-CLI output contracts precisely: the last assistant-message item by default, all response deltas with `--stream`, NDJSON events with `send --json` and shared command aliases using `--json`, structured JSON for status/history queries, and flags before positional command arguments.
- Keep the finite-task and multi-round-goal workflow distinction, queue/claimed statuses, phase leases and crash recovery, controlled phase-owned dead-end recovery, runtime `## Progress` journaling, task-goal round links, waiting wakeups, direct agent-owned transition notifications, agent-decided heartbeat reminders without framework reminder policy/state, independent review semantics, inspectable heartbeat and notification-agent jobs, and both explicit-origin and recent-authorized `spynel notify` behavior consistent across CLI, configuration, integrations, architecture, and README documentation.
- Document task-agent notification commands with concrete absolute `--workdir`, exact authorized `--origin`, and ordinary `--message` arguments; placeholders and stdin composition are not task-agent guidance.
- Describe job, task, and goal inspection/control as workspace-global after transport or loopback authentication. Never present caller conversation, creation channel, or `notify.origin` as an access-control boundary; keep notification origin documented as outbound routing metadata and preserve bounded privacy-safe projections.
- Document both npm and the root POSIX script installation paths, installation-local ownership, explicit updates, stable restart paths, retained old bundles, mirror/version overrides, and the first-release/public-routing prerequisite.
- Document npm release triggering, native asset coverage, first-publication credentials versus OIDC trusted publishing, bounded interactive update checks, automatic-startup suppression, and `/update`.
- Document Linux amd64/arm64 and macOS amd64/arm64 as the only current distribution targets, with Windows explicitly and temporarily unsupported by both native packaging and npm.
- Keep authenticated provider canaries gated by the reviewed threat model: synthetic repositories only, disposable identities and homes, verified artifacts, bounded egress/cost/time, sanitized evidence, and per-run authorization. A plan or CI definition is not evidence that a provider was executed.
- Heartbeat guidance checks root dependencies, policy applicability, existing authorization and independent work before requesting external assets. Distinguish first prerequisite questions from repeat reminders, necessary private route/context inspection from disclosure, and actual delivery/relevant answers from failed attempts, unrelated chat or queue admission.

- `programmatic-integration.md` owns the supported v1 HTTP/NDJSON contract, request admission/retry limits, committed subscription/replay semantics, snapshot resynchronization, private Unix socket topology/limits, and runnable adapter/local-test examples. Optional response_id is opaque local reply correlation, not provider identity or a delivery acknowledgement. Keep the compiled integration topic and CLI help synchronized.

- Keep the README install and uninstall examples short. The plain install pipe must support an immediate `spynel` command for root and regular users; detailed permission and override behavior belongs in getting started. Public `uninstall.sh` automatically stops matching processes, removes startup registrations, and removes both standalone and npm installations while keeping workspace data.

- Document update-by-default, explicit read-only `update check`, caller-installation versus channel-primary selection, cross-workspace instance restart, and shell `killall` with preserved future autostart registrations. State per-user process discovery and the one-time stop/relaunch requirement for older releases without coordinated restart.
- Explain that npm package replacement cannot refresh an immutable running old Node wrapper. Recovery must distinguish manual and externally managed launchers, stop external respawn first, state killall's cross-installation scope and work interruption, preserve ownership safeguards, and verify a subsequent ready restart rather than only installed-version equality. Source handoff improvements do not imply a published release or live host diagnosis.

- Document native supervision for manual runtime launches, direct externally managed executors, verified supervisor/executor update generations, finite retries, kernel-held provider ownership, guarded direct-provider cleanup and automatic retry when prior cleanup completes. Never promise frozen-child recovery, arbitrary orphan cleanup or an incident root-cause fix.

- Describe latest original and explicitly associated escalation-thread notification/heartbeat context using shared chat limits, distinct untrusted prompt inputs, normal successful/pending TUI history, stable retry identity, and honest queue/send/receipt boundaries. Document owner-established same-operator remote escalation and task-origin-first heartbeat judgment without claiming inferred ownership or adding reminder state.

- Document exact-event ordinary retry cancellation and agent-owned answer settlement before task resumption, preserving failure evidence, terminal delivery truth, and the limits of already accepted external effects.

- Document the speech idle timeout as a default-120, 1–86400-whole-second live advanced setting measured from completion, with safe reload and allocator-specific memory reclamation; never promise measured Linux savings on other platforms.

- Document global `/verbose` and `channels.verbose`, live toggles without replay, remote preview rate/size and native edit/failure limits, unchanged retained history and explicit CLI/API streaming, and the worker compatibility change without claiming live-provider/platform verification.

- Update documentation distinguishes automatic idle replacement by capable workers from the unavoidable first upgrade of already-running older updaters/workers. Active/retained work defers incompatible replacement without manual killall; compatible workers continue. State exact verified-installation recovery limits and keep publication separate from deployment.

## Child DOX Index

No child DOX files.
