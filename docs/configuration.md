# Configuration

goplz has no settings file and ignores the settings that editors send. You
configure it with environment variables.

## goplz variables

| Variable | Effect |
|---|---|
| `GOPLZ_DAEMON=0` | Serve in the editor's process. Do not connect to the shared daemon. |
| `GOPLZ_HEAP=FILE` | The daemon writes a heap profile to FILE.1, FILE.2, and so on, each time it gets SIGUSR1. |

## Go variables

goplz runs the go command with the environment of the editor that
connected. Each editor session keeps its own environment, also when several
sessions share one daemon. So the usual Go variables apply per session:

- `GOFLAGS`, for example `GOFLAGS=-tags=integration` to check files with that build tag.
- `GOOS` and `GOARCH`, to check another platform.
- `GOWORK`, `GOPROXY`, `GOPRIVATE`, `GOTOOLCHAIN` and the other variables of the go command.

To use other values, start the editor with them, or set them in the
editor's settings for the language server environment.

## Directories

| What | Where |
|---|---|
| Daemon socket and log | `$XDG_RUNTIME_DIR/goplz-UID/`. If XDG_RUNTIME_DIR is not set: `$TMPDIR/goplz-UID/`, or `/tmp/goplz-UID/` |
| Index | `goplz/` in the user cache directory: `$XDG_CACHE_HOME` or `~/.cache` on Linux, `~/Library/Caches` on macOS |

UID is your numeric user id. The daemon uses the directories of the
environment that started it.

When the index is larger than 512 MB, goplz removes the least recently used
segments until the index is at 384 MB. Segments used in the last 10 minutes
stay. goplz checks the size at most once a minute. You can delete the index
directory at any time. goplz builds it again.

## Flags

goplz accepts and ignores the flags that editors pass to gopls, such as
`serve`, `-mode=stdio` and `-rpc.trace`. These commands are also available:

| Command | Effect |
|---|---|
| `goplz version` | Print the version. |
| `goplz help` | Print the usage. |
