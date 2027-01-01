# GitHub Actions Firecracker CI

This Go project aims to run GitHub Actions jobs in Firecracker microVMs.
The command currently prints help and build information. Building and testing
it requires neither Firecracker nor KVM.

The [runner registration design](docs/github-runner-registration.md) covers
signed HTTPS webhooks, REST polling and GitHub runner scale sets. The
[example YAML](config.example.yaml) shows how each pool would use a GitHub
App or personal access token. The CLI does not read configuration yet.

## Repository layout

The project uses a [single Go module](https://go.dev/doc/modules/layout) with
one directory per executable and private packages under `internal/`.

```text
cmd/
  firecracker-ci/
    main.go          Process entry point
docs/                Design proposals
internal/
  cli/
    cli.go           Argument parsing and command output
    cli_test.go      Command behavior and exit status tests
.githooks/           Local Git checks
.github/workflows/   GitHub Actions workflows
config.example.yaml  Proposed runner pool configuration
go.mod               Module path and Go version
Makefile             Development commands
```

Put tests alongside the package they exercise. Store fixtures in a package's
`testdata/` directory when needed.

## Development

Install [Go](https://go.dev/dl/) 1.27 or newer, GNU Make, `curl`, and `shasum`.
Run these commands from the repository root after cloning.

```sh
make hooks
make check
./bin/firecracker-ci --help
./bin/firecracker-ci --version
```

`make hooks` sets `core.hooksPath` to `.githooks` for this clone. If you already
manage Git hooks, call [the pre-commit script](.githooks/pre-commit) from your
existing hook instead. Make downloads the pinned version of
[golangci-lint](https://golangci-lint.run/) into `bin/tools/` on first use.

The hook checks staged changes for whitespace errors and runs `make check` on
a temporary copy of the index. Unstaged edits stay untouched. If a check fails,
fix the reported issues, review the diff, and stage the intended changes again.
GitHub Actions runs the same `make check` command.

| Command | What it does |
| --- | --- |
| `make fmt` | Format Go files, organize imports, and wrap long calls in place. |
| `make lint` | Check module metadata, formatting, and lint rules without rewriting files. |
| `make build` | Build each command under `cmd/` into `bin/`. |
| `make test` | Run all Go tests. |
| `make check` | Run lint, build, and test checks. |

## Go style

Keep lines within 100 columns, choose names that describe each value's role,
and keep functions focused. See the [Go style guide](AGENTS.md) for examples.
The [lint configuration](.golangci.yml) combines the standard Go checks with
naming and complexity rules, `gofmt`, `goimports`, and `golines`.

## License

Licensed under the [GNU Affero General Public License, version 3 only](LICENSE)
(`AGPL-3.0-only`).
