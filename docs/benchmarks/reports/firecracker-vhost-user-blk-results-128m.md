# Firecracker vhost-user-blk Benchmark

Generated: `2026-06-08T13:34:20Z`

This compares Firecracker's built-in file-backed `virtio-blk` drive with a `vhost-user-blk` drive backed by `qemu-storage-daemon` over a Unix socket. It does not start the Orca stack.

| Backend | Mode | Throughput | IOPS | Guest Duration | Wall Time | Block | IO Depth | Direct | Readahead |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | --- | ---: |
| virtio-blk | sequential | 149 MiB/s | 149 | 854 ms | 2745 ms | 1048576 | 1 | False | -1 |
| virtio-blk | random | 6.00 MiB/s | 1703 | 19233 ms | 20982 ms | 4096 | 1 | False | -1 |
| vhost-user-blk | sequential | 129 MiB/s | 129 | 988 ms | 2944 ms | 1048576 | 1 | False | -1 |
| vhost-user-blk | random | 5.00 MiB/s | 1413 | 23187 ms | 24873 ms | 4096 | 1 | False | -1 |

Workload: 128 MiB data file; sequential reads use 1 MiB blocks; random reads use 32,768 operations of 4 KiB each. Raw execution logs are omitted.
