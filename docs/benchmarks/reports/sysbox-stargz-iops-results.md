# Sysbox stargz IOPS

Generated: `2026-06-08T14:03:56.993Z`

Each operation starts a fresh Sysbox container, starts containerd plus `containerd-stargz-grpc` inside it, then measures `ctr-remote images rpull` plus the container action. The local registry and eStargz image are prepared on the host.

| Runtime | Operation | Wall | rpull | Bench | Throughput | IOPS |
| --- | --- | ---: | ---: | ---: | ---: | ---: |
| sysbox-stargz | first_user_output | 10735 ms | 9855 ms |  |  |  |
| sysbox-stargz | sequential_read | 10410 ms | 9552 ms | 98 ms | 2597 MiB/s | 2597 |
| sysbox-stargz | random_read | 10776 ms | 9371 ms | 669 ms | 382 MiB/s | 97870 |

Benchmark image: 256 MiB data file; 65,536 random operations; I/O depth 1. This run reused an existing image rather than rebuilding or re-optimizing it.
