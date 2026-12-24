# Contributing

You need Go, git and Docker (for throwaway test databases).

    scripts/testpg.sh up 17 3     # three disposable databases on this computer
    make verify                   # format, vet, build, all tests with -race
    make verify-host              # the host application tests on PostgreSQL 14 to 18
    make verify-all               # everything on 16, 17 and 18, then verify-host
    scripts/testpg.sh down

- For anything larger than a small fix, open an issue first.
- Tests use only the disposable databases. `DATABASE_URL` and `PG*` variables
  are ignored on purpose. Never point a test at a real database.
- Applied migrations are immutable. Add a new numbered file.
- Migrations must also run on PostgreSQL 14 and 15, for host applications.
  `migrate.Render` removes the SET and INHERIT options of role grants there.
- A change to access rules needs a failing isolation test first
  (`isolation_test.go`), run with separate database logins.
- Errors logged to stderr carry a `fix_suggestion`. Nothing logs a connection
  string or stored text.
- Support for a new agent starts from hook payloads recorded from the real
  program, with private content replaced by made-up values.

Contributions are accepted under the [Apache-2.0](LICENSE) licence.
