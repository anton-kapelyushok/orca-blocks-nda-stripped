# Firecracker vhost-user-blk Benchmark

Generated: `2026-06-08T13:31:46Z`

This compares Firecracker's built-in file-backed `virtio-blk` drive with a `vhost-user-blk` drive backed by `qemu-storage-daemon` over a Unix socket. It does not start the Orca stack.

| Backend | Mode | Throughput | IOPS | Guest Duration | Wall Time | Block | IO Depth | Direct | Readahead |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | --- | ---: |
| virtio-blk | sequential | 153 MiB/s | 153 | 1665 ms | 3513 ms | 1048576 | 1 | False | -1 |
| virtio-blk | random | 3.00 MiB/s | 1019 | 4018 ms | 5933 ms | 4096 | 1 | False | -1 |
| vhost-user-blk | sequential | 151 MiB/s | 151 | 1691 ms | 3398 ms | 1048576 | 1 | False | -1 |
| vhost-user-blk | random | 3.00 MiB/s | 925 | 4424 ms | 6267 ms | 4096 | 1 | False | -1 |

Workload: 256 MiB data file; sequential reads use 1 MiB blocks; random reads use 4,096 operations of 4 KiB each. Raw execution logs are omitted.
