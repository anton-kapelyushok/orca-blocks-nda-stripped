# Orca Blocks — Sandbox Research

Research repository investigating different approaches to running **isolated sandbox environments**, conducted in **May–June 2026**.

This repository is **highly unstructured**: a collection of experiments, scripts, demos, and notes—not a finished product or a ready-to-run project.

## Main Value

- **Proof that the concepts work:** demos exploring sandbox execution, lazy image loading, and preserving state across nodes.
- **A semi-working proof of concept:** experimental code showing how the pieces fit together, with incomplete paths and rough edges.

The research explores Firecracker microVMs, container isolation with Sysbox, lazy images with OverlayBD and eStargz, and a custom block-storage backend.

## Where To Look

- [Two-node demo](demos/overlaybd-two-node/README.md) — the main demonstration and its source.
- [Architecture and data flows](demos/overlaybd-two-node/architecture.md) — how the demo works.
- [Benchmark results](docs/benchmarks/README.md) — historical startup, disk-I/O, and snapshot/resume measurements.
- [Prototype services](cmd/) and [storage implementation](pkg/storage/) — the experimental implementation.

Confidential material and private deployment details have been removed. Some examples contain placeholders. This is not production-ready software.
