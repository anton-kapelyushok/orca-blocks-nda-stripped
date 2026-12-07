# Benchmark Results

Selected measurements from the June 2026 sandbox research, preserved for code review. These are historical experimental results, not current performance guarantees or a standardized benchmark suite. No benchmarks were rerun for this archive.

## Startup And Lazy Images

- [Runtime startup](reports/vmm-startup-benchmark-results.txt) — Docker, Firecracker, Cloud Hypervisor, and QEMU; runtime launch to first user output.
- [Fresh runtime comparison](reports/vmm-full-matrix-fresh-results.txt) — startup and file/NBD disk reads in one experiment.
- [Cold-image startup](reports/cold-image-startup-results.txt) — image preparation and startup through the custom block backend versus lazy container layers.
- [Workspace startup](reports/workspace-startup-results.md) — application-level startup under Docker, local VMs, and the custom block backend; workload identity redacted.
- [OverlayBD first output and reads](reports/overlaybd-first-output-results.md) — startup, prefetch, and local cache/storage growth.
- [Sysbox/eStargz first-output scenarios](reports/sysbox-stargz-first-output-scenarios.md) — absent, parent-present, and actual-image-present cache states.

## Disk I/O

- [Docker versus Orca](reports/docker-vs-orca-disk-fair.md) — sequential and random reads with cache-state notes.
- [File, loop device, and NBD](reports/file-vs-nbd-clean-results.txt) — buffered/direct reads across several I/O depths.
- [Firecracker file versus NBD](reports/firecracker-file-vs-nbd-after-results.txt) — exact-range reads versus full-chunk read amplification.
- [Firecracker virtio-blk versus vhost-user-blk](reports/firecracker-vhost-user-blk-results.md) — 256 MiB data file, using qemu-storage-daemon rather than the custom backend.
- [128 MiB variant](reports/firecracker-vhost-user-blk-results-128m.md) — a separate run with a different random-read operation count.
- [Sysbox/eStargz I/O](reports/sysbox-stargz-iops-results.md) — startup/pull time reported separately from the read benchmark.

## Snapshot And Resume Experiments

- [Docker layer resume](reports/docker-layer-resume-results.txt) — commit a filesystem change and read it on a second logical node.
- [eStargz layer resume](reports/stargz-layer-resume-results.txt) — lazy metadata pulls and preserved-state reads.
- [OverlayBD Docker runtime](reports/overlaybd-docker-runtime-results.md) — includes unsuccessful Sysbox and derived-image handoff attempts.
- [SQL-backed OverlayBD conversion](reports/overlaybd-sql-conversion-results.md) — base-layer reuse and incremental derived-image conversion.
- [OverlayBD start scenarios](reports/overlaybd-sql-start-scenarios.md) — publish-time conversion versus start-time work.

## Reading The Numbers

- Compare rows within their stated setup. Hardware, kernels, runtime versions, cache states, workloads, and timer boundaries differ across reports.
- First output, application readiness, pull time, setup time, and end-to-end startup are different measurements. Some setup or prefetch work is outside the timed interval.
- These are individual experimental runs, not statistically established rankings. Failed attempts and unfavorable results are retained.
- Measurements and technical caveats are preserved. Private host addresses, workload-image identifiers, and environment IDs are removed or replaced with placeholders. A placeholder is not the image or host that was measured.
- Raw execution logs, environment dumps, cost calculations, and business recommendations remain excluded. Some reports describe earlier implementations or scripts that are not in this copy.
