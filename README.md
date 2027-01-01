# GitHub Actions Firecracker CI

This Go project aims to run GitHub Actions jobs in Firecracker microVMs.
The repository currently contains the Go module and development tooling.
The checks run without Firecracker or KVM.

## Development

Install [Go](https://go.dev/dl/) 1.27 or newer, GNU Make, `curl`, and `shasum`.
From the repository root, run the same checks as GitHub Actions.

```sh
make check
```

The first lint or format run downloads the pinned version of
[golangci-lint](https://golangci-lint.run/) into `bin/`.
The [lint configuration](.golangci.yml) uses the standard linters plus
`gofmt` and `goimports`.

| Command | What it does |
| --- | --- |
| `make fmt` | Format Go files and organize imports in place. |
| `make lint` | Check module metadata, formatting, and lint rules without rewriting files. |
| `make build` | Compile all packages. |
| `make test` | Run all Go tests. |
| `make check` | Run lint, build, and test checks. |

## License

Licensed under the [GNU Affero General Public License, version 3 only](LICENSE)
(`AGPL-3.0-only`).
