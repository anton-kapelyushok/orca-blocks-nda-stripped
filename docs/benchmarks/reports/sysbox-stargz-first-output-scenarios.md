# Sysbox stargz first-output scenarios

Generated: `2026-06-08T14:20:51.842Z`

Each scenario starts a fresh Sysbox container and waits until containerd plus `containerd-stargz-grpc` are online. The timer for `First output` starts only after the node is online and after any scenario prefetch is complete.

| Scenario | Node online prep | Prefetch | Measured rpull | First output |
| --- | ---: | ---: | ---: | ---: |
| no_image_present | 1993 ms |  | 9623 ms | 10506 ms |
| parent_present | 1891 ms | 2035 ms | 9425 ms | 10173 ms |
| actual_present | 811 ms | 9579 ms |  | 1312 ms |

Workload: Alpine 3.22 base and a derived image with a 256 MiB data blob. Both images were prepared and optimized before the timed scenarios.
