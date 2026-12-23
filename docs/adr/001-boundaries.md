# ADR 001: Boundaries

Status: accepted (2026-12-22)

## Decision

pgengram is one Go executable, one reusable Go package, ordinary versioned
SQL migrations and a local stdio MCP server, on PostgreSQL 16 to 18 with no
extensions.

1. **The database is the security boundary.** Identity is the authenticated
   `session_user`, mapped by a protected table to one device, client and
   project. Tables have forced row-level security and the runtime role has no
   table privileges; it may only execute the API routines.
   Tool arguments, repository content and model input cannot select a
   project. Expected ids are sent only to detect a mismatch.
2. **One credential per device, client and project.** Opaque logins with a
   client-computed SCRAM verifier. Revocation disables the role and
   terminates its sessions. No shared login, no administrator login for
   agents.
3. **The checkout is bound locally, outside the repository.** A binding pins
   the canonical path, git common directory, normalised origin and root
   commit. It is validated before the credential is read and before every
   tool call. A mismatch refuses the session until restart.
4. **Secrets live in the OS credential manager.** The only alternative is an
   explicitly selected file provider that is refused for remote databases.
   Connection strings are never read from arguments or the environment.
5. **Remote databases require `sslmode=verify-full`.**
6. **Sharing is explicit and narrow.** Personal workspaces only, directed,
   non-transitive, per content class, only records marked shareable.
   Restricted (employer) workspaces never lend or borrow.
7. **Memory is data.** Recorded commands are inert text. Git comparison
   produces signals; stale advice is suppressed, not deleted.

## Out of scope

Hosted services, vector search, a permanent background service, an offline
read cache, HTTP transport. [ADR 002](002-automatic-capture.md) and
[ADR 003](003-several-agents.md) relax some of the rules above.

## Consequences

- Every device needs a provisioning step by the owner.
- With the database unreachable there is no memory at all, by design.
- Free-text recall is English full-text plus exact identifiers only.
