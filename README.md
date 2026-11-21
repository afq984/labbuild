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

Early development. Not usable yet.

## License

[Apache License 2.0](LICENSE).
