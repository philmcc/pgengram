# pgengram

Shared working memory for coding agents, kept in your own PostgreSQL.

Install it once per coding agent. It records what the agent does in every
project, and tells the next session what the last one was doing, in any
supported agent and on any of your computers.

- **Pick up where another agent stopped.** A new session gets a short note:
  the last request, the last steps, what failed, what is still open.
- **Work with several agents at once.** Each is told who else is in the
  project, and is stopped once before editing a file another just changed.
- **Keep decisions.** Agents can record what was decided, what was ruled out
  and why, tied to the commit it was true for.
- **Keep things apart.** Each agent on each computer has its own database
  login, and PostgreSQL row-level security enforces what it can reach.
- **Yours.** There is no service and no account. Text that looks like a
  secret is removed before anything is stored.

pgengram complements an agent's own memory and your notes. In small trials on
one computer, or with one synced folder, a well-kept notes file did as well.
pgengram helps when agents or computers do not share a folder, or when work
must be kept separate.

Status: early. Expect changes before 1.0.

| Agent | State |
|---|---|
| Claude Code | Used daily |
| Codex | Used daily |
| OpenCode | Recorded and briefed in real sessions. Not warned before an edit |
| Antigravity, Grok Build | Recorded in real sessions, edits included. Warnings about other agents not yet seen in one |

What each agent supports is in
[what each agent needs](docs/guides/automatic-capture.md#what-each-agent-needs).

## Install

With [Homebrew](https://brew.sh), on macOS or Linux:

```bash
brew install philmcc/tap/pgengram
```

Or download the program for your system from the
[releases page](https://github.com/philmcc/pgengram/releases), or build it
with Go 1.26 or newer and git:

```bash
git clone https://github.com/philmcc/pgengram.git
cd pgengram && make build
```

If you do not use Homebrew, put `pgengram` in a permanent folder on your PATH:
your agents' settings will point at that file.

You also need a PostgreSQL 16, 17 or 18 database, with no extensions. (Inside
[another application](docs/guides/host-applications.md), 14 and 15 work too.)
pgengram is used daily on macOS; on Linux only its tests have been run. It
does not run on Windows.

## Set up

1. [Set up the database](docs/guides/database-setup.md): Docker on this
   computer, your own server, or a managed service. You end with the
   database's address in a private file.
2. Run setup. It shows each settings file it wants to change and waits for
   `yes`. Add `--local-only` for a database on this computer.

   ```bash
   pgengram setup --dsn-file ~/pgengram-admin.url
   ```

3. Start a new session in your agent, then check:

   ```bash
   pgengram doctor
   ```

See everything that was recorded, in a local web page:

```bash
pgengram dashboard --open
```

To take pgengram out of an agent: `pgengram uninstall claude-code`.

## Guides

- [Automatic capture](docs/guides/automatic-capture.md): what is recorded,
  what is not, pausing, excluding, several agents, linked projects
- [Database setup](docs/guides/database-setup.md)
- [Operations](docs/guides/operations.md): rotation, backup, export, erasure
- [Work for an employer](docs/guides/isolated-companies.md): read this first
- [One login per project](docs/guides/per-project-logins.md): the stricter
  way, without automatic capture
- [Inside another application](docs/guides/host-applications.md): for an
  application with its own database and users; plain SQL files, PostgreSQL 14
  to 18

Design notes are in [docs/adr](docs/adr). The [Go package](doc.go) and
`mcpserver` can be used by other programs.

## Contributing and security

See [CONTRIBUTING.md](CONTRIBUTING.md) and [SECURITY.md](SECURITY.md).

## Licence

[Apache-2.0](LICENSE)
