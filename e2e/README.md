# End-to-end test

This directory tests `labbuild serve` against a real Bazel client using a
minimal three-genrule workspace. It verifies that:

- Bazel can build against the server with a valid bearer token (logging
  `GetCapabilities` and `GetActionResult` RPCs), and that a build with a wrong
  token fails with an authentication error.
- With `--remote_executor`, the server runs the actions in its sandbox and the
  outputs have the expected contents. The third genrule writes a file in
  `/tmp` and prints its working directory, which covers the sandbox's `/tmp`
  and `/work`.
- After `bazel clean`, the same build is served from the action cache that
  those executions filled.

- With a systemd user manager, the server runs in a delegated cgroup and
  logs that it limits the actions. Without one it runs as it is.

Run it from the repository root with `./e2e/run.sh` (requires Go, Bubblewrap,
and either `bazel` or `bazelisk` in `PATH`).
