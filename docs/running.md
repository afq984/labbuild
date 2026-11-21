# Running labbuild

## Resource limits need a delegated cgroup

Actions can use all the memory of the host: a few large links or browser
instances running in parallel are enough. When labbuild runs in a delegated
cgroup v2, it puts every action in a cgroup of its own with a memory limit, no
swap, and a limit on processes. All actions together have a total memory limit
that leaves room for the server and the host. An action that exceeds its memory
limit is killed, and its result says so.

Without a delegated cgroup, labbuild logs "running actions without resource
limits" at startup and runs actions without limits. Cache integrity does not
depend on it.

labbuild uses only the kernel interface (Linux 5.19 or newer). The cgroup it
starts in must be a cgroup2 directory that its user may write, with `memory`
and `pids` in its `cgroup.controllers`. labbuild takes it over: it moves every
process in it into a `server` child, which the kernel requires before the
controllers can be enabled for children, and creates an `actions` child.
Action cgroups that an earlier labbuild left behind are killed and removed at
startup.

Flags, with sizes such as `16G`, `512M` or plain bytes:

- `--action-memory`: limit per action, default 25% of physical memory.
- `--total-action-memory`: limit for all actions together, default 90%.

An action can have 16384 processes and threads.

## systemd system service

```ini
[Unit]
Description=labbuild
After=network.target

[Service]
User=labbuild
Delegate=yes
ExecStart=/usr/local/bin/labbuild serve --data-dir /var/lib/labbuild \
    --token-file /etc/labbuild/token --listen 0.0.0.0:8980 \
    --action-memory 16G --total-action-memory 100G
StateDirectory=labbuild

[Install]
WantedBy=multi-user.target
```

`Delegate=yes` hands the service's cgroup to its user. Create the user with
`useradd --system labbuild` and make the token file readable by it.

## systemd user manager

For a trial run without a service, use a scope. It needs a running user
manager, for example through `loginctl enable-linger`:

```sh
systemd-run --user --scope -p Delegate=yes --expand-environment=no \
    labbuild serve --data-dir /path/to/data --token-file token
```

## Other init systems

Create a cgroup, give the labbuild user ownership of it, and start labbuild
inside it. As root, with cgroup v2 mounted at `/sys/fs/cgroup`:

```sh
cg=/sys/fs/cgroup/labbuild
mkdir $cg
chown labbuild $cg $cg/cgroup.procs $cg/cgroup.subtree_control $cg/cgroup.threads
echo "+memory +pids" > /sys/fs/cgroup/cgroup.subtree_control  # in the parent
echo $$ > $cg/cgroup.procs
exec setpriv --reuid labbuild --regid labbuild --init-groups \
    labbuild serve --data-dir /path/to/data --token-file token
```

The shell enters the cgroup before it starts labbuild, so labbuild is inside
it. The kernel's "no internal process" rule applies to the parent: enabling
controllers for its children only works if the parent has no processes of its
own, unless it is the root cgroup.
