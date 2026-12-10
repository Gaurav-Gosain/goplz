# How goplz works

goplz answers the same requests as gopls with much less memory. It does this
with four choices.

## One daemon per user

The `goplz` command that your editor starts is a small forwarder. It
connects to the goplz daemon of your user through a unix socket, and starts
the daemon if none runs. Then it copies LSP messages between the editor and
the daemon.

All editor sessions share the daemon: several editor windows, several
editors, and several worktrees of one repository. Each session keeps its own
environment, so the go command runs with the GOFLAGS, GOOS and other
variables of that editor.

Each goplz binary has its own daemon, keyed by a hash of the binary. Every
daemon stops 10 minutes after its last client leaves, so after an upgrade the
old daemon goes away by itself.

## Typed syntax only for open files

A full type check keeps a syntax tree and type information for every file of
a package. That data is many times larger than the source. goplz keeps it
only for the packages of the files that you have open. To answer about the
rest of the workspace, it reads the index.

The packages that open files import come from export data, which the go
command writes. Each workspace root, so each worktree, has its own set of
imported packages, and the sessions of that root share it. The daemon drops
the set of a root that no session used in 10 minutes. It also drops the least
recently used sets when they hold more than 384 MiB of export data together.
A session whose set was dropped loads a new one at its next request.

## Heavy work in short-lived workers

Whole-package type checks and indexing run in worker processes: `goplz -check`
and `goplz -index`. A worker does one job and exits, so the memory that the
job needed goes back to the operating system. The daemon keeps only the
results. When you change the signature of a function, a worker checks the
packages that import it, and the daemon publishes their diagnostics.

## A shared index on disk

The index holds the symbols, references and method sets of each file. It is
stored in segments on disk, keyed by the content of the file, and the daemon
maps them into memory. So:

- Two worktrees of one repository share every segment of the files that are
  the same in both.
- A new daemon starts on the index from the last run. It does not index the
  workspace again.
- The operating system can drop mapped pages that are not in use, and read
  them again when they are needed.

goplz also records the result of `go list`. At start it checks the size and
modification time of go.mod, go.sum, go.work, and of each directory and Go
file of the workspace modules. For a changed Go file, it compares the package
clause, the build constraints and the imports. It runs `go list` again only
when one of these changed.

## Known differences from gopls

- Implementation searches all standard library packages. gopls searches only
  the packages that the workspace depends on. So goplz can list more types,
  for example a type in os/signal for an interface of package context.
- Hover on a promoted field or method does not add the note that gopls adds,
  such as `// through *Package`.
- Call hierarchy on a builtin function, such as append or len, gives no
  item. gopls gives an item with no incoming or outgoing calls.

## What goplz does not do

goplz does not run analyses on the whole workspace. For packages that are
not open, it keeps no syntax trees and no full type information: it reads
their export data when an open package imports them. The README lists the
features that are not supported yet.
