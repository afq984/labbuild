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
By default, actions run against the host's own `/usr`, so the host needs the
tools that the build's toolchains expect. Toolchains that Bazel downloads work
anywhere. Cached results stay valid across restarts and until the host's system
directories change, for example through a package update. Actions can instead
run on [root filesystems](#root-filesystems) that you prepare, for example from
container images.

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
one slot with the usual limits. `container-image` selects a
[root filesystem](#root-filesystems). labbuild rejects any other platform
property.

The connection is not encrypted, so only use this on a network you trust, or
tunnel it, for example with `ssh -L 8980:localhost:8980 build-host`.

To limit the memory and processes of actions, run labbuild in a delegated
cgroup; see [docs/running.md](docs/running.md).

Bazel sends a timeout only for tests (by test size, or `--test_timeout`);
compiles, links and other actions send none. Those get
`--default-action-timeout` (built-in: 1h), and an action that asks for more
than `--max-action-timeout` (built-in: 24h) is rejected. An action that runs
past its timeout is killed, fails the build, and is never cached.

## Root filesystems

Actions that run on the host see its `/usr`, `/bin`, `/lib`, `/lib64` and
`/etc`, so their outputs can depend on whatever the host has installed, and
every host update invalidates the cache. To isolate actions from the host,
give labbuild directories that hold unpacked root filesystems, with the tools
that the build's toolchains expect, and have the actions run there:

```sh
./labbuild serve ... \
  --rootfs docker.io/library/debian:13-slim=/srv/labbuild/roots/debian-13-slim \
  --default-rootfs docker.io/library/debian:13-slim
```

- `--rootfs NAME=DIR` offers the directory `DIR`, an absolute path, as the
  root filesystem `NAME`. Repeat it for more. The name ends at the first `=`.
  You choose the names; the reference of the image that a directory was made
  from is a good one.
- An action runs on a root filesystem when its platform property
  `container-image` is that root filesystem's name, exactly. labbuild rejects
  names it does not have.
- `--default-rootfs NAME` runs actions without `container-image` on that root
  filesystem instead of on the host. Then no action runs on the host. Without
  it, they run on the host.

An action on a root filesystem sees every top-level entry of the directory,
read-only, with top-level symlinks such as `bin -> usr/bin` kept as symlinks,
and nothing of the host's files. The exceptions are `/dev`, `/proc`, `/tmp` and
`/work`, which the sandbox provides as it does on the host: a minimal `/dev`,
the action's own processes, an empty private `/tmp`, and the build directory.
The action has no network, and runs as the user that runs labbuild, whom the
root's `/etc/passwd` usually does not know. The kernel and the CPU are still
the host's, so `OSFamily` and `ISA` are checked against the host.

labbuild fingerprints each root filesystem the way it fingerprints the host,
from the metadata of every file in it, at startup and every five minutes.
Results cached from a root filesystem stay valid until its directory changes.
To update a root filesystem, prepare a new directory and restart labbuild with
the name pointing to it, rather than changing a directory that is in use.

With Bazel, set the property on an execution platform and build with
`--extra_execution_platforms=//:debian`:

```starlark
platform(
    name = "debian",
    exec_properties = {"container-image": "docker.io/library/debian:13-slim"},
)
```

or, for every action whose platform sets no exec properties of its own:

```sh
bazel build //... \
  --remote_default_exec_properties=container-image=docker.io/library/debian:13-slim \
  ...
```

To prepare a root filesystem from a container image with podman:

```sh
podman create --name labbuild-rootfs docker.io/library/debian:13-slim
mkdir -p /srv/labbuild/roots/debian-13-slim
podman export labbuild-rootfs | tar -x -C /srv/labbuild/roots/debian-13-slim
podman rm labbuild-rootfs
```

Run `tar` as the user that runs labbuild, not as root, so that labbuild and
the actions can read every file. An unprivileged `tar` cannot restore the
image's file ownership: every file belongs to that user. It also drops setuid
and setgid bits, applies your umask to permissions, and cannot create device
nodes. Builds only read their root filesystem, so this rarely matters, and the
sandbox provides `/dev` itself.

## License

[Apache License 2.0](LICENSE).
