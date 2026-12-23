# One login per project

This is the stricter way to use pgengram: one credential for one agent, on
one computer, in one project. Nothing is recorded automatically; the agent
uses the memory tools when it needs them. It works beside
[automatic capture](automatic-capture.md).

You need a database (see [database setup](database-setup.md)) and its
administrative URL in a private file. Add `--local-only` to the owner
commands and to `connect` if the database is on this computer without TLS.

## Once, on the owner's computer

    pgengram init --dsn-file ~/pgengram-admin.url
    pgengram workspace create --dsn-file ~/pgengram-admin.url --name personal --policy personal
    pgengram project create   --dsn-file ~/pgengram-admin.url --workspace WS --key report-service --title "Report service"

Each command prints the id the next one needs.

## For each computer

On the owner's computer:

    pgengram device register --dsn-file ~/pgengram-admin.url --workspace WS --alias laptop-b
    pgengram device issue    --dsn-file ~/pgengram-admin.url --workspace WS --project PROJECT \
        --device DEVICE --client claude-code --out ~/laptop-b.descriptor.json

The descriptor holds the credential. Move it to the other computer over a
channel you trust, then delete your copy. If that computer reaches the
database by a different address, add `--host HOST:PORT` to `device issue`.

On that computer:

    pgengram connect --descriptor laptop-b.descriptor.json   # into the OS keychain; deletes the file
    cd ~/code/report-service
    pgengram bind --profile PROFILE_ID
    pgengram doctor --binding BINDING_ID

## Connect the agent

Claude Code, for this checkout only:

    claude mcp add pgengram -- pgengram mcp --stdio --binding BINDING_ID

Do not use `--scope project`: that writes the entry into the repository, and
a binding id only means something on your computer.

Codex, in `~/.codex/config.toml`:

    [mcp_servers.pgengram]
    command = "pgengram"
    args = ["mcp", "--stdio", "--binding", "BINDING_ID"]

Codex starts this in every folder. Outside the bound checkout the server
refuses to run, which Codex shows as a failed server.

## What a binding fixes

`bind` ties the credential to this checkout: its path, and the repository's
first commit. The server refuses to start from another directory or another
repository, and stops serving if the checkout changes under it. Nothing in a
repository, and nothing the agent says, can select a binding.

A second project, or a second agent in the same project, needs its own
`device issue`, `connect` and `bind`.

## Check it works

On one computer, in the checkout:

    pgengram handover --binding BINDING_A --title "Export times out" \
        --observed "times out at 30s on loopback" --next-step "profile the export query"

On the other:

    pgengram resume --binding BINDING_B --query "export times out"

## Sharing between your own projects

To let project B read decisions recorded in project A (same personal
workspace, one direction, nothing else):

    pgengram share grant --dsn-file ~/pgengram-admin.url --workspace WS --from PROJECT_A --to PROJECT_B --class decision

Only claims marked shareable when they were recorded are visible, labelled as
borrowed. `pgengram share revoke --share SHARE_ID` ends it at the next call.

## Remove it

    pgengram unbind --binding BINDING_ID      # this checkout only
    pgengram disconnect --profile PROFILE_ID  # credential, profile and its bindings

Then remove the entry from the agent, and have the owner run `pgengram device
revoke --dsn-file ~/pgengram-admin.url --workspace WS --device DEVICE`.
