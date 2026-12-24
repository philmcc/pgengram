# Setting up your database

pgengram keeps everything in one PostgreSQL database that you own. This
guide takes you from nothing to a working database with your coding agents
(Claude Code, Codex, OpenCode, Antigravity, Grok Build) recording into it.

You do not need to be a database administrator. Every step is a command to
copy, followed by what you should see.

## Two safety rules

1. **Never put the administrative URL in a command argument, an environment
   variable, or a file inside a git repository.** It is the master key to
   the database. pgengram only reads it from a private file, from standard
   input, or from a hidden prompt.
2. **Keep an employer's code apart.** Either give it its own `restricted`
   workspace, or leave it out with `pgengram exclude add --host GIT-HOST`.
   Read [isolated-companies.md](isolated-companies.md) first.

## 1. What you need and what gets created

You need:

- The `pgengram` executable on your PATH: see
  [Install](../../README.md#install). If you do not use Homebrew, put it
  somewhere permanent before you run setup: your agents' settings will point
  at that exact file.
- PostgreSQL 16, 17 or 18. No extensions are needed.
- For the local path only: Docker.

What pgengram creates:

- **One database** holds everything. You create it empty; pgengram fills it.
- Inside it, **three schemas** (a schema is a named folder of tables):
  `engram`, `engram_admin` and `engram_host`. pgengram puts nothing outside them.
- **Five group roles** that cannot log in: `pgengram_owner`,
  `pgengram_exec`, `pgengram_runtime`, `pgengram_admin` and `pgengram_host`. A role is
  PostgreSQL's word for a user or a group.
- **One narrow login per agent, per computer**, named `pga_` plus random
  letters. (Logins for [a single project](per-project-logins.md) are named `pge_`.)
- Roles belong to the whole PostgreSQL server, not to one database.

## 2. Choosing where the database lives

| Option | Good for | Trade-offs |
|---|---|---|
| **A. On this computer, in Docker** | Trying it; one computer | Easiest. Only this computer can use it. Backups are up to you. |
| **B. A PostgreSQL server you run** (home server, VPS) | Every computer you own | You set up TLS, the firewall and backups yourself. |
| **C. A managed PostgreSQL service** | Every computer you own | The provider handles TLS and backups. It costs money. Some services restrict what pgengram needs. |

**To use pgengram from more than one computer you need B or C.** Path A
cannot be reached from another computer, on purpose.

For B or C, look for three things:

- PostgreSQL 16 or newer.
- A role (user) that is allowed to create other roles.
- TLS (encrypted connections) with a certificate your computers can verify.

Path A was run end to end while writing this guide, and Path C has been used
with Neon. Path B, and other providers, follow PostgreSQL's documented
behaviour. Finish with `pgengram doctor` on each computer.

## 3. Path A: on this computer, in Docker

1. Make a random password and keep it in a shell variable. It is not
   printed and does not land in your shell history.

   ```bash
   PGENGRAM_DB_PASSWORD="$(openssl rand -hex 24)"
   ```

   You should see nothing.

2. Create a named volume. A volume is Docker's storage that outlives the
   container; your data lives here.

   ```bash
   docker volume create pgengram-data
   ```

   You should see `pgengram-data`.

3. Start PostgreSQL 17. `127.0.0.1:54320` means only this computer can
   connect, on port 54320.

   ```bash
   docker run -d --name pgengram-postgres --restart unless-stopped \
     -e POSTGRES_PASSWORD="$PGENGRAM_DB_PASSWORD" \
     -p 127.0.0.1:54320:5432 \
     -v pgengram-data:/var/lib/postgresql/data \
     postgres:17
   ```

   You should see one long line of letters and digits (the container id).

4. Wait until the server is ready. Repeat this command until it says so.

   ```bash
   docker exec pgengram-postgres pg_isready -h 127.0.0.1 -U postgres
   ```

   You should see `127.0.0.1:5432 - accepting connections`.

5. Create the empty database.

   ```bash
   docker exec pgengram-postgres createdb -U postgres pgengram
   ```

   You should see nothing. If you see `could not connect`, wait a few
   seconds and run it again.

6. Write the administrative URL into a private file in your home folder,
   then forget the variable. `umask 077` makes the file readable by you
   only.

   ```bash
   (umask 077 && printf 'postgres://postgres:%s@127.0.0.1:54320/pgengram?sslmode=disable\n' "$PGENGRAM_DB_PASSWORD" > ~/pgengram-admin.url)
   ```

   ```bash
   unset PGENGRAM_DB_PASSWORD
   ```

   ```bash
   ls -l ~/pgengram-admin.url
   ```

   You should see the file with permissions `-rw-------`.

   pgengram refuses this file if anyone else can read it (it tells you to
   run `chmod 600`), or if it is a link rather than a real file. It does
   not check whether the file is inside a git repository, so that part is
   your job: keep it in your home folder, not in a project.

7. Run setup. `--local-only` allows a connection without TLS, and only to
   this computer.

   ```bash
   pgengram setup --dsn-file ~/pgengram-admin.url --local-only
   ```

   You should see the changes it will make to each agent's settings, and a
   question for each agent. Type `yes`. At the end you should see a block
   containing `"workspace_policy": "personal"` and one entry per agent with
   `"credential_imported": true`.

Now go to [section 7](#7-running-setup-and-checking-it-worked) to check it.

### Stopping and starting

```bash
docker stop pgengram-postgres
```

```bash
docker start pgengram-postgres
```

Each prints `pgengram-postgres`. Your data is in the `pgengram-data`
volume. It survives stopping, restarting and even deleting the container.
It is lost only if you delete the volume. With `--restart unless-stopped`
the container also comes back when Docker starts.

## 4. Path B: a PostgreSQL server you run

Do these steps on the server unless a step says otherwise. Examples use the
name `db.example.net`; use your server's real name.

### Create the role and the database

1. Open a PostgreSQL prompt as the server's superuser (the all-powerful
   built-in user). On most Linux servers:

   ```bash
   sudo -u postgres psql
   ```

   You should see a `postgres=#` prompt.

2. Create a dedicated role for installing pgengram. `CREATEROLE` lets it
   create the agent logins. It is not a superuser.

   ```sql
   CREATE ROLE pgengram_install LOGIN CREATEROLE;
   ```

   You should see `CREATE ROLE`.

3. Give it a password. This asks twice and shows nothing as you type. Use a
   long random one from your password manager.

   ```sql
   \password pgengram_install
   ```

   You should see the two prompts and then the normal prompt again.

4. Create the database, owned by that role.

   ```sql
   CREATE DATABASE pgengram OWNER pgengram_install;
   ```

   You should see `CREATE DATABASE`.

That is all pgengram needs: `CREATEROLE`, and ownership of its database.
Do not name your role `pgengram_owner`; pgengram creates a role with that
name itself.

If this server already holds another pgengram database that a *different*
role installed, setup stops with `permission denied to grant role
"pgengram_owner"`. Use the same installing role for every pgengram database
on one server, or a separate server.

### Settings in `postgresql.conf`

Find the file with `SHOW config_file;` at the PostgreSQL prompt. Set:

```
listen_addresses = '*'
password_encryption = scram-sha-256
ssl = on
ssl_cert_file = 'server.crt'
ssl_key_file = 'server.key'
```

- `listen_addresses` decides which of the server's network addresses accept
  connections. `'*'` means all of them; you can list just the private one.
- `password_encryption = scram-sha-256` is the default in supported
  versions. Check it with `SHOW password_encryption;` before you set the
  password above.
- The two `ssl_` files are looked for in the data directory
  (`SHOW data_directory;`) unless you give a full path.

### TLS with a certificate your computers can verify

pgengram refuses any database that is not on the same computer unless the
URL says `sslmode=verify-full`. That means: encrypted, the certificate is
signed by an authority your computer trusts, and **the name in the
certificate matches the name in the URL**. You have two choices.

**A public certificate.** If the server has a public DNS name, get a
certificate for it from a public authority such as Let's Encrypt. Point
`ssl_cert_file` at the full chain and `ssl_key_file` at the key. Your
computers already trust it; nothing more is needed.

**Your own certificate authority (CA).** Run these on a computer you
trust, in an empty private folder. Replace `db.example.net` with the exact
name you will put in the URL.

1. Make the CA. This is what your computers will trust.

   ```bash
   openssl req -new -x509 -days 3650 -nodes -newkey rsa:4096 -subj "/CN=pgengram private CA" -keyout ca.key -out ca.crt
   ```

   You should see two new files, `ca.key` and `ca.crt`.

2. Make the server's key and a signing request.

   ```bash
   openssl req -new -nodes -newkey rsa:2048 -subj "/CN=db.example.net" -keyout server.key -out server.csr
   ```

   You should see `server.key` and `server.csr`.

3. Sign it, with the server's name inside.

   ```bash
   printf 'subjectAltName=DNS:db.example.net\n' > san.ext
   ```

   ```bash
   openssl x509 -req -in server.csr -CA ca.crt -CAkey ca.key -CAcreateserial -days 825 -extfile san.ext -out server.crt
   ```

   You should see `Certificate request self-signature ok` and a new
   `server.crt`.

4. Copy `server.crt` and `server.key` into the server's data directory. The
   key must belong to the `postgres` system user and be mode 0600, or
   PostgreSQL will not start.
5. Copy `ca.crt` (never `ca.key`) to each of your computers, for example to
   `~/pgengram-ca.crt`. Keep `ca.key` somewhere safe and offline.

### Who may connect: `pg_hba.conf`

Find the file with `SHOW hba_file;`. Add one line per network that may
connect. `hostssl` accepts only encrypted connections, and
`scram-sha-256` is the modern password check.

```
hostssl  pgengram  all  203.0.113.7/32    scram-sha-256
hostssl  pgengram  all  100.64.0.0/10     scram-sha-256
```

The first line allows one address; the second a whole private network.
Use your own addresses. Remove or do not add any plain `host` line for
outside addresses.

Restart PostgreSQL to apply everything (on most Linux servers
`sudo systemctl restart postgresql`).

### Firewall

Each agent login is a password. Do not leave port 5432 open to the whole
internet.

- Best: put the server and your computers on a private network or VPN such
  as WireGuard or Tailscale, and let PostgreSQL listen only there.
- Otherwise: allow port 5432 only from your own addresses.

A private network does not remove the certificate rule. The name in the
certificate must still match the name you connect to, so make the
certificate for the name your computers use on that network.

### Connection limits

pgengram limits each agent login to 16 connections at once. There is one
login per agent, per computer. So N agents on M computers can use at most
**16 × N × M** connections.

- 2 agents on 2 computers: at most 64.
- 4 agents on 2 computers: at most 128.

PostgreSQL's default `max_connections` is 100. Set it in `postgresql.conf`
to at least 16 × N × M plus 10 spare. In normal use far fewer are open:
each pgengram process uses at most two and closes them when idle.

Then write the administrative URL ([section 6](#6-the-administrative-url))
and run setup ([section 7](#7-running-setup-and-checking-it-worked)).

## 5. Path C: a managed PostgreSQL service

In the provider's console:

1. Create a PostgreSQL 16, 17 or 18 instance.
2. Create a database named `pgengram`, or use the one you are given.
3. Note the admin user, its password, the host name and the port.
4. Restrict network access to your own addresses if the provider allows it.

Things to check:

- **Can your role create roles?** Some services do not give you a role
  with `CREATEROLE`, or restrict managing roles. The way to find out is to
  run `pgengram setup` (or `pgengram init`). If it fails with
  `installer_capability`, that service's role model is not usable as it is.
- **Passwords on some services.** pgengram normally never sends a login's
  password to the database, only a hashed form. Some services, Neon among
  them, accept only the password itself when a login is created. pgengram
  notices the refusal, sends the generated password inside the verified
  TLS connection, and prints `login_password_sent_in_clear_text`. Nothing
  is needed from you. The connection string a service gives you can be
  used as copied: pgengram raises a weaker `sslmode` to `verify-full`
  itself.
- **Poolers.** A pooler is a go-between that shares database connections.
  Many services give you two addresses: a direct one and a pooled one.
  - Put the **direct** address in the administrative URL. Setup creates
    roles and holds a lock for the whole session, which a pooler breaks.
  - Agents may use the **pooled** address. Pass it to setup:

    ```bash
    pgengram setup --dsn-file ~/pgengram-admin.url --host POOLED-HOST:PORT
    ```

    Leave `--host` out and agents use the direct address too, which always
    works.
  - The pooler must sign in to PostgreSQL as the same role the agent used.
    pgengram creates one role per agent, so a pooler that only knows a fixed
    list of users, or that connects as one shared role, will refuse them or
    mix them up. `pgengram doctor` shows `database_reachable_as_agent:
    false` if so; run setup again without `--host`.
  - This is tested against PgBouncer in transaction mode with prepared
    statements switched off. It has not been tested against any provider's
    own pooler.
  - If you run PgBouncer yourself, use `auth_type = scram-sha-256` and an
    `auth_query` that skips roles that may not sign in, so a revoked agent
    is refused at once:

    ```
    auth_query = SELECT rolname, CASE WHEN rolvaliduntil < now() THEN NULL ELSE rolpassword END FROM pg_authid WHERE rolname = $1 AND rolcanlogin
    ```
- **The certificate.** The URL must use `sslmode=verify-full`. If the
  provider's certificate is signed by a public authority, that is all. If
  the provider gives you a CA file to download, save it and add
  `&sslrootcert=/full/path/to/ca.crt` to the URL, or pass
  `--sslrootcert /full/path/to/ca.crt` to `pgengram setup`.
- **Connection limits.** Small plans allow few connections. See
  [connection limits](#connection-limits) above.
- **Sleeping databases.** Services that pause an idle database make the
  first call after a pause slow or fail; the agent is told to carry on
  without memory and try again.

The URL looks like this:

```
postgres://ADMIN_USER:PASSWORD@HOST:5432/pgengram?sslmode=verify-full
```

Then continue with sections 6 and 7.

## 6. The administrative URL

This one line is how pgengram, acting for you, logs in to prepare the
database and create agent logins.

The format is:

```
postgres://USER:PASSWORD@HOST:PORT/DATABASE?sslmode=verify-full
```

For example, for Path B:

```
postgres://pgengram_install:REPLACE-WITH-PASSWORD@db.example.net:5432/pgengram?sslmode=verify-full
```

With your own CA, add the CA file's full path (no spaces in the path):

```
postgres://pgengram_install:REPLACE-WITH-PASSWORD@db.example.net:5432/pgengram?sslmode=verify-full&sslrootcert=/Users/you/pgengram-ca.crt
```

Rules pgengram enforces:

- It must start with `postgres://` or `postgresql://`, in lower case, with
  no spaces.
- User, password, host and database must all be present.
- The only settings allowed after the `?` are `sslmode`, `sslrootcert` and
  `connect_timeout`.
- `sslmode=verify-full` always, with one exception: `sslmode=disable` for a
  database on this same computer, together with `--local-only`.
- One host only.

### Special characters in the password

Letters and digits are fine as they are. Anything else must be
URL-encoded, for example `@` becomes `%40` and `/` becomes `%2F`. This
prints the encoded form of a password you type at a hidden prompt:

```bash
python3 -c 'import getpass, urllib.parse; print(urllib.parse.quote(getpass.getpass("Password: "), safe=""))'
```

You should see the encoded password, for example `p%40ss%2Fw%3Ard%231`.
A password made with `openssl rand -hex 24` never needs encoding.

### Writing the file

1. Create the file empty and private.

   ```bash
   (umask 077 && touch ~/pgengram-admin.url)
   ```

   You should see nothing.

2. Open `~/pgengram-admin.url` in a text editor, paste the URL as a single
   line, and save.

3. Check the permissions.

   ```bash
   ls -l ~/pgengram-admin.url
   ```

   You should see `-rw-------`.

### Where to keep it

- Keep the URL in a password manager.
- The file is only needed while you run an owner command (`setup`, `init`,
  `agent issue`, `events …`, `erasure …`). You can delete it
  after setup and recreate it from the password manager when needed.
- Instead of a file you can paste it at a hidden prompt: run the command
  without `--dsn-file` in a terminal and pgengram asks for it.
- **Agents never get this URL.** pgengram creates a separate, narrow login
  for each agent and stores that in your operating system's keychain.

## 7. Running setup and checking it worked

```bash
pgengram setup --dsn-file ~/pgengram-admin.url
```

Add `--local-only` for Path A. To preview without changing any agent
settings, add `--dry-run` (the database is not contacted).

Setup does these things, in order:

1. Connects with the administrative URL and checks the server version and
   that your role may create roles.
2. Applies the migrations (the numbered SQL files that build the tables).
3. Creates a workspace called `personal`, or reuses it if it exists.
4. Registers this computer under its host name, or reuses it.
5. For each supported agent found on this computer, shows the changes to
   that agent's settings and asks you to type `yes`. Any other answer skips
   the agent.
6. After a yes, creates one login for the agent, stores it in the keychain
   and makes the changes. Existing files are backed up first.

You should see, at the end, `"deployment_id"`, `"workspace_id"`,
`"device_id"` and an `"installed"` list with one entry per agent, a skipped
one marked `"skipped"`. Agents that could not be set up are under `"failed"`
with the reason, and the command then ends with an error. Note the
workspace id; later commands need it. Running setup again is safe and
prints the same ids.

If setup says no agent was found, name them:
`--agents claude-code,codex,opencode,antigravity,grok` (any subset).

Now check.

1. Ask pgengram to test every installed agent.

   ```bash
   pgengram doctor
   ```

   You should see `"healthy": true` at the top level, and for each agent a
   check named `database_reachable_as_agent` with `"passed": true`.

2. Start a new session in one of your agents, inside a project folder, and
   do a little work. Then, in that same folder:

   ```bash
   pgengram sessions
   ```

   You should see the project's name and a `"sessions"` list with your
   session in it. Before any session it is an empty list, `[]`.

What is recorded, and the day-to-day commands, are in
[automatic-capture.md](automatic-capture.md).

## 8. Adding a second computer

This needs Path B or C. Install `pgengram` on the new computer first. If
you use your own CA, copy `ca.crt` there too.

### The simple way: run setup again

1. Recreate `~/pgengram-admin.url` on the new computer
   ([section 6](#writing-the-file)).
2. Run the same command.

   ```bash
   pgengram setup --dsn-file ~/pgengram-admin.url
   ```

   You should see the **same** `"workspace_id"` as on the first computer
   and a **new** `"device_id"`.

3. Delete the file from the new computer afterwards.

   ```bash
   rm ~/pgengram-admin.url
   ```

Setup tells computers apart by host name. If two of your computers have
the same host name, add `--device-alias NAME` with a different name on
each.

### Without the administrative URL on the new computer

Use this when the new computer should never hold the master key.

On the computer that has the administrative URL:

1. Register the new computer. Use the workspace id that setup printed.

   ```bash
   pgengram device register --dsn-file ~/pgengram-admin.url --workspace WORKSPACE_ID --alias laptop-b
   ```

   You should see a `"device_id"`.

2. Create logins for the agents that are on the new computer, and only
   those.

   ```bash
   pgengram agent issue --dsn-file ~/pgengram-admin.url --workspace WORKSPACE_ID --device DEVICE_ID --agent claude-code,codex --out ~/laptop-b.agents.json
   ```

   You should see `"login_names"` and `"descriptor_file"`. The file (a
   "descriptor") holds the new passwords. pgengram refuses to write it
   inside a git repository or over an existing file.

3. Move the file to the new computer over a channel you trust. Delete your
   copy.

On the new computer:

4. Install.

   ```bash
   pgengram install --all --descriptor ~/laptop-b.agents.json
   ```

   You should see the settings changes, a question per agent, and then
   `"credential_imported": true` for each. With your own CA add
   `--sslrootcert ~/pgengram-ca.crt`.

5. Check.

   ```bash
   pgengram doctor
   ```

   You should see `"healthy": true`.

`install --all` installs only the agents it finds on that computer. Once
every login in the file is used, the file is deleted and you see
`"descriptor": "deleted"`. If you see `kept with 1 unused credential(s)`,
a login was created for an agent that is not there: delete the file, and
on the owner computer run
`pgengram agent revoke --dsn-file ~/pgengram-admin.url --login NAME`.

If the new computer reaches the database under a different name or port,
add `--host HOST:PORT` to `agent issue`.

For one login per project instead, see
[per-project-logins.md](per-project-logins.md).

## 9. Looking after it

### Backups

A backup is one file made by PostgreSQL's own `pg_dump`.

**`pg_dump` must run as a superuser.** pgengram's tables are protected by
row-level security, and PostgreSQL refuses to dump them for an ordinary
role, including the `pgengram_install` role from Path B. You will see
`query would be affected by row-level security policy`, and the file left
behind is incomplete: delete it.

Path A:

```bash
mkdir -p ~/pgengram-backups && chmod 700 ~/pgengram-backups
```

```bash
docker exec pgengram-postgres pg_dump -U postgres -Fc -d pgengram > ~/pgengram-backups/pgengram-$(date +%F).dump
```

You should see nothing printed, and a new file in `~/pgengram-backups`.

Path B, on the server:

```bash
sudo -u postgres pg_dump -Fc -d pgengram -f /var/backups/pgengram.dump
```

You should see nothing printed, and the new file.

Path C: use the provider's own backups unless your admin user is allowed
to bypass row-level security.

A backup contains everything recorded, in clear text. Protect it like the
database. It does not contain the roles or the agent logins: those belong
to the server.

### Restore

The full procedure, with the reasons, is in
[operations.md](operations.md#restore-without-bringing-erased-content-back).
The short version for Path A, restoring on the same server:

1. Create a new, empty database beside the live one.

   ```bash
   docker exec pgengram-postgres createdb -U postgres pgengram_restored
   ```

   You should see nothing.

2. Restore into it.

   ```bash
   docker exec -i pgengram-postgres pg_restore -U postgres -d pgengram_restored --exit-on-error < ~/pgengram-backups/pgengram-2026-12-22.dump
   ```

   You should see nothing. Any output is an error.

3. If you have ever erased anything with `pgengram erase`, apply the
   erasure ledger now, so the backup does not bring erased content back.
   This is the `pgengram erasure reapply` step in
   [operations.md](operations.md#restore-without-bringing-erased-content-back).
   It needs a second URL file that names `pgengram_restored`.

4. Swap the databases.

   ```bash
   docker exec pgengram-postgres psql -U postgres -c 'ALTER DATABASE pgengram RENAME TO pgengram_old' -c 'ALTER DATABASE pgengram_restored RENAME TO pgengram'
   ```

   You should see `ALTER DATABASE` twice. Then `pgengram doctor` should be
   healthy again; the agents' logins keep working because they are on the
   same server.

To make step 3 possible later, export the ledger after each erasure and
keep it apart from your backups:

```bash
pgengram erasure export --dsn-file ~/pgengram-admin.url --out ~/pgengram-ledger/ledger-2026-12-22.json
```

You should see `"ledger_file"` and the path.

### Restoring onto a different server

Roles are not in the backup, so the new server must have them first.

1. On the new server, create the installing role and **two** empty
   databases owned by it: `pgengram` and a temporary `pgengram_roles`
   (Path B, steps 1 to 4).
2. Point a URL file at `pgengram_roles` and run
   `pgengram init --dsn-file FILE`. This creates the five group roles. You
   should see `"deployment_created": true`.
3. As a superuser, `pg_restore` the backup into the empty `pgengram`
   database, as above. Then drop `pgengram_roles`.
4. The old agent logins do not exist on the new server. On each computer,
   run `pgengram setup` with the new URL: it notices a stored credential
   the server no longer accepts and issues a new one. You should see `"credential_imported": true` and the
   same workspace id as before.

### Upgrades

1. Take a backup. There is no way to undo a migration.
2. Install the new `pgengram` on every computer.
3. Run setup (or `pgengram init`) once with the administrative URL.

   ```bash
   pgengram setup --dsn-file ~/pgengram-admin.url
   ```

   You should see the usual result. Any new migrations are applied first.

Never edit a migration that has been applied. pgengram stores a checksum
of each one and refuses a database that does not match
(`schema_mismatch`).

### How much space

A new, empty pgengram database is about 10 MB. Each recorded event (a
prompt, a tool call, a result) is one small row. Events are kept for
**90 days** by default; older ones are no longer shown.

See the current size (Path A):

```bash
docker exec pgengram-postgres psql -U postgres -d pgengram -Atc "select pg_size_pretty(pg_database_size('pgengram'))"
```

You should see a size such as `9542 kB`.

Change how long events are kept (1 to 3650 days):

```bash
pgengram events retention --dsn-file ~/pgengram-admin.url --workspace WORKSPACE_ID --days 30
```

You should see `"raw_event_retention_days": 30`.

Actually delete the events that are past that age, to get the space back:

```bash
pgengram events prune --dsn-file ~/pgengram-admin.url --workspace WORKSPACE_ID
```

You should see how many events and sessions were removed.

### Removing everything

1. On each computer, for each agent, take pgengram out of its settings.

   ```bash
   pgengram uninstall claude-code
   ```

   It asks you to type `yes`. You should see `"credential_removed": true`.

2. As a superuser on the database server, drop the database and the roles.
   For Path A, open the prompt with
   `docker exec -it pgengram-postgres psql -U postgres`.

   ```sql
   DROP DATABASE pgengram;
   SELECT format('DROP ROLE %I', rolname) FROM pg_roles WHERE rolname ~ '^pg[ae]_[0-9a-f]{24}$' \gexec
   DROP ROLE pgengram_host, pgengram_runtime, pgengram_admin, pgengram_exec, pgengram_owner;
   ```

   You should see `DROP DATABASE` and one `DROP ROLE` per role. For Path B
   also run `DROP ROLE pgengram_install;`.

3. Path A only: remove the container and, to destroy the data, the volume.

   ```bash
   docker rm -f pgengram-postgres
   ```

   ```bash
   docker volume rm pgengram-data
   ```

   Each prints the name it removed.

4. Delete `~/pgengram-admin.url` and any backups you no longer want.

## 10. Troubleshooting

Errors are printed as one JSON line with an `error_code`, an `error` and a
`fix_suggestion`.

| What you see | Cause | Fix |
|---|---|---|
| `insecure_connection`: "a remote database requires sslmode=verify-full" | The URL has no `sslmode=verify-full`. | Add `?sslmode=verify-full`. `sslmode=disable` is accepted only for this computer, with `--local-only`. |
| `insecure_connection`: "use sslmode=verify-full, or mark the credential local-only…" | Path A without `--local-only`. | Add `--local-only`. |
| `insecure_connection`: "user, password, host and database must all be explicit", or "parameter … is not allowed" | The URL is incomplete or has an extra setting. | Use the exact format in [section 6](#6-the-administrative-url). |
| "the secret file must be private; run chmod 600 on it" | Others can read the URL file. | `chmod 600 ~/pgengram-admin.url` |
| "could not connect to the database (TLS verification failed)" | The certificate is not trusted, or its name is not the host in the URL. | Connect by the name in the certificate. With your own CA, pass `--sslrootcert /full/path/ca.crt` to `pgengram setup`, or add `&sslrootcert=/full/path/ca.crt` to the URL. |
| "could not connect to the database (authentication failed)" | Wrong user or password, a password that needs URL-encoding, or no matching `pg_hba.conf` line. | Check the password and its encoding; check `pg_hba.conf`. |
| "could not connect to the database (server unreachable)" or "(timed out)" | The server is stopped, or the host, port or firewall is wrong. | Path A: `docker start pgengram-postgres`. Otherwise check the address and firewall. |
| `installer_capability`: "installer needs superuser, or CREATEROLE plus CREATE on the database" | The role in the URL may not create roles, or does not own the database. | Connect as the database owner role with CREATEROLE (no superuser needed). On a managed service this may mean the service is not usable. |
| `installer_capability`: "PostgreSQL 16 or newer is required" | The server is too old. | Use PostgreSQL 16, 17 or 18. |
| `credential_store_unavailable` | The operating system's keychain is locked or missing (common on a server with no desktop). | Unlock the keychain. For a database on this same computer only, you may set `PGENGRAM_CREDENTIAL_PROVIDER=file:/absolute/private/dir`. |
| `credential_unusable` | The `file:` store was asked to hold a login for a remote database. | Remote logins must be in the OS keychain. |
| `memory_unavailable`: "the memory database is unavailable; nothing was read or written" (in `doctor`, the `database_reachable_as_agent` check) | The database cannot be reached with the agent's login. | Start the database or fix the network, then `pgengram flush`. Events wait in a local queue meanwhile. |
| `schema_incomplete` | A migration was skipped and a later one applied, for example by applying single SQL files. | Do not apply the missing one now. Restore a backup from before the later one, then apply every migration in order. |
| `schema_mismatch` | An applied migration was edited, or the database is newer than this `pgengram`. | Do not edit applied migrations. Use a pgengram version that matches this database. |
| `schema_incompatible` | This computer's `pgengram` and the database are at different versions. | Upgrade pgengram, or run `pgengram setup` again to apply migrations. |
| `connection_limit`: "the database refused another connection" | One login is at its limit of 16, or the server is out of connections. | Close idle agent sessions and retry. If it persists, raise `max_connections` ([connection limits](#connection-limits)). |
| `access_denied` | The agent's login was revoked, expired, or does not exist on this server. | Run `pgengram setup` again: it replaces a stored credential the server no longer accepts. |
| "permission denied to grant role \"pgengram_owner\"" | Another role already installed pgengram on this server. | Use that same role, or a separate server. |
