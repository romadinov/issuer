---
name: issuer
description: Work with issuer, the team's issue and backlog tracker (https://issuer.mb.mesangebleue.io) built for Claude Code sessions — find the project for the current repository, list the backlog, file issues, take the next delegated issue, comment, and finish with a summary and commits. Use when the user says "file an issue", "add this to the backlog", "what's next", "work on the next issue", "work on ISS-12", "what's in the backlog", "mark it done", mentions issuer or an issue id like ISS-12, or when you notice a problem outside the task that should be recorded rather than fixed silently.
---

# issuer

The tracker holds projects; each project has issues named KEY-number (ISS-12) and lists the git
repositories it covers. Two ways in, same data and same sign-in:

- **MCP tools** (server `issuer`): `find_project`, `list_issues`, `get_issue`, `create_issue`,
  `update_issue`, `next_issue`, `claim_issue`, `add_comment`, `add_link`, `finish_issue`,
  `release_issue`. Prefer these when they are connected.
- **CLI** `issuer`, when the MCP server is not connected. It finds the project from the git remote of
  the current directory. `issuer --help` lists everything.

If neither works, tell the user: `claude mcp add --transport http --scope user issuer
https://issuer.mb.mesangebleue.io/mcp`, or `curl -fsSL https://issuer.mb.mesangebleue.io/install.sh | sh`
then `issuer login`.

## Which project

`find_project` with the output of `git remote get-url origin` (CLI: `issuer project`). If no project
covers the repository, ask the user which one it belongs to and link it (`link_repo`, or
`issuer link KEY`); do not guess and do not create a project unasked.

## Statuses

`triage` (filed, nobody accepted it) → `backlog` → `todo` (ready to start) → `in_progress` →
`in_review` → `done`; `canceled`. Priority: urgent, high, medium, low, none. `delegate` means the
team is happy for a Claude Code session to pick the issue up.

## Working an issue

1. **Take it.** "What's next" / "work on the next issue": `next_issue` (CLI `issuer next`). It returns
   the first delegated, unclaimed, unblocked issue in Todo and claims it for this session. A named
   issue: `claim_issue` (CLI `issuer start ISS-12`). A claim by another session is refused: pick
   another issue or ask the user; take it over with force only when the user says that session is gone.
2. **Read all of it**, comments included, before starting. If it is unclear, or blocked by an open
   issue, comment with the question and ask the user. Do not guess at the intent.
3. **While working**, comment on decisions and findings a later reader needs. Not a running diary.
4. **Finish** only when the work is done and checked: `finish_issue` with a summary of what changed
   and how it was verified, plus the commits and the pull request (CLI: `issuer done ISS-12 "summary"`,
   which links HEAD). Use `in_review` (`--review`) when a person still has to review or merge.
5. **Stopping early**: `release_issue` with a comment saying where you got to and what is left.
   Never leave an issue claimed and In Progress when the session is not working on it.

## Filing an issue

- Search first (`list_issues` with `query`, CLI `issuer -q "words"`) so you do not file a duplicate.
- Title: the defect or the outcome, short and specific. Description: what is wrong or wanted, where
  (files, URLs, commands, the exact error text), and what done looks like. Write it so a session with
  no other context could do the work.
- The user asked you to file it: use the status they imply; default `backlog`. Set `delegate` only
  when they say a Claude session may take it.
- You noticed it yourself, outside the task: file it as `triage`, tell the user you did, and carry on
  with the task. Do not fix unrelated problems silently and do not let them pass unrecorded.
- Split work with `parent` (sub-issues) and order it with `blocked_by`.
- Never put secrets (passwords, keys, tokens) in an issue or a comment.

## Mention issues where the work is

Put the issue id in the branch name or the commit message (`ISS-12: …`) when the repository's own
conventions allow it, so the link can be followed in both directions.
