# ADR 004: pgengram inside a host application

Status: accepted (2026-12-24)

## Why

Some applications already have a PostgreSQL database, their own users and their
own access rules. They want the case and claim records without a database login
for every person. ADR 001 derives identity from `session_user` alone, which
gives them no way in.

## Decision

1. **The host application is trusted to state the scope.** A member of
   `pgengram_host` names the workspace and the person of each call. pgengram
   does not check either claim; it cannot. The role can execute the functions in
   `engram_host` and holds no other right.
2. **Everything below that is unchanged.** The same operations run as
   `pgengram_exec` under the same row policies. They see one workspace, one
   project and one person, exactly as for a device login.
3. **The scope is a row, not a setting.** `engram_host.call` writes a row in
   `engram.host_scope` and deletes it before it returns. Any login can change a
   session setting, so a policy that read one could be fooled by whoever
   reaches SQL. Only `pgengram_admin` can write the row.
4. **A row counts only in the transaction that wrote it.** Three things must
   match: the backend, the 64-bit transaction id and the start time of the
   server. A row left by a crash, a restored backup or another session matches
   nothing.
5. **Installed from plain SQL files.** The host application applies them with
   its own upgrades. They are the embedded migrations, each with its ledger
   entry, so the Go installer accepts the result.
6. **PostgreSQL 14 and 15 are for host applications only.** Device and agent
   logins depend on membership without the right to SET ROLE, new in PostgreSQL
   16. The 14/15 files leave those options out, and a trigger refuses to
   register such a login. A host application's login needs no such option:
   setting its role to `pgengram_host` gives it nothing it does not have.
7. **A database that came from 14 or 15 stays that way.** After a move to 16 or
   later its issuing functions still lack the options, while the ledger cannot
   show it. The trigger therefore also checks the membership of every new
   login. Each file refuses the server versions it is not for.

## Consequences

- A flaw in the host application's own checks exposes every host workspace in
  its database. pgengram cannot limit that.
- Every call, reads included, needs a read-write transaction, so a standby
  cannot serve reads.
- Many calls in one transaction get slower, because each leaves a dead row.
- On 14 and 15 the installing role inherits the rights of the owning roles,
  and any role with CREATEROLE can join them. PostgreSQL 16 narrowed both.
- The 14/15 files come from a text rule over `GRANT` statements. It stops with
  an error at an option it does not know, and a new migration must keep to the
  same way of writing them.
