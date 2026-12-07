# Orca Blocks - Sandbox Research

This is the initial research repo I used to make the case for changing our sandbox runtime architecture at JetBrains. It contains experiments from May-June 2026 with different isolation, storage, and snapshotting approaches. There was a lot of implementation and migration work after this, but this is where it started.

The main questions were how to start environments without downloading an entire disk image, preserve their state across nodes, and understand the performance tradeoffs of each approach.

## What I Explored

- Firecracker microVMs and NBD-backed disks with lazy loading from S3.
- A custom block-storage backend with caching, writable overlays, and snapshots.
- Container-based alternatives using Sysbox, OverlayBD, and eStargz.
- Startup latency, disk I/O, and snapshot/resume behavior across these approaches.

## Where To Look

- [Benchmark results](docs/benchmarks/README.md) - archived measurements with setup details and caveats, including Firecracker file-versus-NBD comparisons.
- [Firecracker and NBD experiments](scripts/measure-firecracker-file-vs-nbd.py) - a comparison of file-backed disks and different NBD read strategies. Some supporting code is absent from this public copy.
- [Storage implementation](pkg/storage/) - lazy reads from object storage, caching, writable overlays, and snapshot commits. The [tests](pkg/storage/backend_test.go) cover reads, writes, commits, and resuming state across nodes.
- [Prototype services](cmd/) - experimental services used to explore how the pieces fit together.
- [Two-node demo](demos/overlaybd-two-node/README.md) and [architecture notes](demos/overlaybd-two-node/architecture.md) - the separate Sysbox/OverlayBD path, demonstrating lazy startup and preserving filesystem changes across nodes.

## Scope Of This Copy

This is a research prototype, not the later production implementation. Confidential material and private deployment details have been removed, and some examples contain placeholders or refer to components that are not included. The code and historical results are here to read and explore; the full set of experiments is not ready to run as-is.
