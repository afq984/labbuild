# Cache integrity

labbuild's central promise is that **a bad output is only reachable from a bad
input**. If the action cache says that action `A` produced output `O`, then `O`
came from executing `A`, in isolation, in the environment that `A` selects.

"Input" here means everything the action digest covers: the command, the input
files, and the platform properties that select an execution environment. If any
of those are wrong, the output may be wrong too. Nothing else should be able to
make it wrong: not another client, not another action, and not a change to the
worker host.

This document lists the rules that uphold that promise. Code that touches the
action cache, the CAS, or action execution should be read with these rules in
mind.

## Threat model

Not trusted:

- **Clients.** A client may upload arbitrary blobs, request any action, and send
  malformed requests.
- **Actions.** An action runs arbitrary code. It may try to modify its inputs,
  touch other actions' files, tamper with the worker's storage, leave processes
  running, reach the network, or use output symlinks to read host files.

Trusted:

- The labbuild binaries, the host kernel, the administrator's configuration, and
  the execution environments (root filesystems) the administrator installs.

Out of scope for now:

- Sandbox escapes through kernel bugs. Stronger runners (gVisor, VMs) can be
  added behind the same interface later.
- Denial of service, and confidentiality between clients: any authenticated
  client may read any blob whose digest it knows.

## Rules

### 1. Only the executor writes the action cache

The Remote Execution API lets clients store results with `UpdateActionResult`.
labbuild rejects that call with `PERMISSION_DENIED` and advertises
`update_enabled: false` in its capabilities. Action cache entries are written
only by labbuild itself, after one of its own workers has executed the action.

Bazel users should set `--remote_upload_local_results=false` to avoid warnings
about the rejected uploads.

### 2. Every CAS write is verified

Every path that adds a blob to the CAS hashes the received bytes and rejects the
write if they do not match the claimed digest. A blob becomes visible once it
has been verified. The disk store makes it durable shortly after. After an
unclean shutdown, blobs that were still awaiting persistence are verified again
before use. A valid published blob is never replaced. SHA-256 is the only
supported digest function for now.

### 3. The execution environment is part of the cache key

The action cache is keyed by the action digest, which the client computes.
`GetActionResult` receives only that digest, so anything that affects the output
but is not part of the action must be accounted for by labbuild.

- Every action resolves, through its platform properties, to exactly one
  configured environment: the root filesystem environment that its
  `container-image` property names, or the default environment if it has no
  such property. The default is the host environment, unless the administrator
  makes a root filesystem environment the default. Unknown platform properties
  and unknown `container-image` names are rejected rather than ignored.
- Each environment has a **fingerprint** covering everything the worker
  contributes to the execution: the contents of the root filesystem, the
  runner's version, the OS and architecture, and the GPU driver version when the
  action uses a GPU.
- Each action cache entry records the environment and the fingerprint it was
  produced under. A lookup resolves the action's platform again, from the
  `Action` in the CAS, and is a cache miss unless the action now selects the
  same environment and that environment still has the recorded fingerprint.
  Checking the recorded environment alone would not do: when the administrator
  changes the default, an action without `container-image` must not get what it
  produced on the old default, even if that environment still exists unchanged.
- The names of root filesystem environments are chosen by the administrator,
  for example the reference of the image a root filesystem was exported from,
  and a name can be remapped to another directory. A name only selects an
  environment. What ties a cached result to the content of a root filesystem is
  the fingerprint, which changes when the name is remapped.
- The host environment runs actions on the host's own `/usr`, `/bin`, `/lib`,
  `/lib64` and `/etc`. A root filesystem environment runs them on a directory
  that the administrator prepared, for example by exporting a container image.
  Neither has a content digest. Instead, the fingerprint of each is a hash of
  the metadata of everything below its directories (type, permissions, size,
  modification and change time, symlink targets), plus the sandbox version,
  Bubblewrap's version, the OS, architecture, kernel release and CPU (vendor,
  model, stepping and feature flags, because compilers can emit code for the CPU
  they run on). A root filesystem environment shares the kernel and the CPU with
  the host. The change time cannot be set by unprivileged programs, so any
  change to a file alters it. labbuild computes the fingerprints at startup and
  every five minutes, so they survive restarts but follow a package update or a
  change to a root filesystem. A result is cached only if the fingerprint is
  unchanged since its execution started.

### 4. Actions are isolated from each other and from the worker

- Each action gets a fresh build directory. Input files are copy-on-write clones
  (reflinks) or plain copies of CAS files, never hardlinks, so an action that
  modifies an input changes only its own copy.
- Each action runs in its own sandbox: separate user, mount, PID, IPC, UTS and
  network namespaces, a read-only root filesystem taken from its environment,
  and a private `/tmp`. The sandbox has no network access and cannot see the
  CAS, other build directories, or labbuild's sockets.
- When the action exits or times out, labbuild kills the init process of the
  sandbox's PID namespace, which takes down every process in it, and waits
  until all are gone, so nothing outlives the action. When labbuild has a delegated cgroup, each action also runs in
  its own cgroup with memory and process limits. Teardown does not depend on
  it.
- Nothing survives from one action to the next: no persistent workers, no shared
  caches, and no reused sandboxes.

### 5. Outputs are collected defensively

- Outputs are read only after every process of the action has exited.
- Output paths are resolved inside the build directory without following
  symlinks out of it. Symlinks among the outputs are recorded as symlinks and
  never dereferenced.
- Each output file is collected through a single open file descriptor. The CAS
  hashes its copy before publishing it.
- Path names in input trees and output paths are validated: no `..`, no absolute
  paths, no empty components.

### 6. Only clean results are cached

- Results with a non-zero exit code, timeouts, worker errors, and actions marked
  `do_not_cache` are never cached.
- An action cache lookup checks that every blob the result references is still
  in the CAS. If any is missing, the lookup is a cache miss.

### 7. Every request is authenticated

Remote execution means running arbitrary code on the host. Every RPC, including
reads, requires a credential.

## Multiple hosts

labbuild runs on a single host today. When it supports several, these rules
keep the promise intact without hosts having to trust each other:

- A server writes only its own action cache. It never imports or replicates
  another server's entries.
- Blobs fetched from another server's CAS are verified like any other write.
- Which servers' caches to use is the client's decision. Because entries are
  keyed by content, a result is valid for its exact inputs no matter which host
  produced those inputs.

## Known limitations

- **Nondeterministic actions.** If an action can produce different outputs from
  the same inputs, whichever result was produced first is cached. Executing with
  `skip_cache_lookup` replaces it with a fresh result.
- **Host and root filesystem updates.** Fingerprints are refreshed
  periodically, so an update that lands between two checks can be attributed
  to the old fingerprint until the next check. Stop labbuild while updating
  the host, or restart it right after. Update a root filesystem by preparing a
  new directory and restarting labbuild with the name pointing to it.
- **GPUs** are shared hardware. The GPU driver is host state; it is covered by
  the environment fingerprint, but GPU computations are often nondeterministic.
