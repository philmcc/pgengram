# ADR 002: Automatic capture

Status: accepted (2026-12-22). Changes ADR 001 only where listed here.

## Why

With ADR 001 alone, pgengram only stored what an agent chose to write down,
and only worked in a folder someone had bound by hand. The aim here is memory
that is set up once per coding agent and then records what that agent does,
in every project, without being asked.

## Decision

1. **Agent logins.** Beside the per-project login of ADR 001 there is an
   agent login: one coding agent on one computer, for every automatically
   enrolled project of **one** workspace. It has no project of its own. Each
   API call names a project; the database pins that project for the
   transaction and the access rules accept it only when it is in the login's
   workspace, was enrolled automatically, and the login holds a live grant on
   it. Projects created by the owner (`explicit`) stay out of reach.
2. **The checkout selects the project.** A project is found by a SHA-256 key
   of the normalised remote and first commit (`git:`), or of the device and
   first commit (`gitlocal:`), or of the device and folder (`dir:`). Paths
   and remote addresses do not leave the computer. An agent login may create
   at most 50 projects a day.
3. **Capture is a local queue.** The agent's hooks run `pgengram record`,
   which filters secrets, shortens paths and appends to a private queue. It
   opens no network connection and never fails the agent. A short-lived
   `pgengram flush` sends the queue. There is no permanent service.
4. **What is stored.** Prompts, tool names, shell commands, the first and
   last lines of a failure, edited file paths and line counts, and the
   agent's closing message of a turn. Never: transcripts, file contents,
   command output of successful commands, tool results.
5. **The runtime never deletes.** Retention (90 days by default) is a filter
   at read time. The owner removes old rows with `pgengram events prune`.
6. **Summarising by a model is allowed in one form.** `pgengram extract`
   asks the same agent that recorded a session, without tools, to list
   decisions, facts, ruled-out explanations and preferences. Each becomes an
   ordinary claim in status `proposed` with origin `extracted`. It is
   labelled, ranks below recorded claims, and stops being returned after 90
   days unless someone revises it. pgengram holds no model credential.
   An agent is used for this only when its command line is verified to
   run without tools; today that is Claude Code alone.
7. **Settings are changed only after showing the change.** `install` prints
   each file and the exact change, backs the file up, and needs a typed
   `yes` or `--yes`. Every block it writes is marked and `uninstall`
   removes exactly that.

## Addendum (2026-12-23): services that refuse a password verifier

ADR 001 says a login is created from a SCRAM verifier computed on the
owner's computer, so its password never reaches the server. Neon, and
possibly other managed services, intercept `CREATE ROLE` and accept only
the password itself. pgengram still sends the
verifier first, everywhere. Only when a server refuses a verifier as such
does it send the generated password, in a marked form, inside the verified
TLS connection, and it logs `login_password_sent_in_clear_text`. Migration
009 makes the two issuing functions accept that marked form and nothing
else that is not a verifier.

Cost: the service's control plane sees each login's password, and a server
with statement logging switched on could write it to its logs. Each
password is 32 random bytes, belongs to one agent on one computer, and is
revocable.

## What ADR 001 keeps

Per-project logins and bindings are unchanged. Secrets stay in the OS
credential manager. Remote databases need `sslmode=verify-full`. No
connection string in an argument or the environment. Restricted workspaces
never lend or borrow. Recorded text is data and is never executed.

## What this changes in ADR 001

- "One credential per device, client and project": also one per device and
  client for a workspace's automatic projects.
- "The checkout is bound locally": for agent logins the checkout is hashed
  and looked up; there is no stored binding.
- Extraction as labelled proposals, short-lived helper processes and a
  write-only local queue are in scope. A local read cache, a permanent
  service and anything scheduled in the database are still out.

## Consequences

- A stolen agent credential reaches every automatic project of its
  workspace, not one project. Keep employer work in a separate `restricted`
  workspace, or exclude it on the computer.
- The secret filter is pattern based. It removes too much rather than too
  little, but it cannot promise to catch every secret.
- Hook payload formats belong to the agent vendors and change. Each adapter
  is small and has fixtures; `pgengram doctor` shows when events stop.
- A command whose failure is hidden by a pipe (`go test | head`) is recorded
  as a success, because that is what the agent reports.
