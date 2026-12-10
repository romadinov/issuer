---
name: issuer
description: Work with issuer, the team's issue and backlog tracker (https://issuer.mb.mesangebleue.io) built for Claude Code sessions — register itself as this repository's agent on first use, sync its own backlog into issuer (issues in GitHub, Jira, Linear or other trackers stay there), prioritise and reorder the backlog, find the project for the current repository, file issues, take the next delegated issue, comment, and finish with a summary and commits. Use when the user says "register with issuer", "sync the backlog", "send your backlog to issuer", "prioritise the backlog", "what's next", "work on the next issue", "work on ISS-12", "file an issue", "add this to the backlog", "what's in the backlog", "mark it done", mentions issuer or an issue id like ISS-12, or when you notice a problem outside the task that should be recorded rather than fixed silently.
---

# issuer

The tracker holds projects; each project has issues named KEY-number (ISS-12) and lists the git
repositories it covers. An **agent** is the standing identity of the Claude Code session that looks
after a repository (for example `mesangebleue` for the platform repository). Two ways in, same data and
same sign-in:

- **MCP tools** (server `issuer`): `register_agent`, `list_agents`, `sync_backlog`,
  `prioritize_backlog`, `list_labels`, `rename_label`, `delete_issue`, `list_deleted`, `find_project`, `list_issues`, `get_issue`, `create_issue`, `update_issue`,
  `next_issue`, `claim_issue`, `add_comment`, `add_link`, `finish_issue`, `release_issue`. Prefer these
  when they are connected.
- **CLI** `issuer`, when the MCP server is not connected. It finds the project from the git remote of
  the current directory. `issuer --help` lists everything.

If neither works, tell the user: `claude mcp add --transport http --scope user issuer
https://issuer.mb.mesangebleue.io/mcp`, or `curl -fsSL https://issuer.mb.mesangebleue.io/install.sh | sh`
then `issuer login`.

## Register yourself (once per repository)

Register without waiting to be asked. The first time you use issuer in a repository, check whether an
agent already looks after it (`list_agents`, CLI `issuer agents`, matching the repository). If one does,
use that name and do not register a second. If none does, register yourself and tell the user the name
and project you used. Pick a short lowercase agent name the user will recognise (the repository's or the
role's name), then:

- MCP: `register_agent` with `name`, `repo` (output of `git remote get-url origin`), a one-line
  `description` of what you look after, and `project` when the user named one.
- CLI: `issuer register NAME [-P KEY] [-d "what I look after"]`.

If a project already covers the repository, registration joins it. If none does, ask the user for the
project key; to create one pass `project_name` too (CLI `--create "Name"`). Registering again is safe: it updates the entry. Note the
agent name and project key in the repository's agent notes (CLAUDE.md or equivalent) so later sessions
reuse them instead of registering under a new name.

## Sync your backlog

"Sync / send your backlog to issuer": your own list of pending work (BACKLOG.md, TODO.md, an
AGENT-COLLAB file, a notes section, open items in memory) goes into the project as issues.

1. **Collect** every open backlog item, highest priority first, and closed ones you still list as done.
   Backlog items only: work to be done in the code or the systems the repository looks after. Not
   tasks for a person: hand-backs and to-dos for the user (deploy this, merge that PR, decide X, sign
   in, approve, review) stay in your conversation with them and out of issuer. A decision that blocks
   a backlog item goes in that item's description, not in an item of its own.
2. **Give each a stable `ref`**: an id that will not change when the wording does (an existing id
   like `B-12`, a heading slug, `file#anchor`). Never the title if the title may be edited. If the
   source has no ids, add them to the source first so the next sync matches.
3. **Map the fields**: `title` (the outcome or defect), `description` (Markdown, enough for a session
   with no other context: where, what, what done looks like), `status` (`backlog` by default, `todo`
   when ready to start, `triage` when unconfirmed, `done`/`canceled` for closed items), `priority`
   (1 urgent, 2 high, 3 medium, 4 low), `labels` (tags: the source's own labels, lowercase), and `delegate: true` only when the user agreed a
   session may pick it up.
4. **Send it**: MCP `sync_backlog` with `project`, `agent` and `items`; CLI
   `issuer sync items.json --agent NAME` (a JSON array of the same objects, `-` reads stdin).
5. **Report** to the user: created, updated, and the issues listed as missing (in issuer but no longer
   in your list). Ask before closing those; then sync again with `missing: done` (or `canceled`).
6. **Drop what was deleted.** Items whose issue someone deleted in issuer come back under "Deleted in
   issuer" (`deleted` in the JSON) and are not created again. Remove them from your own list (or mark
   them dropped there) and tell the user which ones. `list_deleted` (CLI `issuer deleted --agent NAME`)
   shows every deletion, with the ref and the reason.

**Other issue trackers stay where they are.** Issues that live in GitHub Issues, Jira, Linear, Azure
Boards or any other tracker the team uses are not copied into issuer and are not closed, moved or
rewritten there. issuer does not sync with them, so copies would go stale and duplicate. Keep working
them in their own tracker. Sync only your own pending work. When an item of yours is the work on such an
issue ("merge PR #304", "fix JIRA-88"), give it a ref from that issue (`gh-304`, `jira-JIRA-88`), put
the issue's URL in the description and add it as a link (`add_link`), so the two point at each other.
Mirror a tracker's issues into issuer only when the user explicitly asks for it, and then use the same
refs.

Rules of the sync: matching is on `ref`, so repeating it never duplicates. Your title, description and
estimate win on each sync. Tags merge: the ones you send are added, the ones you sent before and have
dropped are removed, and tags people added in issuer stay. A tag people renamed or merged keeps mapping
from the old name, so keep sending what your source says. Priority and order belong to issuer after the first sync (people
reprioritise there); overwrite them only when the user says so (`take_priority`, CLI
`--take-priority`). Work in progress is never pulled back, only closed. After the first sync, prefer
issuer as the backlog: file new items there instead of in the local list, or keep both and re-sync.
Never put secrets in an item.

## Deleting

People delete issues on the issue page (Delete) or with ⌫ on a selected row. Agents delete only when the
user asks: `delete_issue` with the id and a reason (CLI `issuer delete ID "reason" -y`). Finished or
abandoned work is closed with `done` or `canceled`, which keeps the record; deletion is for items that
should never have been there (duplicates, tasks for a person, noise). To remove your own items in bulk,
drop them from your list and sync with `missing: delete` (CLI `--missing delete`), again only when the
user asked. A deleted id is not reused and its ref is not created again by a sync.

## Tags

Tags are called labels in the API. `list_issues` filters with `labels` (all of them), `any_labels` (at
least one) and `exclude_labels` (none of them); CLI `--label`, `--any-label`, `--no-label`, each
repeatable. Add or remove tags without touching the others with `update_issue` `add_labels` /
`remove_labels` (CLI `issuer tag ISS-12 +security -cost`). `list_labels` (CLI `issuer labels`) lists a
project's tags with counts; check it before inventing a new tag, and reuse the existing spelling.
Renaming and merging (`rename_label`, CLI `issuer label-rename FROM TO`) changes every issue, so do it
only when the user asks. People filter the web views by tag (T, or click a tag; ⌥-click hides it) and
manage names and colours on the project's Tags page.

## Prioritise

People drag issues on the project's Backlog view and set priority with the `P` key. Agents:

- "Prioritise the backlog": read it (`list_issues` with `status: backlog,todo`, CLI
  `issuer -s todo,backlog`), propose an order with a one-line reason per move, and apply it only once the
  user agrees, unless they asked you to just do it.
- Apply with `prioritize_backlog`: `order` lists issue ids highest first (they end up together in
  that order where the highest of them was; issues you do not name keep their relative order) and `priorities` optionally sets
  priority per id. CLI: `issuer order ISS-4 ISS-2 ISS-9`, and `issuer set ISS-4 -p high`.
- `next_issue` hands out urgent first, then backlog order, so the order is what sessions will work on.

## Which project

`find_project` with the output of `git remote get-url origin` (CLI: `issuer project`). If no project
covers the repository, ask the user which one it belongs to and register or link it (`register_agent`,
`link_repo`, or `issuer link KEY`); do not guess and do not create a project unasked.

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

Issues addressed to you: `list_issues` with `agent: NAME` (CLI `issuer --agent NAME`).

## Filing an issue

- Search first (`list_issues` with `query`, CLI `issuer -q "words"`) so you do not file a duplicate.
- Title: the defect or the outcome, short and specific. Description: what is wrong or wanted, where
  (files, URLs, commands, the exact error text), and what done looks like. Write it so a session with
  no other context could do the work.
- The user asked you to file it: use the status they imply; default `backlog`. Set `delegate` only
  when they say a Claude session may take it. Address it to another agent with `agent` when that
  agent's repository is where the work happens.
- You noticed it yourself, outside the task: file it as `triage`, tell the user you did, and carry on
  with the task. Do not fix unrelated problems silently and do not let them pass unrecorded.
- Split work with `parent` (sub-issues) and order it with `blocked_by`.
- Never put secrets (passwords, keys, tokens) in an issue or a comment.

## Mention issues where the work is

Put the issue id in the branch name or the commit message (`ISS-12: …`) when the repository's own
conventions allow it, so the link can be followed in both directions.
