# GitHub Actions Firecracker CI

Run GitHub Actions jobs in single-use Firecracker microVMs on a Linux host.
Each pool listens for jobs, reserves capacity and gives each guest one
just-in-time runner configuration. The controller keeps its state in SQLite
so a restart can recover existing VMs and registrations.

| Pool source | How it receives work | Public listener |
| --- | --- | --- |
| `webhook` | Signed GitHub `workflow_job` deliveries with periodic REST recovery | HTTPS on a custom domain or public IP |
| `poll` | REST scans of active runs and jobs on an interval | None |
| `scale_set` | GitHub's runner scale set message session | None |

Choose a GitHub App installation or personal access token (PAT) for each
pool. One host can run all three sources. Use trusted private repositories
and restrict organization runner groups to the intended repositories and
workflows. Read the [host isolation requirements](docs/firecracker.md) before
running jobs.

## Getting started

Build with Go 1.27.3 or newer. The offline check works without KVM,
credentials, an open port or network access to GitHub.

```sh
make build
cp config.example.yaml config.yaml
./bin/firecracker-ci --check --config config.yaml
```

1. Follow the [Firecracker setup guide](docs/firecracker.md) to prepare a
   Linux host with KVM, one TAP per slot, a kernel and a clean guest image
   containing `firecracker-guest` and the GitHub Actions runner.
2. Edit [the example configuration](config.example.yaml). Set the actual
   paths, IDs, limits and credential files. The [registration guide](docs/github-runner-registration.md)
   covers permissions, pool selection, GitHub hooks and certificate setup.
   Remove the entire `webhook` section on outbound-only hosts.
3. For webhooks, point a DNS name or route a public IP to the host. Forward
   TCP 443 to the configured listener. Use an existing certificate or enable
   automatic issuance with Let's Encrypt. Register the logged URL and
   matching secret with GitHub. Leave SSL verification enabled.
4. Validate the edited YAML, then start the controller as its dedicated host
   account. With no path, `--check` and `--run` use `config.yaml`.

```sh
./bin/firecracker-ci --check
./bin/firecracker-ci --run
```

To run a workflow on the polling pool in the example, set
`runs-on: fc-test`. Stop the controller with SIGINT or SIGTERM. Live guests
keep running. Restart with the same private state directory to reconcile them.

## Repository layout

The project uses a [single Go module](https://go.dev/doc/modules/layout).

```text
cmd/firecracker-ci/      Host controller entry point
cmd/firecracker-guest/   Guest service and worker entry point
docs/                    Setup, configuration and operating guides
internal/cli/            Command flags and exit status
internal/config/         YAML loader, schema and validation
internal/firecracker/    VM lifecycle and host side of vsock
internal/github/         GitHub REST API, credentials and JIT registration
internal/guest/          Guest protocol and single-use worker admission
internal/runner/         Routing, capacity, SQLite state and recovery
internal/scaleset/       GitHub scale set adapter
internal/service/        Host service wiring and end-to-end tests
internal/webhook/        Signed HTTPS requests, TLS and ACME
```

Put tests alongside the package they exercise. Store fixtures in a package's
`testdata/` directory when needed.

## Development

Install [Go](https://go.dev/dl/) 1.27.3 or newer, GNU Make, `curl`, and `shasum`.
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
GitHub Actions runs the same `make check` command, then reports aggregate
coverage with the race detector enabled.

| Command | What it does |
| --- | --- |
| `make fmt` | Format Go files, organize imports, and wrap long calls in place. |
| `make lint` | Check module metadata, formatting, and lint rules without rewriting files. |
| `make build` | Build each command under `cmd/` into `bin/`. |
| `make test` | Run behavior, contract and end-to-end tests. |
| `make race` | Run the suite in shuffled order with the race detector. |
| `make coverage` | Measure coverage across packages and write `coverage.out`. |
| `make check` | Run lint, build, and test checks. |

The default suite uses local GitHub and certificate authority fixtures,
real SQLite databases and a Firecracker process stand-in. It requires no
credentials or KVM. The [opt-in KVM smoke test](docs/firecracker.md) boots
a real guest on a prepared Linux host.

## Go style

Keep lines within 100 columns, choose names that describe each value's role,
and keep functions focused. See the [Go style guide](AGENTS.md) for examples.
The [lint configuration](.golangci.yml) combines the standard Go checks with
naming and complexity rules, `gofmt`, `goimports`, and `golines`.

## License

Licensed under the [GNU Affero General Public License, version 3 only](LICENSE)
(`AGPL-3.0-only`).
