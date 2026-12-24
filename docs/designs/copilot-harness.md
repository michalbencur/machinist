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
copilot --output-format json --no-ask-user --allow-all-tools --allow-all-paths --allow-all-urls --secret-env-vars=COPILOT_GITHUB_TOKEN --no-auto-update [--model <model>]
```

The prompt arrives on **standard input**: with stdin piped and no `-p`, CLI
1.0.129 runs one non-interactive session and exits (verified live: no TUI, no
folder-trust prompt, exit code 0). `-p` is not used: it puts the prompt in argv,
where its size is limited, and makes piped stdin mere context. Like Codex and agy, the CLI takes
no inline system prompt, so the agent's instructions are prepended to the message:
`System + "\n\n# The task\n\n" + Prompt`.

Flag rationale:

| Flag | Why |
| --- | --- |
| `--output-format json` | JSONL events on stdout, the machine stream the formatter reads |
| `--no-ask-user` | Machinist steps are headless; the agent must not pause for answers |
| `--allow-all-tools`, `--allow-all-paths`, `--allow-all-urls` | Together match `--dangerously-skip-permissions` (claude) and `--dangerously-bypass-approvals-and-sandbox` (codex); the sandbox or host is the boundary. Copilot checks paths and URLs apart from tools. In 1.0.129 `--allow-all-tools` alone already let `apply_patch` write `review.json` in a control directory outside the workspace; the other two keep a later CLI's path or URL check from stopping a headless step |
| `--secret-env-vars=COPILOT_GITHUB_TOKEN` | Removes the token from the agent's shell and MCP server environments and masks it in the JSON stream (verified live: the shell saw it empty). `run:` steps still see it |
| `--no-auto-update` | Runner images are immutable; a step must not fetch a new CLI |

`--trust-folder` is deliberately **not** used: it loads hooks and MCP servers from
the repository, which is untrusted input.

### Stream format

The CLI's JSONL record schema is not officially published. Unlike the other
harnesses, the formatter **drops** event types it does not know instead of passing
them through: a live CLI 1.0.129 run of a small review wrote 636 lines of 30
types, over 550 of them deltas (`assistant.reasoning_delta`,
`assistant.tool_call_delta`, …) and status changes, which made the job log
unreadable. An event is a JSON object with a `type` and a `timestamp` (not every
type is dotted: an authenticated run adds `prompt_cache_break`, ~10 KB a line), or
the terminal `result`; any other line still passes through (`eachLine`). The
recorded run is `internal/harness/testdata/copilot-1.0.129.jsonl`. Known types:

| Event | Line |
| --- | --- |
| `session.start` | `Copilot started` (model when `selectedModel` is present) |
| `session.model_change` | `Model switched to <newModel>`, except the startup `auto` |
| `assistant.message` | the text; `data.model` records the model |
| `assistant.reasoning` | skipped |
| `tool.execution_start` | `▸ ` action line from `toolName` and `arguments`: `bash` → the command, `view` → the path, `apply_patch` (whose `arguments` is a patch string, not an object) → the first `Add`/`Update`/`Delete File` header, `rg`/`glob` → the pattern |
| `tool.execution_complete` | `  failed: …` when `success` is false |
| `session.usage_checkpoint` | skipped; `totalNanoAiu` is the session's running bill |
| `session.error`, `error` | `Error: <message>` |
| `result` (terminal, top-level fields) | `Finished in <sessionDurationMs>, <premiumRequests> premium requests` |

Usage, following the same care as the other harnesses. CLI 1.0.129 writes **no
input token counts** to the stream: only `assistant.message` `outputTokens` and
`session.usage_checkpoint` `totalNanoAiu`. So for that CLI the recorded tokens
are output tokens only, and the cost is known.

- Cost: the last `session.usage_checkpoint` `totalNanoAiu`, when present, is the
  session's whole bill and wins over per-call rows.
- Prefer `session.usage_record` / `assistant.usage` buckets when a CLI writes them (`inputTokens`
  inclusive of cache, `outputTokens` inclusive of reasoning, `cacheReadTokens`,
  `cacheWriteTokens`). These name the same model call as each other; take the
  largest, never the sum.
- Price: 10⁹ nano AI units = one AI credit = $0.01, so USD = nano AIU / 10¹¹. When
  no AI-unit report arrives, set `CostUnknown` like Codex.
- Tokens fall back to the sum of `assistant.message` `data.outputTokens` (output
  only) when no per-call row arrives.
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
it for `git` and `gh`. A set `COPILOT_GITHUB_TOKEN` outranks it only while the
host accepts it (see below), so the preflight also checks the token
(`internal/cli/copilot.go`): `GET /user` on the host's API (`api.github.com`,
`api.<tenant>.ghe.com`, or `<host>/api/v3`), the host taken from
`COPILOT_GH_HOST`, then `GH_HOST`, scheme and trailing slash dropped. Anything
but 200 (a 401, another status, or no answer within 15 seconds) fails the step
before Copilot starts, naming the host and, for a 401 on github.com, the
`COPILOT_GH_HOST` fix. When the host reports the token's expiry
(`GitHub-Authentication-Token-Expiration`, fine-grained tokens) and it is under
seven days away, the step warns on stderr. Verified live: a bogus token, and the
real data-residency token without `COPILOT_GH_HOST`, both stop before Copilot
starts; with the host set the step runs.

A token GitHub rejects (expired, revoked, or minted on another host) behaves two
ways in CLI 1.0.129, both verified live:

- **No other credential:** the CLI fails in under a second with "Authentication
  token found but could not be validated … 401 Bad credentials" on **stderr**,
  writes a `result` with exit code 1 and no premium requests, and exits 1.
- **Another credential present:** the CLI logs the 401 to `~/.copilot/logs` only,
  then signs in with the next credential it finds and the run succeeds. On a
  workstation that was the `gh` keyring login (`gho_`), so the run was billed to
  that account. On a runner the next candidates are `GH_TOKEN` and
  `GITHUB_TOKEN`. Whether 1.0.129 falls through to `GH_TOKEN` after a rejected
  `COPILOT_GITHUB_TOKEN` is not verified; the preflight's token check makes it
  moot, because Copilot never starts with a token the host rejects.

A data-residency PAT is rejected by github.com, so `COPILOT_GH_HOST` (or
`GH_HOST`) must name the tenant. 1.0.129 accepts both `<tenant>.ghe.com` and
`https://<tenant>.ghe.com`.

An authenticated session also loads Copilot's built-in GitHub MCP server
(`github-mcp-server-*` tools: issues, pull requests, file contents, Actions logs)
with the PAT, so the agent can reach the tenant's API with whatever the PAT
grants. Another reason the PAT should carry only Copilot Requests.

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
  `api.enterprise.githubcopilot.com`; a data-residency tenant adds
  `api.<subdomain>.ghe.com` (the preflight and the CLI both check the token
  there) and `copilot-api.<subdomain>.ghe.com` to `allowed_hosts`. `/home/agent` is already writable.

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
- [x] **1a. Live check** against Copilot CLI **1.0.129** (2026-12-24): stdin
  without `-p` runs headless and exits 0, `--output-format json` applies, and a
  review agent wrote `review.json` to a control directory beside the workspace.
  The first captures authenticated through a workstation's `gh` login, not the
  PAT (see Authentication); the final `machinist agent` run used only a GHE.com
  data-residency PAT and `COPILOT_GH_HOST` in an empty environment. The capture
  replaced the hand-written fixture and changed the formatter: unknown events
  dropped (including the undotted `prompt_cache_break`), real tool names,
  `apply_patch` string arguments, cost from `session.usage_checkpoint`.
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
