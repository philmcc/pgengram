# Security

pgengram stores what coding agents were asked and did, which may describe
private code. Its access model is in [docs/adr/001-boundaries.md](docs/adr/001-boundaries.md).

## Reporting a problem

Use **Report a vulnerability** on this repository's Security tab. Please do
not open a public issue, and do not include real credentials or private data.

## What to rely on

- An agent login reaches the automatically recorded projects of one
  workspace. A per-project login reaches one project, plus records explicitly
  shared with it inside the same personal workspace.
- A restricted workspace never lends or borrows.
- A revoked or expired login is refused at its next call.

## Known limits

- The secret filter works by pattern. It cannot promise to catch everything.
- Databases on one PostgreSQL *server* can see each other's role and database
  names. Use a separate server for an employer's deployment.
- On managed PostgreSQL the administrator may lack permission to end
  sessions; `device revoke` then reports `sessions_terminated: -1` and an open
  session is refused at its next call instead of immediately.
- Anyone with your operating system account can use your stored credential.
- The `file:` credential provider is plain text on disk (mode 0600) and is
  accepted only for a database on the same computer.
