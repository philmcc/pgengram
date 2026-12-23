# Keeping an employer's work apart

Read this before any employer or client material goes into pgengram. Using
it for an employer's work needs that employer's approval; nothing here
grants it.

## What pgengram enforces

Inside one database, a **restricted workspace**:

- never lends: nothing recorded in it can be shared to another project;
- never borrows: its devices see only their own project;
- cannot be changed to personal by any device or agent.

A [per-project login](per-project-logins.md) reaches exactly one project; an
agent login used by automatic capture reaches one workspace. Two projects with the same name
in different workspaces are unrelated.

    pgengram workspace create --dsn-file ~/pgengram-admin.url --name acme --policy restricted
    pgengram project create   --dsn-file ~/pgengram-admin.url --workspace ACME_WS --key report-service --title "Report service"
    pgengram device register  --dsn-file ~/pgengram-admin.url --workspace ACME_WS --alias work-laptop --no-borrowed-reads

## What it does not enforce

A restricted workspace in **your personal database** still means:

- The employer's records sit in a database you own and administer. You can
  read, export and erase them. The employer cannot.
- One `pg_dump` contains every workspace. Backups are mixed.
- Deployments in one PostgreSQL cluster can see each other's role and
  database names.

For most employers that is not acceptable. Then use a separate deployment.

## A separate deployment per company

Give each company its own database, preferably its own cluster, that the
company controls or has approved:

    pgengram init --dsn-file ~/acme-owner.url

- A deployment has its own id. A descriptor, a binding and an erasure
  ledger each belong to one deployment and are refused by another.
- Backups, exports and the erasure ledger are then per company with no
  filtering. `pgengram export` refuses to write into a directory that
  already holds another workspace's export; use one directory per company.
- A project in another deployment with the same repository is never
  associated automatically.

On the work laptop, `connect` and `bind` exactly as in
[per-project-logins.md](per-project-logins.md), with the descriptor from the company's
deployment.

## Outside pgengram's reach

pgengram controls what its own server returns. It does not control the rest
of the machine:

- **The agent's own memory.** Claude Code, Codex and others keep their own
  notes and transcripts on disk. What an agent read from the employer's
  project can end up there, and be read by a session in a personal project
  on the same OS account.
- **Anything with shell access** on the same OS account can read the same
  files and use the same keychain entry.
- **A synced folder** shared between a work and a personal machine carries
  whatever is written into it.

If personal and employer material must not meet, keep them in separate OS
accounts or separate machines, each with its own agent configuration. This
has not been threat-modelled for a real employer; do that review before
relying on it.
