# Troubleshooting

## Find the daemon and its log

The daemon listens on a socket in `$XDG_RUNTIME_DIR/goplz-UID/`. If
XDG_RUNTIME_DIR is not set, the directory is in `$TMPDIR` or `/tmp`. Each goplz binary has its own daemon. The socket and
the log carry a hash of the binary:

```sh
ls "${XDG_RUNTIME_DIR:-${TMPDIR:-/tmp}}/goplz-$(id -u)/"
# lsp-84ec6a1cc8f98224.sock  lsp-84ec6a1cc8f98224.log
```

The log records each package check with its timings, the index builds and
any errors:

```text
check example.com/demo (1 files): parse 61µs, go list 536ms, type check 4ms
indexed 2 packages in 125ms
checking 1 importers of example.com/demo/greet
```

## Restart the daemon

Stop the daemon process. The next editor session starts a new one.

```sh
pkill -f 'goplz -daemon'
```

This also ends the sessions that use it. Restart the language server in
each editor, or restart the editor. The daemon also stops by itself after
10 minutes without clients.

A new goplz binary does not reuse the daemon of the old binary. Its hash is
different, so it starts its own daemon. The old daemon stops after 10
minutes without clients.

## Check without the daemon

To find out if a problem comes from the daemon, start the editor with
`GOPLZ_DAEMON=0`. goplz then serves in the editor's process.

If goplz cannot reach or start the daemon, it serves in the editor's process
and writes this line to stderr:

```text
goplz: no shared daemon, serving in this process: ...
```

Most editors show the stderr of the language server in their LSP log.

## No diagnostics or no answers

- Make sure that the go command is on the PATH of the editor. goplz runs
  `go list` to load packages.
- Make sure that the file is in a module: a go.mod file must be in its
  directory or in a parent directory.
- Read the daemon log. A failed `go list` shows there.
- Files that build constraints exclude get no type check. Set `GOFLAGS=-tags=...`
  in the editor's environment to include them.

## Symlinked workspaces

You can open a workspace through a symbolic link, for example a directory
under `/tmp` on macOS, which is `/private/tmp`. The go command reports
resolved paths. goplz maps them back, so locations in answers use the path
that the editor opened.

## Old results after a branch switch

goplz detects changed files from their size and modification time, and from
the file events that the editor sends. If results stay wrong, delete the
index and restart the daemon:

```sh
rm -rf ~/.cache/goplz              # Linux
rm -rf ~/Library/Caches/goplz      # macOS
pkill -f 'goplz -daemon'
```

## The editor says that the server stopped

An internal error in goplz ends only the session that had it. The daemon and
the other sessions continue.

1. Restart the language server in the editor. The new session reads its
   state again and gives correct results.
2. Search the daemon log for `panic in`. The lines after it show where the
   error occurred.
3. Report the problem with those lines.

## Report a problem

Open an issue with the output of `goplz version`, `go version`, your
editor and its version, and the end of the daemon log.
