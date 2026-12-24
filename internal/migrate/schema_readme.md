# pgengram schema files

Plain SQL files that install pgengram into a database of a host application.
The guide is `docs/guides/host-applications.md` in the pgengram repository.

| File | For |
|---|---|
| `NNN_name.sql` | PostgreSQL 16 and later |
| `NNN_name.pg14.sql` | PostgreSQL 14 and 15, for host applications only |
| `manifest.tsv` | version, name, checksum in the ledger, SHA-256 of the `.sql` file, SHA-256 of the `.pg14.sql` file |

Apply them in order, each in one transaction of its own, as one and the same
role every time:

    psql -v ON_ERROR_STOP=1 --single-transaction -f 001_bootstrap.sql "$DATABASE"

Never leave out `ON_ERROR_STOP` or `--single-transaction`: the files use `SET
LOCAL ROLE`, which does nothing outside a transaction, so the objects would
belong to the wrong role. With both options, a file that is applied in the wrong
way or on the wrong server version stops before it changes anything, and any
other failure undoes the whole file.

The installing role needs no superuser right. It must

- own the database, or have CREATE on it;
- have CREATEROLE;
- have INHERIT, which is the default. The files for 14 and 15 cannot grant it
  with the membership, so a role with NOINHERIT cannot administer pgengram.

Each file records itself in `engram.schema_migration`. One that is applied
already stops with SQLSTATE `PE008` and changes nothing, so a script can treat
that as done and go on; the guide has such a loop. A file that would leave a gap
is refused. Take a backup before an upgrade: it is the only way back. Never drop
the schemas to try again, which deletes every record.

A database that moved from PostgreSQL 14 or 15 to a later version takes the
`.sql` files from then on, and stays for a host application only. The guide has
the steps of such a move.
