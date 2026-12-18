# goplz

goplz is a language server for Go. It speaks the Language Server Protocol on
stdin and stdout, so any editor that can run gopls can run goplz.

goplz keeps typed syntax only for the files you have open. Whole-package type
checks and indexing run in short-lived worker processes, and the index lives
on disk in memory-mapped segments that every session and every worktree
shares. One daemon per user serves all editor sessions.

## Numbers

Measured on one machine: Intel Core i7-10700 (8 cores, 16 threads), 32 GB RAM,
Linux. The workspace is the marmot repository (2327 Go files). gopls is
v0.24.0 with Go 1.27.4 and a warm file cache. The memory and latency rows of
gopls are from 2026-12-05; all other rows are from 2026-12-06. Both servers
ran under the same test client.

| Measure | gopls | goplz |
|---|---|---|
| Memory, one workspace after queries | 818 MB RSS, one client | 102 MB resident anonymous memory, five clients |
| Memory of a fresh server | | 27.5 MB resident anonymous memory |
| Definition, p50 / p99 | 0.4 / 305 ms | 0.35 / 3.0 ms |
| References, p50 / p99 | 25 / 321 ms | 1.07 / 15.5 ms |
| First answer after a restart | 4.1 s | 108 ms |
| Diagnostics in an open caller after a signature change, break / undo | 1136 / 1188 ms | 334 / 316 ms |
| Diagnostics in a closed caller after a signature change, break / undo | 1829 / 2211 ms | 1669 / 785 ms |

Definition, hover, references and implementation gave the same answers as
gopls on 102 queries on this repository. On a second repository of 5755 Go
files they also matched, except one references query that timed out while
the index was still building.

## Features

- Diagnostics: type errors in open files as you type, in the other files of
  their packages and in the packages that import them after a change, and
  the go vet analyzers.
- Hover, definition, type definition, references, implementation, document
  highlight and signature help.
- Document symbols and fuzzy workspace symbols.
- Completion of names in scope, members, imported packages and packages that
  are not imported yet (the completion adds the import).
- Formatting (gofmt) of a file or of a range, and organize imports.
- Inlay hints: the eight kinds of gopls (parameter names, variable types
  of :=, var and range, constant values, composite literal types and field
  names, inferred type arguments, ignored errors). The gopls "hints"
  setting selects them. Without it, parameter names and variable types
  show.
- Semantic tokens: names classified by the type check, plus keywords,
  comments, strings and numbers.
- Code actions: add a missing import, remove an unused import, fill a struct
  literal, and the suggested fixes of the analyzers.
- Rewrites: change the quotes of a string, invert an if statement, split or
  join a list on lines, remove a dot import, add the missing cases of a
  switch, add or remove struct tags, and remove or move a parameter.
- Call hierarchy: incoming calls from the references index, outgoing calls
  from the body of the function.
- Rename of objects declared in the workspace, also from the name in a doc
  comment. Prepare rename shows the name before the edit and refuses
  builtins, unsafe, "_" and import names.
- Folding ranges: comments, import and other groups, blocks, brackets, case
  bodies and raw strings, the same ranges as gopls.
- Selection ranges (expand selection): the syntax nodes around each cursor,
  innermost first.
- Document links: import paths to pkg.go.dev (with the module version from
  go.mod), and http and https URLs and issue references such as
  golang/go#123 in comments and strings.
- Code lenses: "run go generate" on a //go:generate line, and "run test"
  and "run benchmark" on tests when the client turns on the test lens
  (initializationOptions codelenses.test, off by default as in gopls).

Not yet supported: workspace-wide diagnostics, go.mod and go.work files, call
and type hierarchy, and Windows.

## Install

goplz needs the go command on PATH, as gopls does.

    go install github.com/Gaurav-Gosain/goplz/cmd/goplz@latest

Release archives for Linux and macOS (amd64 and arm64) are on the releases page.

## Editor setup

### Neovim (0.11 or later)

    vim.lsp.config('goplz', {
      cmd = { 'goplz' },
      filetypes = { 'go', 'gomod', 'gowork' },
      root_markers = { 'go.work', 'go.mod', '.git' },
    })
    vim.lsp.enable('goplz')

### Helix

In languages.toml:

    [language-server.goplz]
    command = "goplz"

    [[language]]
    name = "go"
    language-servers = ["goplz"]

### Zed

In settings.json:

    "lsp": {
      "gopls": {
        "binary": { "path": "/path/to/goplz" }
      }
    }

### Emacs

With eglot:

    (add-to-list 'eglot-server-programs '((go-mode go-ts-mode) . ("goplz")))

With lsp-mode:

    (setq lsp-go-gopls-server-path "goplz")

### Sublime Text

In LSP.sublime-settings (LSP package):

    "clients": {
      "goplz": {
        "enabled": true,
        "command": ["goplz"],
        "selector": "source.go"
      }
    }

## How it runs

The goplz command connects to the daemon of the current user and binary, and
starts it when none runs. The daemon stops after 10 minutes without clients.

| Variable | Effect |
|---|---|
| GOPLZ_DAEMON=0 | Serve in the editor's process, without the daemon. |
| GOPLZ_HEAP=FILE | The daemon writes heap profiles FILE.1, FILE.2, ... on SIGUSR1. |

goplz accepts and ignores the flags that editors pass to gopls, such as
serve and -mode=stdio. goplz version prints the version.

## License

BSD 3-Clause. See LICENSE.
