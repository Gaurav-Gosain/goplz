# Contributing

## Build and test

goplz needs Go 1.27 or later.

```sh
go build ./cmd/goplz
go vet ./...
go test ./...
```

The tests start real servers and workers, so they need the go command on
PATH. Linux and macOS are supported.

Before you send a change, run the checks that CI runs:

```sh
gofmt -l .
go vet ./...
GOOS=darwin go vet ./...
go test -count=1 ./...
go mod tidy -diff
go run honnef.co/go/tools/cmd/staticcheck@v0.8.2 ./...
(cd bench && go vet ./... && go run honnef.co/go/tools/cmd/staticcheck@v0.8.2 ./...)
```

## Try a change in your editor

Each goplz binary gets its own daemon. So you can build goplz into a new
path and point your editor at it, and your installed goplz keeps working:

```sh
go build -o /tmp/goplz-dev ./cmd/goplz
```

To debug without the daemon, start the editor with `GOPLZ_DAEMON=0`.
See [troubleshooting](troubleshooting.md) for the daemon log.

## Performance

A change that can affect memory or latency needs numbers. bench/ has the
benchmark behind the README table. See [bench/README.md](../bench/README.md).
Run it before and after the change on the same machine.

## Commits

- Use a conventional commit subject: `feat:`, `fix:`, `docs:`, `test:`,
  `ci:`, `perf:` or `refactor:`.
- Keep the subject to one short line. Put the details in the body, after a
  blank line.
- Add a test for a fix or a feature.

## License

By contributing, you agree that your contribution is licensed under the
BSD 3-Clause license of this repository.
