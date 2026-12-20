# Engineering Spec: Gitea Issues, and replies on pull requests

* **Status:** Done
* **Date:** 2026-12-20
* **Scope:** This fork only, like the [Gitea forge](gitea-forge.md). It builds on
  [job sources](issue-sources.md) and replaces slice 6's Gitea Issues source.
* **Tracking:** The [slices](#slices) checklist below. Each PR ticks its slice.

## Problem

Two things a person expects to work do nothing today.

1. **A Gitea issue never starts a job.** The GitHub Issues source talks only to
   `api.github.com`, and on Gitea the control plane refuses to start with `github_issues`
   set. A person on Gitea can start work only from the web app, the run API or Linear.
2. **A pull request cannot be sent back with feedback.** When the merge gate holds a pull
   request for review (for example, an architectural change), the job ends and waits for a
   person. That person can merge it, close it, push commits themselves, or rerun the job.
   A rerun carries no message, so the agent never sees what the reviewer wanted. Replies
   resume a job only on the issue it came from, so a job started from the web app has no
   way to take feedback at all.

## Outcome

**Gitea Issues.** With `forge.kind: gitea` and `github_issues.allowed_users` set, a person
in `allowed_users` adds the `machinist` label to an issue on a watched repository. Within one
poll:

- a job starts, and Machinist comments on the issue that it is working on it,
- the issue gets the pull request's link,
- the issue closes once the pull request merges.

A comment on the issue from someone in `allowed_users`, left after the job started, runs the
job again on the same branch. This is the GitHub Issues source's behavior
([docs/github-issues.md](../github-issues.md)), with Gitea's API underneath.

**Replies on pull requests.** With `github.pr_reply_users` set, a comment or review on a
job's open pull request by someone in that list runs the job again on the same branch, with
the feedback added to the job's log. The agent pushes to the same branch, so the same pull
request updates, and the merge gate judges the new head. This works on GitHub and on Gitea,
whatever the job's source.

Failure cases:

- **The label is added by someone not in `allowed_users`.** No job starts. The control plane
  logs who added it, the same as GitHub Issues.
- **A comment by someone not in the list** (an issue reply or a pull request reply). Nothing
  runs, and the control plane logs that the comment was ignored and who wrote it.
- **A reply while the job is running.** It waits, with every reply after it, and the next run
  gets all of them, the same as issue replies today.
- **An approving review.** It never runs the job, even with a comment, because approving
  means the reviewer is done.

## What the Gitea API showed

Checked against Gitea 28.5 in a container, with a write-only bot user. Each point changes
the design.

- **Who added a label.** `GET /repos/{r}/issues/{n}/timeline` has a `label` event for each
  change, with `user`, `label.name` and `body` `"1"` for added or `""` for removed. Several
  events can share one second, so the order is the list's order, not `created_at`.
  Re-adding a label the issue already has records nothing. The timeline's `X-Total-Count`
  is the size of the page, not of the timeline, so it is read until a page comes back
  empty. Trusting the header stopped after 50 events, and named whoever added the label
  before a later removal.
- **Only writers can label.** A user without write access gets HTTP 403 when labelling, so a
  label event's author always had write access when they added it.
- **No permission check for a bot.** `GET /repos/{r}/collaborators/{u}/permission` answers
  only admins, repository admins and the user themselves. A write-only bot cannot ask
  whether a commenter has write access, so replies need an explicit allowlist. Anyone who
  can read a public repository can comment on it.
- **Comments.** `GET /repos/{r}/issues/comments?since=` lists the conversation comments of
  every issue and pull request in the repository. An issue's comment has `issue_url` and an
  empty `pull_request_url`, and a pull request's comment has it the other way round.
  `since` is inclusive and whole seconds, and `since` and `before` match a comment's last
  edit, not its creation. An HTML comment in a body, such as
  `<!-- machinist -->`, comes back unchanged.
- **Reviews are separate.** That list leaves out review bodies and inline comments. They come
  from `GET /repos/{r}/pulls/{n}/reviews` (`state` is `APPROVED`, `REQUEST_CHANGES` or
  `COMMENT`, with `body` and `submitted_at`) and
  `GET /repos/{r}/pulls/{n}/reviews/{id}/comments` (`path`, `position`, `body`).
- **Issue updates.** A comment moves the issue's `updated_at`, and the issue list's `since`
  filters on it, so a labeled issue with new comments is listed again. Assignments already
  ignore an issue whose job exists.

## Design

### Gitea Issues

- **Config.** Keep the `github_issues` section on Gitea, rather than add a `gitea_issues`
  one. An install has one forge, and the section means "the forge's issues". This keeps the
  config, settings, setup and reload code shared, and upstream merges smaller. User-facing
  copy names the forge: Setup and Settings say "Gitea Issues", and the error for an invalid
  login says "Gitea login". `forge.kind: gitea` stops refusing `github_issues`. The section
  still refuses `github.app`, which Gitea already rejects.
- **Tracker.** `internal/sources/gitea_issues.go` implements `sources.Tracker` as
  `GiteaIssues`, with `Name()` `gitea`. Jobs get the source `gitea`, keys `gitea:owner/repo#N`,
  and the web app shows a source mark for it. It reaches Gitea through exported issue methods
  on `forge/gitea`'s client, so it shares its sign-in, pagination, base URL checks and error
  kinds. A rate limit maps to `sources.ErrRateLimited`.

  | Tracker call | Gitea API |
  | --- | --- |
  | `Assignments` | `GET /repos/{r}/issues?state=open&type=issues&labels=L&since=…`, then the timeline's last `label` event for L gives the actor. A removed label or an unreadable timeline gives no actor, which fails closed |
  | `Start` | Reopen if closed, add L and the in-progress label by ID, then comment |
  | `Replies` | `GET /repos/{r}/issues/comments?since=…`, keeping comments on open issues that carry L and dropping any with the marker |
  | `Return`, `Fail` | Remove the in-progress label, then comment |
  | `Finish` | Remove both labels, `PATCH` `state: closed`, then comment |
  | `States` | `GET /repos/{r}/issues/{n}`: open, and carrying L |
- **Our own comments.** Every comment the tracker posts ends with `<!-- machinist -->`, and
  `Replies` drops comments containing it, as GitHub Issues does. The bot's login is not used
  for this, because on GitHub `GH_TOKEN` can be an allowed user's own token.
- **Cursors.** `since` is inclusive at whole seconds. Issues and comments at exactly the
  cursor are dropped, as GitHub Issues drops them, so an ignored issue is not read again on
  every poll.

### Replies on pull requests

- **Who.** `github.pr_reply_users` is a list of forge logins, compared without case. It may
  not name `github.handle` or an app (`name[bot]`). It is off when empty, and it is its own setting rather than `github_issues.allowed_users`: a person
  may turn on one without the other, and a pull request is open to more commenters than a
  labeled issue. On Gitea it is the only check, because the bot cannot read permissions.
- **What counts.** Everything below is from a listed login and after the job's watermark:
  - a conversation comment on the pull request,
  - a submitted review in state "changes requested" or "commented", with its body and its
    inline comments, which keep their file and line.

  Machinist leaves out:
  - approving, dismissed and pending reviews, and the inline comments submitted with them,
  - comments with the marker,
  - conversation comments a forge reports hidden (GitHub's REST API does not say which
    inline comments are hidden, so those count),
  - empty bodies.

  A reply left later in an inline thread counts, whatever the review that opened the
  thread decided. GitHub makes such a reply a review of its own. Gitea may hang it from the
  thread's first review, so Gitea counts an inline comment left after its review was
  submitted.
- **Our own comments.** `machinist merge` adds `<!-- machinist -->` to the gate verdict, the
  only pull request comment Machinist posts (the watcher writes to the job's log, not the
  pull request). `forge.Marker` and `forge.Mark` hold the marker, shared with the issue
  sources. A comment with the marker is never a reply.
- **Forge.** `forge.Forge` gains `Feedback(ctx, repository, number, since)`. It returns
  neutral items with an ID, the author, the kind (comment, review, inline), the body, the
  path and line for inline comments, and the time. `Feedback` itself leaves out what the list
  above leaves out, except logins, so a caller cannot forget the marker. `since` counts from
  its whole second, because forges keep whole seconds: a cursor of 10:00:00.6 still reads
  a comment stored as 10:00:00. The reply key keeps one comment from running a job twice. An inline
  comment counts from its review's submission when that is later, since a forge dates a
  comment drafted in a pending review from the draft. GitHub reads
  - `issues/{n}/comments`, leaving out those `gh pr view` reports minimized,
  - `pulls/{n}/reviews`,
  - `pulls/{n}/comments`, keeping those whose review is listed and counts.

  The REST API names an app `name[bot]`. `gh pr view` names it `name`, which an allowlist
  could take for a person of that login, so it supplies only which comments are hidden,
  matched by node ID. Gitea reads the three calls above, and one per review with inline
  comments. `forgetest.Contract` covers the fake and Gitea; GitHub, reached through `gh`,
  is tested against a fake `gh`.
- **Where it runs.** `engine.checkPR` already reads every job's open pull request each
  `PRInterval`. After it reconciles the pull request's state, for a job that has ended
  (not `working` or `waiting`) and whose pull request is still open, it reads the feedback
  and calls `Store.Reply`. That is the same entry point issue replies use, so the agent sees
  the feedback the same way, and the job's touches count a reply.
- **Watermark.** Each job keeps a cursor (`Store.Cursor("pr-replies", jobID)`). It starts at
  the later of the pull request's opening and when `pr_reply_users` was last turned on, so
  turning it on never replays old discussion. While the list is empty, the cursors are
  dropped, so turning it off and on again does not replay what was said meanwhile. A restart
  with the list on keeps them, so feedback left while the control plane was down counts. Each
  reply's key is `pr-reply:<forge>:<repo>#<number>:<id>`, so one comment runs the job once. A
  job that is running keeps its cursor until it ends, so feedback left during a run goes into
  the next one.
- **Reading it into the prompt.** Each item becomes one comment in the job's log, with the
  reviewer's login and, for an inline comment, `path:line`. The next run's prompt already
  includes the log's replies.
- **Limits.**
  - A job runs at most once per look, however many replies it has.
  - A reply resets the job's `github.steward_retries`, as every rerun does, because a person
    asked for the run.
  - A pull request a person has pushed to is still eligible, because the reviewer is asking
    Machinist to continue.
  - Feedback costs three or four forge calls a pull request (GitHub: comments, hidden
    comments, reviews, inline comments; Gitea: comments, reviews, and one call per review
    with inline comments). `FindPR` already reports when the pull request last changed, and
    a comment or review moves that on both forges, so feedback is read only for a pull
    request that changed since the job's cursor. A pull request waiting on checks is
    skipped, because its job is still shipping.

## Security

- A comment can be edited after it is left, by its author or by someone with the rights to
  edit others' comments. `Feedback` reads the text as it stands when the look reads it,
  under the original author's login. SECURITY.md gains a line on this with slice 3.
- Issue and comment text steers the agent. That is already true of issue replies. Both
  allowlists limit who can send work. They don't limit what the text says. The limits stay
  the bot's permissions and branch protection.
- `pr_reply_users` is a separate opt-in, and a forge login must match exactly (without case).
  A login rename on the forge needs the setting updated.
- SECURITY.md gains a line: on Gitea there is no write-access check, so the allowlist is the
  whole gate for replies.

## Slices

Each slice is one PR that passes `just check`.

- [x] **1. Gitea Issues source.**
  - `GiteaIssues` tracker and its `httptest` fake. Wire it from config on Gitea, and drop
    the startup refusal.
  - The `gitea` source's name and mark in the web app. A tracker's name is already its jobs'
    source, so the store and the filter need nothing.
  - Setup shows a **Gitea Issues** check, on or off, as it does for GitHub Issues. Settings
    names the forge.
  - Docs: `docs/gitea.md`, `docs/github-issues.md` (a Gitea note), `docs/configuration.md`.
  - *Accept:* tests show a label from an allowed user starts one job and one from anyone
    else starts none, a removed label fails closed, and the tracker's own comments are never
    replies. Against a real Gitea: label, start comment, pull request link, reply rerun and
    close on merge.
  - Done: `forge/gitea` gained issue calls outside `forge.Forge`, used by `GiteaIssues`.
    `TestTrackerOnARealGitea` runs them against a real server. Against Gitea 28.5, with the
    control plane polling it:
    - a label from an allowed user, added later or while opening the issue, started one job,
      with the in-progress label and the start comment,
    - a label from a writer not in `allowed_users` was ignored and logged once,
    - a reply from an allowed user ran the cancelled job again, and one from anyone else was
      logged and ignored.
  - No runner ran, so the pull request link and closing on merge are covered by unit tests,
    over the same calls the live test made.
  - An issue updated exactly at the cursor is dropped, as GitHub Issues drops it. Gitea's
    `since` counts its own second, so otherwise an ignored issue was listed on every poll.
  - Known limit: when more than 1000 comments arrive in one poll, the poller narrows the
    window. A reply created in a narrowed window but edited after it is then missed, because
    Gitea's window matches the edit. Filtering on the edit time instead would log an edited,
    ignored comment on every poll.
- [x] **2. Pull request feedback from the forge.**
  - `forge.Feedback` on GitHub, Gitea and `forgetest`, with contract tests.
  - The marker on every pull request comment Machinist posts.
  - *Accept:* the contract covers each kind, approvals skipped, hidden comments skipped and
    `since`. `TestContractOnARealGitea` passes.
  - Done: the contract checks comments and an inclusive `since`. It cannot submit a review,
    so each forge's own test covers the kinds, approvals, dismissed and pending reviews,
    hidden comments and deleted accounts. Against Gitea 28.5, `TestContractOnARealGitea`
    and the new `TestFeedbackOnARealGitea` pass: a second user's "changes requested" review
    and its inline comment come back, and their approval and its inline comment do not.
    Read-only against a real GitHub pull request, Feedback returned an app's comment,
    review and inline comment, and a person's reply in the thread, with paths and lines.
  - The merge gate's duplicate check compares the marked verdict, so a verdict without a
    head commit is still posted once.
- [x] **3. Replies on pull requests resume the job.**
  - `github.pr_reply_users` (config, reload, Settings), and the watermark and reply in
    `engine.checkPR`.
  - Docs: `docs/factory.md` (beside PR Steward), `docs/configuration.md`, SECURITY.md.
  - *Accept:* engine tests show that a listed reviewer's comment runs an ended job once,
    feedback during a run waits for the next, an unlisted login and an approval run nothing,
    and old comments are not replayed. End to end on Gitea: a held pull request gets "rename
    X", and the same pull request updates.
  - Done: `engine.replyOnPR`, called from `checkPR` for a job that has ended (held, failed or
    cancelled) with its pull request open and no watch on its checks. `github.handle` can't
    be listed, and its feedback is ignored anyway, so an agent's own comment cannot rerun
    its job. Ignored feedback is logged once per control plane process, and so is a reply that
    waits for another run. One look gathers every reply into one rerun, whose touch is the
    reviewer's, or the forge's when several people replied.
  - End to end against Gitea 28.5, with a local runner on a shell-only pipeline that opens a
    pull request and holds it for review:
    - `other`'s comment was logged once and ignored, and their approval did nothing,
    - `owner`'s review and its inline comment were added to the log, with file and line, and
      ran the job again,
    - the run pushed a second commit to the same pull request, and the gate held it again,
      with a marked verdict,
    - later looks read the same feedback and ran nothing.

## Decisions

- **Any comment, not only a mention.** Decided 2026-12-20. Any comment from a listed
  reviewer runs the job, like issue replies, so a "thanks" runs it too. Requiring `@<bot>`
  or `/machinist` would avoid that, at the cost of something a person must remember.
  Revisit after use.
