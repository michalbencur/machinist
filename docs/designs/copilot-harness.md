# Engineering Spec: Copilot harness

* **Status:** Slice 1 implemented (`feat/copilot-harness`); slice 2 proposed
* **Date:** 2026-12-22
* **Scope:** A fifth harness, `copilot`, running the GitHub Copilot CLI headless.
  Authentication is a personal access token on GitHub Enterprise Cloud (including
  data-residency hosts). GitHub Enterprise Server offline mode is a separate slice.
* **Tracking:** The [slices](#slices) checklist below. Slice 1 is one Linear issue;
  slice 2 ships separately.

## Problem

A team whose org standardizes on Copilot cannot point Machinist jobs at it. The
harness registry (`internal/harness`) knows only `agy`, `claude`, `codex` and `pi`,
so `harness: copilot` in an agent file fails with `harness must be one of ...`, no
runner advertises the harness, and the scheduler can never place such a step.

These teams want to pay through Copilot seats rather than Anthropic or OpenAI keys,
and their forge is GitHub Enterprise Cloud, so the credential is a fine-grained
personal access token minted on their enterprise host, not an interactive login.

## Outcome

With the `copilot` CLI installed on a runner and `COPILOT_GITHUB_TOKEN` (a
fine-grained PAT with the **Copilot Requests** permission) in the runner's `env:`
allowlist, a pipeline step with `harness: copilot`:

- runs headless in the workspace on the job's prompt,
- streams readable action lines to the job log like the other harnesses,
- records tokens and cost in `usage.json` when the CLI reports them,
- on GHEC with data residency, also reads `GH_HOST` (or `COPILOT_GH_HOST`) from the
  runner environment and authenticates against that host.

Two failure cases:

- **No `COPILOT_GITHUB_TOKEN`.** The step fails before starting the CLI, naming the
  cause and the fix. It must not fall back to the run's `GH_TOKEN`: with a GitHub
  App that token is an installation token without the Copilot Requests permission,
  and a confusing 401 from the Copilot API is a bad first experience.
- **A classic `ghp_` token.** The Copilot CLI rejects it. The step fails with the
  CLI's error surfaced in the log; the docs say up front that only fine-grained
  tokens (`github_pat_`), `gho_` and `ghu_` work.

Existing pipelines and harnesses are untouched.

## Design

### Command

`internal/harness/copilot.go`, registered in the `harnesses` map. Registration
alone covers `Find`, `Names`, agent-file validation, `MACHINIST_HARNESS`
overrides, `docker.harnesses` validation, and local runner `PATH` detection
(`harness.Installed` looks for a program named `copilot`).

```text
copilot --output-format json --no-ask-user --allow-all-tools --allow-all-paths --allow-all-urls --no-auto-update [--model <model>]
```

The prompt arrives on **standard input** (piped input is the CLI's stdin path;
`-p` is not used because it suppresses stdin). Like Codex and agy, the CLI takes
no inline system prompt, so the agent's instructions are prepended to the message:
`System + "\n\n# The task\n\n" + Prompt`.

Flag rationale:

| Flag | Why |
| --- | --- |
| `--output-format json` | JSONL events on stdout, the machine stream the formatter reads |
| `--no-ask-user` | Machinist steps are headless; the agent must not pause for answers |
| `--allow-all-tools`, `--allow-all-paths`, `--allow-all-urls` | Together match `--dangerously-skip-permissions` (claude) and `--dangerously-bypass-approvals-and-sandbox` (codex); the sandbox or host is the boundary. Copilot checks paths and URLs apart from tools, and the control directory (`/work/control`) is outside the workspace, so `--allow-all-tools` alone blocks `review.json` and `merge-gate.json` |
| `--no-auto-update` | Runner images are immutable; a step must not fetch a new CLI |

`--trust-folder` is deliberately **not** used: it loads hooks and MCP servers from
the repository, which is untrusted input.

### Stream format

The CLI's JSONL record schema is not officially published, so the formatter follows
the existing contract: known event types become lines, everything else passes
through unchanged (`eachLine`). Envelope: `{type, data, id, timestamp}`. Known
types (observed in CLI 1.0.x captures):

| Event | Line |
| --- | --- |
| `session.start` | `Copilot started` (model when `selectedModel` is present) |
| `session.model_change` | `Model switched to <newModel>` |
| `assistant.message` | the text; `data.model` records the model |
| `assistant.reasoning` | skipped |
| `tool.execution_start` | `▸ ` action line from `toolName` and `arguments` (shell command, file path, search pattern), reusing `action`-style mapping |
| `tool.execution_complete` | `  failed: …` when `success` is false |
| `session.error`, `error` | `Error: <message>` |
| `result` (terminal, top-level fields) | `Finished in <sessionDurationMs>, <premiumRequests> premium requests` |

Usage, following the same care as the other harnesses:

- Prefer `session.usage_record` / `assistant.usage` buckets (`inputTokens`
  inclusive of cache, `outputTokens` inclusive of reasoning, `cacheReadTokens`,
  `cacheWriteTokens`). These name the same model call as each other; take the
  largest, never the sum.
- Cost: `copilotUsage.totalNanoAiu / 1e9` USD (10⁹ nano AI units = one AI credit =
  $0.01). When no AI-unit report arrives, set `CostUnknown` like Codex.
- Fallback when no usage event arrives at all: sum `assistant.message`
  `data.outputTokens` (output only) and set `CostUnknown`.
- The terminal `result.usage` carries `premiumRequests` and durations but no
  tokens; it never feeds the token count.

### Authentication

Copilot resolves tokens in the order `COPILOT_GITHUB_TOKEN` → `GH_TOKEN` →
`GITHUB_TOKEN`. Every Machinist step already carries the run's `GH_TOKEN`, so the
harness fails closed in `internal/cli/agent.go` (next to the Claude special case):
a `copilot` step with no `COPILOT_GITHUB_TOKEN` exits with

> copilot: set COPILOT_GITHUB_TOKEN in the runner's env: to a fine-grained
> personal access token with the Copilot Requests permission (classic ghp_
> tokens are not supported). Without it Copilot would try the run's GH_TOKEN,
> which is scoped to the repository and cannot make Copilot requests.

`GH_TOKEN` is **not** stripped from the child environment: the agent's shell needs
it for `git` and `gh`. The preflight is enough because a set
`COPILOT_GITHUB_TOKEN` outranks it.

Stored interactive credentials (`copilot login`, the `login: true` runner
pattern) are not supported for headless runs: the runner `env:` allowlist stays
the single documented channel for model credentials.

For GHEC data residency the runner also sets `GH_HOST=<host>` (or
`COPILOT_GH_HOST` to keep `GH_HOST` for `gh` alone). No new Machinist
configuration: these are plain runner `env:` entries.

### Runner kinds

- **Local:** `copilot` on `PATH` is enough; Node 20+ under the hood is the CLI's
  own concern.
- **Docker:** the image needs Node 20+ and the Copilot CLI; otherwise declare
  `docker.harnesses` as today. `HOME` must be writable for `~/.copilot` session
  state.
- **Kubernetes:** the gVisor image likewise ships the CLI. The egress proxy
  defaults allow `api.githubcopilot.com` and the per-plan endpoints
  `api.individual.githubcopilot.com`, `api.business.githubcopilot.com` and
  `api.enterprise.githubcopilot.com`; a data-residency tenant adds its
  enterprise host and its `copilot-api.<subdomain>.ghe.com` endpoint to
  `allowed_hosts`. `/home/agent` is already writable.

### Copilot CLI vs the Copilot SDK

The Copilot SDK (now `github.com/microsoft/copilot-sdk`, with a Go binding whose
default is an in-process native runtime over FFI) drives the same engine. The CLI
won for Machinist:

- the `Harness` contract is argv plus a stdout stream; the SDK needs a new
  execution path inside `machinist agent` that bypasses `harness.Run`;
- Machinist ships one static binary; the SDK's in-process mode requires glibc or
  musl and a per-platform bundler step, and its subprocess mode still needs the
  Node runtime — the image gains Node either way;
- in-process FFI has no crash isolation: a runtime fault kills the step process
  instead of exiting with a code.

The SDK's real advantages (a documented typed protocol, an appendable system
message, explicit-token auth with ambient discovery disabled) are recorded here on
purpose: if the CLI's undocumented JSONL schema ever breaks formatters, swapping
the `copilot` harness engine to the Go SDK means a second execution path in
`machinist agent` beside `harness.Run`, not only a change in `internal/harness`. Tests pin the current schema either way.

### GitHub Enterprise Server (slice 2)

GHES uses a different contract: `COPILOT_PROVIDER_GHES_HOST`,
`COPILOT_PROVIDER_GHES_TOKEN` (a PAT on the instance) and `COPILOT_OFFLINE=true`,
with a one-time admin `ghe-config` model provider on the instance. Slice 2
extends the preflight to accept that trio (all three or fail closed, naming the
missing one) and documents the admin prerequisite. It ships separately because
air-gapped setups and instance-admin prerequisites are a distinct risk.

## Slices

- [x] **1. Copilot harness with GHEC PAT auth.** `internal/harness/copilot.go`
  (command, formatter, usage), registry entry, auth preflight, tests with a fake
  `copilot` replaying recorded JSONL, docs (`docs/factory.md` harness table,
  README supported harnesses, `TERMINOLOGY.md`, runner setup notes for
  `COPILOT_GITHUB_TOKEN` / `GH_HOST`, k8s egress domains), MCP harness list in
  `internal/controlplane/mcp_http.go`.
- [ ] **1a. Live check.** Run the command above against a real Copilot CLI 1.0.x
  with a real token: confirm that stdin without `-p` runs headless (no TUI, no
  folder-trust prompt), that `--output-format json` applies in that mode, and
  that a review agent can write `review.json` to the control directory. Record
  the CLI version here and refresh the recorded JSONL fixture from the capture.
- [ ] **2. GHES offline mode.** Preflight accepts the
  `COPILOT_PROVIDER_GHES_*` + `COPILOT_OFFLINE` trio, tests, docs for the admin
  prerequisite. Depends on slice 1.

## Acceptance checks

1. An agent file with `harness: copilot` produces the command above and the
   prepended system message on stdin; a fake `copilot` script replaying recorded
   JSONL yields readable log lines and the expected `usage.json` (tokens, cost
   from AI units when present, `cost_unknown` otherwise, model recorded).
2. A `copilot` step with no `COPILOT_GITHUB_TOKEN` exits non-zero with the named
   fix and never spawns the CLI (assert in a test with a fake binary on `PATH`
   that records its calls).
3. A runner without `copilot` on `PATH` does not advertise the harness, and the
   engine will not assign a copilot step to it (`engine.HasAll`).
4. Unknown JSONL event types pass through to the log unchanged; a malformed line
   does not stop the formatter.
5. `docker.harnesses: [copilot]` validates; `harness: copilot` in an agent file
   parses; `MACHINIST_HARNESS=copilot` overrides.
6. Slice 2: with only part of the GHES trio set, the step fails naming the
   missing variable; with all three, the CLI is spawned with them intact.

All tests use local fakes and recorded fixtures — no live GitHub, Copilot or
model calls, per PRINCIPLES.md.
