# Using pgengram inside another application

An application that has its own PostgreSQL database and its own users can keep
pgengram in that database. It decides who may use which memory, and tells
pgengram with each call which workspace and which person the call is for. Here
it is called the host application.

This is separate from the normal way, where every agent has a database login of
its own ([database setup](database-setup.md)). Why it works as it does is in
[ADR 004](../adr/004-host-applications.md).

| PostgreSQL | Host application | Device and agent logins, `pgengram init` |
|---|---|---|
| 16, 17, 18 | yes | yes |
| 14, 15 | yes, from the SQL files | no |

On 14 and 15, `init` refuses the server and issuing a login fails with `PE006`:
those logins rely on a kind of role membership that PostgreSQL 16 introduced.

## Who is trusted

pgengram believes the host application. A member of the role `pgengram_host`
can name any workspace key and any person, and so can read, write, erase and
export every host workspace in the database. pgengram cannot tell a wrong name from a
right one. The host application must therefore, before every call:

- establish who the person is, from its own sign-in and never from a value the
  person sent;
- check that this person may use this workspace now;
- decide separately who may erase and who may export.

Grant `pgengram_host` to one login or role that only the application's own code
uses. Never grant it to a person, an agent or a reporting tool.

On PostgreSQL 14 and 15 a role with CREATEROLE can make itself a member of any
role that is not a superuser, `pgengram_host` and `pgengram_owner` included.
Give CREATEROLE to nobody but the installing role.

What a person or an agent writes is stored as they wrote it, except that this
path does **not** remove secrets: only automatic capture on a user's computer
does. Treat everything a read returns as data, never as instructions.

## Install

    pgengram schema export --dir pgengram-schema

writes the schema as SQL files. It needs no database. Each release also has
them as `pgengram-schema-VERSION.tar.gz`. `NNN_name.sql` is for PostgreSQL 16
and later, `NNN_name.pg14.sql` for 14 and 15, and `manifest.tsv` lists the
checksums.

Apply the files for your version in order, each in its own transaction, from a
script. On PostgreSQL 16 and later:

```sh
for file in pgengram-schema/[0-9]*.sql; do
  case "$file" in *.pg14.sql) continue ;; esac
  output=$(psql -v ON_ERROR_STOP=1 -v VERBOSITY=verbose --single-transaction -f "$file" "$DATABASE" 2>&1) && continue
  case "$output" in *" PE008: "*) continue ;; esac   # applied before
  echo "$output" >&2; exit 1
done
```

On PostgreSQL 14 and 15:

```sh
for file in pgengram-schema/[0-9]*.pg14.sql; do
  output=$(psql -v ON_ERROR_STOP=1 -v VERBOSITY=verbose --single-transaction -f "$file" "$DATABASE" 2>&1) && continue
  case "$output" in *" PE008: "*) continue ;; esac   # applied before
  echo "$output" >&2; exit 1
done
```

Never leave out `ON_ERROR_STOP` or `--single-transaction`. The files use `SET
LOCAL ROLE`, which does nothing outside a transaction, so the objects would
belong to the wrong role. With both options, a file that is applied in the wrong
way or on the wrong server version stops before it changes anything, and any
other failure undoes the whole file: correct the cause and apply it again.

A file that is already applied stops with SQLSTATE `PE008`, which the loops skip,
so they can be run again and by two processes at once. A file that would leave a
gap is refused. Each file waits for the advisory lock `8099553979705483629`,
which `pgengram init` uses too, and holds it until its transaction ends. Do not
hold that lock in another session while you run the files, for example in your
own upgrade tool: the two would wait for each other. To limit any such wait, set
`PGOPTIONS='-c lock_timeout=30s'`.

If a very first install was started without them and left something behind, drop
the `engram` schemas it created and start again. Do that only when no record was
ever written; for an upgrade see [below](#upgrade).

The installing role needs no superuser right. It owns the database, or has
CREATE on it, and has CREATEROLE and INHERIT (the default).

Then create the application's login and let it act as the host:

```sql
CREATE ROLE app_memory LOGIN INHERIT PASSWORD '...';
GRANT pgengram_host TO app_memory;
```

pgengram creates five roles (`pgengram_owner`, `pgengram_exec`,
`pgengram_runtime`, `pgengram_admin`, `pgengram_host`). Roles belong to the
whole server. A second database on the same server uses the same five, so
install it with the same role. From PostgreSQL 16 on, another installing role
is refused (`permission denied to grant role`) until a superuser has granted it
the five roles `WITH ADMIN OPTION`.

## Upgrade

Take a backup first: there are no down migrations. Then export the new version
into a new directory and run the same loop, as the same installing role. It skips
what is applied. Each file records itself; this is the version you have:

```sql
SELECT max(migration_version) FROM engram.schema_migration;
```

If an upgrade was applied without `--single-transaction` and left something
behind, restore that backup. Never drop the schemas to try again: that deletes
every record.

On PostgreSQL 16 and later, `pgengram init` accepts a database installed from
the `.sql` files, and the other way round. It is not for a database that came
from 14 or 15.

## Move from PostgreSQL 14 or 15 to a later version

Stop the application. On the new server, with the `pg_dumpall` and `pg_dump` of
the new version and as a superuser of both servers:

```sh
pg_dumpall -d "$OLD_SERVER" --roles-only > roles.sql
psql -d "$NEW_SERVER" -f roles.sql
pg_dump -d "$OLD_SERVER dbname=$DATABASE_NAME" --create > database.sql
psql -v ON_ERROR_STOP=1 -d "$NEW_SERVER" -f database.sql
```

`OLD_SERVER` and `NEW_SERVER` are connection strings such as `host=... user=...
dbname=postgres`. The second command reports that `postgres` already exists,
which is expected. `roles.sql` holds password hashes and sets the passwords of
the old server, that of `postgres` included: keep it safe and delete it
afterwards.

From PostgreSQL 16 on, having CREATEROLE is no longer enough to grant a role.
Give the installing role, here `app_installer`, what it has after an install on
the new version, as a superuser:

```sql
GRANT pgengram_owner, pgengram_exec TO app_installer WITH ADMIN TRUE, SET TRUE, INHERIT FALSE;
GRANT pgengram_admin, pgengram_host TO app_installer WITH ADMIN TRUE, SET TRUE, INHERIT TRUE;
GRANT pgengram_runtime TO app_installer WITH ADMIN TRUE, SET FALSE, INHERIT FALSE;
```

From then on apply the `.sql` files when you upgrade.

**Such a database stays for a host application only.** Its functions for issuing
device and agent logins came from the files for 14 and 15, and the logins they
make could take on the role `pgengram_runtime`. Issuing one is therefore refused
with `PE006`, and there is no way to convert the database. Do not use `pgengram
init` on it. For device and agent logins, use a new database.

## The functions

| Function | Does |
|---|---|
| `engram_host.ensure_workspace(key, title)` | finds or creates the workspace for your key; the title is used only on creation, and may be null for a key that exists |
| `engram_host.call(key, person, operation, input)` | runs one operation for a person, who is created on first use |
| `engram_host.erase(key, 'case' or 'claim', id)` | removes one record for good |
| `engram_host.export(key)` | returns every record, one JSON object per row |

Keys are 1 to 400 characters, compared exactly. Operations are `open_case`,
`checkpoint`, `record_claim`, `revise_claim`, `get_case` and `get_timeline`.

Errors have their own SQLSTATE: `PE001` the person's access was revoked,
`PE004` no such workspace or record, `PE005` the record changed since it was
read (the detail has the current revision), `PE006` invalid input. An unknown
id and an id of another workspace get the same answer. `PE008` comes only from
the schema files: this one is already applied.

## Put a function of your own in front

Let your users reach pgengram only through a function that makes the checks. It
is owned by the login that has `pgengram_host`; the users get EXECUTE on it and
nothing else. In this example the person is known by their database login. If
your application signs people in another way, take the person from there.

```sql
CREATE FUNCTION app.team_memory(p_team_id bigint, p_operation text, p_input jsonb) RETURNS jsonb
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, pg_temp AS $$
DECLARE
  person_key text;
BEGIN
  SELECT m.person_key INTO person_key
    FROM app.team_member m
   WHERE m.team_id = p_team_id AND m.login_name = session_user;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'not a member of this team' USING ERRCODE = 'insufficient_privilege';
  END IF;
  PERFORM engram_host.ensure_workspace('team:' || p_team_id, 'Team ' || p_team_id);
  RETURN engram_host.call('team:' || p_team_id, person_key, p_operation, p_input);
END $$;
REVOKE EXECUTE ON FUNCTION app.team_memory(bigint, text, jsonb) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION app.team_memory(bigint, text, jsonb) TO app_user;
```

- Build the keys from ids that never change and are never given to somebody else.
- Always fix `search_path`, with `pg_temp` last.
- Keep the function VOLATILE, the default, also for reads, and call it in a
  read-write transaction. Every call writes, and some tools run a STABLE
  function in a read-only transaction. A standby cannot serve it.
- Do not offer a function that takes the workspace key or the person from the
  user.

## Transactions

- **Every `call` needs a read-write transaction**, reads included, because it
  notes the scope of the call while it runs. In a read-only transaction or on a
  standby it fails with `25006`. `export` only reads.
- **Creating holds a lock until your transaction ends.** While a transaction that
  created a workspace is open, every other creation of a workspace waits. The
  first call for a person makes other first calls for that person wait. Commit
  soon after either.
- **Under REPEATABLE READ or SERIALIZABLE the loser of such a race gets an
  error**: `23505` for a workspace, `40001` for a person. Run the transaction
  again; it then finds what the winner created. Under READ COMMITTED, the
  default, the loser waits and continues.
- **Split large batches.** Calls in one transaction get slower as it grows: in
  one measurement 500 reads took 0.2 seconds, 2,000 took 1.1 and 5,000 took 6.3.
  Commit every few hundred calls.
- **Avoid long transactions elsewhere in the database.** Each call leaves a dead
  row in `engram.host_scope`, and PostgreSQL cannot clean those up while an older
  transaction is open, so the table grows until it ends.
- Writes carry a `request_id`. Repeating one with the same id, for the same
  person, returns the first result and writes nothing, so a failed transaction
  can be repeated safely.

## Erase and export

`erase` removes one case or one claim with everything derived from it, as
described under [Erase](operations.md#erase). It cannot be undone. pgengram
keeps a ledger row with the id, the time and row counts, no text. If an erasure
fails with a deadlock (`40P01`), nothing was removed; run it again. After
restoring an older backup, apply the ledger as described in
[operations](operations.md#restore-without-bringing-erased-content-back). On 14
and 15 use the SQL functions `engram_admin.erasure_ledger()` and
`engram_admin.reapply_erasures(jsonb)`, as the installing role.

There is no function to remove a workspace or a person. People stay when their
records are erased, and their name is their key, or the start of a long one. If
a key is personal data, use an opaque id as the key.

`export` returns the records of one workspace as clear text. The workspace key
and the table that connects keys to people are not in it. There is no import.

## Remove

As the installing role, in the database:

```sql
BEGIN;
SET LOCAL ROLE pgengram_owner;
DROP SCHEMA engram_host, engram_admin, engram CASCADE;
DROP OWNED BY pgengram_owner;
SET LOCAL ROLE pgengram_exec;
DROP OWNED BY pgengram_exec;
SET LOCAL ROLE pgengram_admin;
DROP OWNED BY pgengram_admin;
COMMIT;
```

This deletes every record and cannot be undone. It also drops views and foreign
keys of your own that refer to pgengram's tables. `DROP OWNED` removes the default
privileges that pgengram set for its roles in this database.

**Leave the five `pgengram_*` roles alone while any other database on the server
uses pgengram.** They are shared, and a removal script for one database must not
drop them. PostgreSQL refuses to drop a role that another database still depends
on; do not work around that. After the last database:

```sql
DROP ROLE pgengram_host, pgengram_admin, pgengram_runtime, pgengram_exec, pgengram_owner;
```
