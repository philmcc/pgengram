# Operating a pgengram deployment

For the person who owns the database. Every command here uses the owner
connection (`--dsn-file` or `--dsn-stdin`); no agent or device ever gets it.

What has been run: every command below runs in the test suite against
PostgreSQL 16, 17 and 18 on one computer, not against a managed service.

## Owner and device are different credentials

- The **owner** URL connects as the role that ran `pgengram init`. It can
  create and revoke logins, export and erase. Keep it in a private file
  (`chmod 600`) or a password manager, on one machine.
- Each **device login** reaches one project. It is created by `device issue`
  and stored in that device's OS keychain by `pgengram connect`
  ([one login per project](per-project-logins.md)). The agent logins that
  `pgengram setup` makes are replaced by running `pgengram agent revoke` and
  then `pgengram setup` again.

Never put the owner URL on a machine that only needs to use memory.

## Rotate a device credential

There is no in-place password change. Issue a new login, then revoke the
old one:

    pgengram device issue  --dsn-file ~/pgengram-admin.url --workspace WS --project PROJECT \
        --device DEVICE --client claude-code --out new.descriptor.json
    # on the device
    pgengram connect --descriptor new.descriptor.json
    pgengram bind --profile NEW_PROFILE_ID
    # update the agent's MCP entry to the new binding id, then on the owner machine
    pgengram device revoke --dsn-file ~/pgengram-admin.url --login OLD_LOGIN_NAME

`device issue` prints the login name when it creates one; keep it. Without
it, revoke the whole device (`--workspace WS --device DEVICE`) and issue
again for each project on it.

To make rotation routine, issue with `--expires 720h`. An expired login is
refused at its next call.

## A device is lost or stolen

    pgengram device revoke --dsn-file ~/pgengram-admin.url --workspace WS --device DEVICE

This disables every login issued to that device and closes its open
sessions. On managed PostgreSQL the owner may not be allowed to close
sessions; the command then reports `sessions_terminated: -1` and an open
session is refused at its next call instead.

Revocation stops access. It does not remove what the device already read.

## Starting on a machine with nothing

`resume_work` on a new machine returns the open work recorded by the others.
Nothing is cached on the device: with the database unreachable there is no
memory, and the agent is told so.

## Look at what is stored

```sh
cd /path/to/the/bound/checkout
pgengram explore --binding BINDING_ID
```

This prints one address such as `http://127.0.0.1:53817/s/<random>/` and
serves it until you press Ctrl-C, or for 30 minutes (`--for` changes that,
up to 12 hours). Open the address in a browser on the same computer. It
shows recent activity, each case with its events, claims and pending next
step, and each claim's history with earlier revisions and evidence.

- It is read-only. There is no page that changes anything.
- It uses the device's own credential for that one project, so it shows
  exactly what an agent on that device could read, and nothing else.
- It listens on 127.0.0.1 only, on a port the system picks. The random part
  of the address is the only key: anyone on this computer who has the address
  can read the project while the viewer runs. Do not paste it anywhere.
- It refuses requests that name any other host, sends no scripts, and loads
  nothing from the network.
- Stored text is shown as text. Treat it as a record, not as instructions.

## Back up

Use PostgreSQL's own tools as a superuser (the tables have forced row-level
security, so the role that installed pgengram cannot dump them):

    pg_dump -Fc -d DATABASE -f pgengram.dump

A dump of the database holds every workspace in it. If an employer
deployment must have its own backups, give it its own database (see
[isolated-companies.md](isolated-companies.md)); do not rely on filtering a
shared dump.

Device logins are cluster roles and are not in a database dump. After
restoring into a different cluster, issue new descriptors.

## Export one project

    pgengram export --dsn-file ~/pgengram-admin.url --workspace WS --project PROJECT --out ~/exports/personal/report-service.jsonl

- One JSON object per stored row, first line a header naming the workspace
  and project. Clear text: treat it like the database.
- Refused if the file exists, if the path is inside a git checkout, or if
  the directory already holds an export of a different workspace. Use one
  directory per workspace.
- There is no import command. The export is for reading, moving and
  evidence, not for restoring.

## Erase

Corrections never delete; they add a revision. Erasure is the exception and
cannot be undone.

    pgengram erase --dsn-file ~/pgengram-admin.url --workspace WS --project PROJECT --case CASE_ID --confirm CASE_ID
    pgengram erase ... --claim CLAIM_ID --confirm CLAIM_ID
    pgengram erase ... --whole-project --confirm PROJECT

What is removed:

- A **case**: the case, its events, the claims recorded in it, their
  revisions, links and search entries, evidence recorded through its events
  or its claims that nothing else uses, the retry receipts of those writes,
  and subjects nothing else refers to. Where one of its events flagged a
  claim elsewhere for review, the flag stays and the quoted text goes. Where
  one of its events ruled out a claim filed under another case, that claim
  stays ruled out, and the reason, evidence, commit, branch and paths this
  case gave are removed.
- A **claim**: the claim with the same derived records. Events in its case
  that quoted it are blanked (`[erased]`), not removed, so the case keeps
  its revision numbering. Their text, session label, commit, branch and paths
  go. If such an event set the case's next step, the next step is cleared.
  An event that only flagged the claim for review stays, without its id.
- A **whole project**: all of the above for every case and claim. The
  project and its device logins stay.

What is kept: one ledger row with the erased id, the time and row counts.
No titles or text.

Erasures made before migration 013 left some details behind: the commit and
branch on events blanked with a claim, the commit, branch and paths on the
revision with which an erased case ruled out a claim elsewhere, and the id of an
erased claim in events that had flagged it. Upgrading does not remove them, and
they cannot be erased by erasing again, because the target no longer exists.
Only erasing what still holds them does: the case of the event, the claim that
was ruled out, or the whole project.

An erasure can fail with a deadlock (SQLSTATE 40P01) while others write to the
same project. Nothing has been removed then; run it again.

Not covered: copies outside the database (exports, backups, an agent's own
transcript or memory, a device that already read the record). Inside the
database, deleted rows remain in PostgreSQL's files and write-ahead log
until vacuum and log recycling reclaim them; someone with access to the
server's disk could recover them until then. A device that writes to a
project while the whole project is being erased may leave a new record
behind; revoke its devices first if that matters.

## Restore without bringing erased content back

A backup taken before an erasure still holds the erased content. Keep the
ledger apart from the backups and apply it after every restore:

    # after each erasure (or on a schedule)
    pgengram erasure export --dsn-file ~/pgengram-admin.url --out ~/pgengram-ledger/ledger-2026-12-22.json

    # restore under a NEW database name, so no device can reach it yet
    createdb pgengram_restored
    pg_restore -d pgengram_restored --exit-on-error pgengram.dump
    # owner-restored.url points at pgengram_restored
    # first a dry run: prints how many entries of each kind the file holds
    pgengram erasure reapply --dsn-file ~/owner-restored.url --ledger ~/pgengram-ledger/ledger-2026-12-22.json
    # then for real, repeating the entry count it printed
    pgengram erasure reapply --dsn-file ~/owner-restored.url --ledger ~/pgengram-ledger/ledger-2026-12-22.json --confirm N
    # only now put it in service
    psql -c 'ALTER DATABASE pgengram RENAME TO pgengram_old' -c 'ALTER DATABASE pgengram_restored RENAME TO pgengram'

Device descriptors name the database, so devices cannot connect to the
restored copy until it is renamed. `reapply` refuses a ledger from another
deployment, erases every listed target that is present again, and may be
run more than once.

The ledger file is an order to delete: anyone who can change it can add
entries. Keep it where only the owner can write, and read the dry run. An
entry of kind `project` erases a whole project.

The test `TestErasedContentRestoredFromAnOlderBackupIsErasedAgainByReapplyingTheLedger`
does this sequence with `pg_dump` and `pg_restore`, without the rename.

## A migration fails

`pgengram init` applies each migration in its own transaction and records a
checksum. A failed migration is rolled back completely; fix the cause and
run `init` again. `init` refuses a database whose applied migrations differ
from the ones in this binary, and a database newer than the binary.

Take a backup before upgrading. There are no down migrations.

## Remove pgengram

On a device:

    pgengram unbind --binding BINDING_ID
    pgengram disconnect --profile PROFILE_ID
    # remove the pgengram entry from the agent's MCP configuration

On the owner machine: revoke the device, and when the deployment is no
longer wanted, drop the database. The group roles `pgengram_owner`,
`pgengram_exec`, `pgengram_runtime`, `pgengram_admin` and `pgengram_host` and any `pge_*`
logins remain in the cluster until dropped by hand. Every database of the
server that has pgengram uses the same group roles: drop them only when none
is left.
