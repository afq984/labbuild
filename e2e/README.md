# End-to-end test

This directory tests `labbuild serve` against a real Bazel client using a
minimal two-genrule workspace. It verifies that Bazel can build against the
server with a valid bearer token (logging `GetCapabilities` and
`GetActionResult` RPCs) and that a build with a wrong token fails with an
authentication error.

Run it from the repository root with `./e2e/run.sh` (requires Go and either
`bazel` or `bazelisk` in `PATH`).
