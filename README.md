# labbuild

labbuild is a [Remote Execution API](https://github.com/bazelbuild/remote-apis)
server for homelabs. It lets Bazel and other Remote Execution API clients run
build actions on machines you own.

Design goals:

- **Cache integrity first.** A bad output is only reachable from a bad input:
  clients cannot write the action cache, and actions are isolated from each
  other and from the host. See
  [docs/design/cache-integrity.md](docs/design/cache-integrity.md).
- **Simple to run.** One binary on one machine. Support for several machines
  will come later.
- **Use what the host has**, including GPUs.

## Status

Early development. A single host can serve as a remote cache and remote
executor for Bazel, but there is no TLS.
Actions run against the host's own `/usr`, so the host needs the tools that
the build's toolchains expect. Toolchains that Bazel downloads work anywhere.
Cached results stay valid across restarts and until the host's system
directories change, for example through a package update.

## Usage

labbuild needs Linux with [Bubblewrap](https://github.com/containers/bubblewrap)
installed and unprivileged user namespaces enabled. Put the data directory on a
filesystem with reflinks, such as Btrfs or XFS, so that input files are cloned
rather than copied.

Build and start the server:

```sh
go build ./cmd/labbuild
(umask 077 && head -c 32 /dev/urandom | base64 > token)
./labbuild serve --listen 0.0.0.0:8980 --data-dir /path/to/data --token-file token
```

Then build with Bazel from another machine:

```sh
bazel build //... \
  --remote_executor=grpc://build-host:8980 \
  --remote_header="authorization=Bearer $(cat token)" \
  --remote_cache_compression \
  --remote_upload_local_results=false
```

On slow links, `--remote_cache_compression` reduces transfers for compressible
build inputs and outputs.

Platforms that set the standard `OSFamily` and `ISA` exec properties work:
labbuild accepts them when the host satisfies them. It also accepts Bazel's
`resources:cpu` and `resources:memory` (in MiB) when it can give that much
(`--jobs` CPUs, `--action-memory` of memory), but each action still runs in
one slot with the usual limits. It rejects any other platform property.

The connection is not encrypted, so only use this on a network you trust, or
tunnel it, for example with `ssh -L 8980:localhost:8980 build-host`.

To limit the memory and processes of actions, run labbuild in a delegated
cgroup; see [docs/running.md](docs/running.md).

## License

[Apache License 2.0](LICENSE).
