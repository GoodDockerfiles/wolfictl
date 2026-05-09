# wolfictl

[![Documentation](https://godoc.org/github.com/wolfi-dev/wolfictl?status.svg)](https://pkg.go.dev/mod/github.com/wolfi-dev/wolfictl)
[![Go Report Card](https://goreportcard.com/badge/github.com/wolfi-dev/wolfictl)](https://goreportcard.com/report/github.com/wolfi-dev/wolfictl)

This is an enhanced version of the `wolfictl` CLI tool for working with Wolfi (the original repo is here: https://github.com/wolfi-dev/wolfictl ).

## The Enhancements

This enhanced version adds two new sub-commands under `wolfictl apk` and extends an existing one. All operate on the standard wolfi APKINDEX format (`https://packages.wolfi.dev/os/x86_64/APKINDEX.tar.gz` by default) and on individual `.apk` files (local paths or `http(s)://` URLs).

### New: `wolfictl apk cpall` — bulk-copy packages from an index

Like `wolfictl apk cp`, but copies all packages in the index (or a filtered subset) instead of requiring you to name each package on the command line. Supports pagination so you can pull a large repository in chunks, and a regex filter for selecting packages by name.

Flags:

| Flag | Default | Description |
|---|---|---|
| `-i, --index` | `https://packages.wolfi.dev/os/x86_64/APKINDEX.tar.gz` | APKINDEX URL to read |
| `-o, --out-dir` | `./packages` | Local directory to copy into (writes to `<out-dir>/<arch>/`) |
| `--gcs` | _(empty)_ | Read packages from a GCS bucket instead of the HTTP repo (`gs://bucket/path`) |
| `--latest` | `false` | Copy only the latest version of each package |
| `--limit` | `10` | Max packages to copy after `--offset` (`0` = no limit) |
| `--offset` | `0` | Skip this many packages from the start of the filtered, name-sorted set |
| `--package-filter` | _(empty)_ | Only copy packages whose name matches this Go regex (unanchored — use `^...$` for exact match) |

Examples:

```sh
# Default: copy the first 10 packages (alphabetical) into ./packages/x86_64/
wolfictl apk cpall

# Copy every "go-*" package, latest version of each, into ./mirror
wolfictl apk cpall --package-filter '^go-' --latest --limit 0 -o ./mirror

# Pagination: pull packages 100–199 of the filtered set
wolfictl apk cpall --package-filter '^lib' --offset 100 --limit 100
```

After copying, `cpall` rewrites a local `APKINDEX.tar.gz` in the output directory containing every `.apk` it finds there (across runs), so subsequent paginated runs accumulate into a usable local mirror.

Notable behavior:

- **Deterministic pagination.** Packages are sorted by name (then version) before `--offset`/`--limit` are applied, so the same `--offset N --limit M` always produces the same slice.
- **Bounded concurrency.** Downloads run in parallel with a cap of 16 in-flight requests.
- **Atomic writes.** Each `.apk` is downloaded to `<name>.part`, then `os.Rename`-d into place — an interrupted run can't leave a half-written file that a future run would mistakenly skip.
- **HTTP status validated.** A non-2xx response (404, 403, 5xx) is reported as an error rather than silently written into the `.apk` file.
- **Path-traversal guard.** Package filenames that would escape the output directory are rejected (defense for users running against untrusted indexes).
- **Resilient index rewrite.** Unparseable `.apk` files in the output directory are logged and skipped instead of aborting the local index rewrite.

### New: `wolfictl apk pi` — list files inside an `.apk` package

This command accepts either a local file path or an `http(s)://` URL. Produces a `tar -tv`-style listing of every entry across the apk's signature/control/data streams.

```sh
# Local file
wolfictl apk pi ./packages/x86_64/ca-certificates-bundle-20251003-r0.apk

# HTTP URL (e.g. taken from `wolfictl apk ls --full`)
wolfictl apk pi https://packages.wolfi.dev/os/x86_64/ca-certificates-bundle-20251003-r0.apk
```

Output:

```
-rw-r--r-- 0/0        392 2025-11-10 10:47 .PKGINFO
-rw-r--r-- 0/0      26034 2025-11-10 10:47 .melange.yaml
drwxr-xr-x 0/0          0 2025-11-10 10:47 etc/ssl/certs
Lrwxrwxrwx 0/0          0 2025-11-10 10:47 etc/ssl/cert.pem -> certs/ca-certificates.crt
-rw-r--r-- 0/0     222204 2025-11-10 10:47 etc/ssl/certs/ca-certificates.crt
```

### Enhanced: `wolfictl apk ls --package-filter`

The existing `wolfictl apk ls` command now accepts a `--package-filter` flag that takes a Go regex matched (unanchored) against package names. This composes with the existing exact-match `--package`/`-P` flag (intersection) and with `--latest`, `--newer-than`, `--full`, and `--json`.

```sh
# All "go-*" packages currently in the wolfi index
wolfictl apk ls https://packages.wolfi.dev/os/x86_64/APKINDEX.tar.gz --package-filter '^go-'

# Latest versions of anything matching "tls" or "ssl", as JSON
wolfictl apk ls https://packages.wolfi.dev/os/x86_64/APKINDEX.tar.gz \
  --package-filter '(tls|ssl)' --latest --json
```

### Bug fix: `wolfictl image apk` no longer pulls in the RPM cataloger

`wolfictl image apk` analyzes wolfi/chainguard images and only ever reads APK packages from the resulting SBOM, but it was using syft's default cataloger set, which includes the RPM cataloger. On newer RPM DB formats syft's RPM cataloger requires a sqlite driver, so running the command failed with:

```
ERRO unable to create SBOM: failed to run tasks: sqlite driver is required for cataloging newer RPM databases, none registered: sql: unknown driver "sqlite" (forgotten import?)
```

Fix: the command now explicitly removes the `rpm` cataloger via `cataloging.NewSelectionRequest().WithRemovals("rpm")` when building the syft `CreateSBOMConfig`. 


## Installation

You can install  `wolfictl` straight from its source code. To do this, clone the git repository and then run `go install`:

```bash
# Clone the repo

git clone git@github.com:wolfi-dev/wolfictl.git wolfictl && cd $_

# Install the `wolfictl` command

go install
```

## Commands

See the [wolfictl command reference](https://github.com/wolfi-dev/wolfictl/blob/main/docs/cmd/wolfictl.md)

## Docs

[Check so_name docs](./docs/check_so_name.md) - CI check for detecting ABI breaking changes in package version updates
[Update docs](./docs/update.md) - for detecting new upstream wolfi package versions and creating a pull request to update Wolfi

## Releases

This repo is configured to automatically create weekly tagged patch releases, mainly so that it can be more easily packaged in Wolfi itself.

Releases happen Monday at 00:00 UTC, and can be manually run as necessary.
