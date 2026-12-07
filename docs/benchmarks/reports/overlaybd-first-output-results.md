# OverlayBD first-output and read benchmark

Generated: `2026-06-08T15:02:15.861Z`

The image contains a `256 MiB` `/data/bench.dat` blob. `Prefetch` is `ctr rpull --snapshotter overlaybd` with blob download disabled, then the command is timed separately. Byte columns are local content-store plus OverlayBD cache/snapshotter growth.

| Case | Operation | Prefetch | Rpull | Command | Throughput | IOPS | Prefetch bytes | Command bytes | Total bytes |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| cold | first_output |  | 83 ms | 324 ms |  |  | 0 B | 269.8 MiB | 269.9 MiB |
| metadata_prefetched | first_output | 53 ms |  | 345 ms |  |  | 136.0 KiB | 269.8 MiB | 269.9 MiB |
| metadata_prefetched | sequential | 56 ms |  | 4281 ms | 64 MiB/s | 64 | 140.0 KiB | 526.8 MiB | 527.1 MiB |
| metadata_prefetched | random | 128 ms |  | 7350 ms | 36 MiB/s | 9463 | 148.0 KiB | 526.8 MiB | 527.1 MiB |

Workload: 256 MiB data file; 1 MiB sequential reads; 65,536 random reads of 4 KiB; I/O depth 1; buffered I/O.
