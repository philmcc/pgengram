# ADR 003: several agents, linked projects

Status: accepted (2026-12-23)

## Why

1. Agents should know about a person's other projects, because they are
   often linked.
2. Several agents may work on one project at the same time and should not
   trip over each other.

This relaxes one rule of ADR 001 ("no global retrieval") for one case only:
a personal workspace whose owner switched cross-project reads on.

## Linked projects

Three things stay as they were: an agent login reaches one workspace; every
ordinary call reaches one project; a tool argument never selects a project.

Amended 2026-12-23 for the last point. Antigravity and Grok Build start one
tool server with the app, before any project is open, so its folder says
nothing. There each call names the folder it works in (`project_folder`). It
is accepted only if that agent's own hooks reported a step there within the
last hour. The argument chooses between projects the agent is working in
now; it cannot reach another one. Cost: with two projects open in one app, a
session could name the other's folder.

Two new read-only calls look across the workspace:

- `list_projects`: per project, when it was last active, which agents are in
  it now, the last request (200 characters) and the next step of open work.
- `search_projects`: recorded claims and cases that match a query, each
  labelled with its project. Since migration 012 also the closing messages of
  recent sessions, labelled as unreviewed.

Full session histories, evidence and timelines are not included.

Changed by migration 011: a project showed one last request, so a second session and any question an agent had
left were invisible. `list_projects` now also gives the recent sessions of
each project (14 days, five per project, forty in all) with the last request
and the last 400 characters of the closing message. This lets more recorded
text cross from one project to another: a closing message is written by a
model and may quote what it read. The same owner switch governs it, and it
is still labelled as data. A message is left out once the owner has written
again, so an answered question is not shown as waiting.

A project appears only when all of these hold:

- the workspace is `personal` and its owner ran
  `pgengram workspace cross-project --on` (a restricted workspace cannot be
  switched on: a table constraint refuses it);
- the caller is an agent login on a device that may read shared records;
- the project was enrolled automatically, in the same workspace;
- the caller's own access to it was never revoked.

The calls step through the projects one at a time, pinning each as an
ordinary call does. `_active_scope` admits an ungranted project only while a
transaction-local flag is set, and only for reading. `_resolve_scope`, which
starts every other call, clears the flag. No grant is stored.

## Several agents in one project

`list_activity` returns the sessions that are open and had an event in the
last 30 minutes: agent, computer, branch, last request, files edited in the
last two hours.

Agents are told through hooks, `pgengram notice`:

- **With a prompt:** who else is working here and on what. Repeated only
  when something changed.
- **Before an edit:** if another active session edited the same file, the
  edit is stopped once with the reason, so the agent re-reads the file. The
  same edit then goes through. Once per file and other session, and again
  only for a newer edit more than ten minutes later. Edits of a session that
  has ended on this computer count if they are newer than the asking
  session. A session in another worktree, or on another branch on another
  computer, has its own copy, so it is named with the prompt but does not
  stop an edit. Files outside the repository are ignored.

The hook does not wait for the network before an edit. Agents on one
computer see each other through a small local log written as events are
recorded. For other computers, the sender saves the project's activity in a
local file after each send, and the hook reads that. With a prompt, a file older than a minute is refreshed first, for at
most one second. Any problem means no notice; an agent is never blocked by
a failure.

Checked with real programs before building: Claude Code 2.1 and codex-cli
0.180 both pass on the note and both retry after the stop.

## Limits

- It is advice. Two changes in different files can still break each other.
  Agents working in parallel should each have their own git worktree.
- Files changed by a shell command are not seen, only edit tools.
- Another computer's edits are seen after this computer's next send.
- The two cross-project calls cover the 200 most recently created projects.
- OpenCode is told when a session starts, not later; Grok Build is told at the
  start and before an edit, but not with a prompt.
- An agent in one personal project can read a little about all the others.
  Text recorded in one project can so reach an agent in another; it is
  labelled as data, like every record.
