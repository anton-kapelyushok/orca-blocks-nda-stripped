# Orca Blocks MVP

This standalone distribution preserves the storage prototype, demo source, and technical documentation. Private deployment details, raw environment logs, pricing material, and commercial planning documents are excluded. Git history starts with this distribution rather than inheriting earlier repository content.

This is a local-development prototype: it has no authentication or encryption and includes example service credentials. Do not expose it directly to the internet or use those credentials in a deployed environment.

This repository contains a local Docker Compose prototype for the hard storage path of a remote-execution block backend. It emulates two execution nodes with independent persistent local caches, MinIO as durable S3-compatible chunk storage, and Postgres metadata for volumes, snapshots, and scheduling hints.

ublk, auth, encryption, Kubernetes, and advanced prefetch are intentionally out of scope. Firecracker is present as an MVP runtime for proving the lazy block path, not yet as a production VM product. The current runtimes are thin test/debug surfaces over the storage package. The Firecracker path uses vhost-user-blk to expose an image root filesystem backed by the storage package.

## Demo Source And Documentation

For code review, start with the [two-node demo](demos/overlaybd-two-node/README.md), its [architecture and data flows](demos/overlaybd-two-node/architecture.md), and the [registry and garbage-collection notes](demos/overlaybd-two-node/demo.md). The demo explores a separate Sysbox/OverlayBD path; it is not the Docker Compose storage backend described below. Deployment values are redacted placeholders, and no setup is needed to read the code.

## Architecture

- `control-service`: creates volumes and schedules sessions. It tracks `last_node` in Postgres and prefers that node when it is healthy.
- `node-1` and `node-2`: expose the block backend HTTP API and run per-session vhost-user-blk sockets for Firecracker root disks. Each node has its own Docker volume mounted as `/cache`.
- `minio`: stores immutable chunks under `chunks/{sha256}` and snapshot manifests under `manifests/{snapshot_id}.json`.
- `toxiproxy`: sits between nodes and MinIO so integration tests can add latency, bandwidth limits, or failures to the S3 path.
- `postgres`: stores volume metadata, latest snapshot pointers, snapshot records, and last-node hints.
- `pkg/storage`: reusable storage engine for chunk math, manifests, lazy reads, dirty overlays, commits, local cache lookup/fill, and LRU eviction.

## Commands

```sh
make up
make test
make demo
make down
make clean
```

The services are exposed on host ports `18080` (control), `18081` (node-1), `18082` (node-2), `19000` (MinIO API through Toxiproxy), `19001` (MinIO console), `19002` (direct MinIO API for debugging), and `18474` (Toxiproxy control API).

## Remote Linux/KVM Dev

Firecracker development needs Linux KVM. You can keep editing locally and run the KVM-dependent loop on a reachable Linux VM:

```sh
make remote-authorize-key REMOTE_HOST=dev@vm.example.com
make remote-check REMOTE_HOST=dev@vm.example.com
make remote-setup REMOTE_HOST=dev@vm.example.com
make remote-test REMOTE_HOST=dev@vm.example.com
make remote-demo REMOTE_HOST=dev@vm.example.com
```

For a forwarded SSH port, prefer the single `REMOTE_PORT` knob:

```sh
make remote-check REMOTE_HOST=dev@vm.example.com REMOTE_PORT=2222
make remote-setup REMOTE_HOST=dev@vm.example.com REMOTE_PORT=2222
make remote-test REMOTE_HOST=dev@vm.example.com REMOTE_PORT=2222
```

`remote-authorize-key` installs your local SSH public key, defaulting to `~/.ssh/id_ed25519.pub`, into the remote user's `authorized_keys`. `remote-setup` first installs a dev-VM sudoers rule for the remote user so repeated setup runs do not prompt for a password, then verifies `/dev/kvm`, installs Docker Compose and development packages, enables Docker, and checks that containers can see `/dev/kvm` and `/dev/net/tun`. If Docker only works through `sudo` immediately after setup, log out and back in or run `newgrp docker`.

Useful knobs:

```sh
REMOTE_HOST=dev@vm.example.com
REMOTE_PORT=2222
REMOTE_DIR=~/orca-blocks
LOCAL_PUBLIC_KEY=~/.ssh/id_ed25519.pub
REMOTE_SSH_OPTS="-p 2222"
REMOTE_TTY_SSH_OPTS="-tt"
REMOTE_SCP_OPTS="-P 2222"
REMOTE_RSYNC_SSH_OPTS="-p 2222"
```

## Runtimes

`runtime:"http-block"` is the default. The HTTP read/write endpoints call the storage backend directly. This is useful for storage tests, cache demos, and debugging.

`runtime:"firecracker"` boots a previously built image root filesystem directly as the VM root disk. Firecracker receives a single root drive through `vhost-user-blk`; node-service backs that socket with the Orca storage backend, so guest reads resolve through dirty overlay, node-local cache, and MinIO. The supported modes are `image-rootfs-run` for one-shot payloads and `image-rootfs-tty` for interactive sessions.

## Firecracker Assets

Firecracker needs only the Firecracker binary and a compatible kernel in `firecracker-assets/`. The guest rootfs is not a separate local file at runtime; it is the image volume snapshot exposed through `vhost-user-blk`.

```sh
make remote-firecracker-assets REMOTE_HOST=dev@vm.example.com REMOTE_PORT=2222
```

`runtime:"firecracker"` keeps per-session debug data on the selected node under `/sessions/firecracker/{session_id}`. The retained directory includes `firecracker.json`, `firecracker.log`, `serial.log`, `vhost-user-blk-stats.json`, and `timings.json` with step durations for preflight, vhost-user-blk startup/shutdown, VM run, flush, and commit. Durable cross-node truth is the volume snapshot/chunk manifest path in MinIO. In Compose these debug directories are backed by per-node persistent volumes, separate from the chunk cache volumes.

Run the focused image-rootfs demo test from your Mac against the Linux VM:

```sh
make remote-env-api-test REMOTE_HOST=dev@vm.example.com REMOTE_PORT=2222 COMPOSE_BUILD=true
```

`make demo` prints the validation flow:

- volume created
- session started on node-1
- write completed
- snapshot committed
- resume on node-1 with cache hits
- resume on node-2 with cache misses and MinIO fetches
- final read data equals originally written data

## Node API

Each node exposes:

```text
POST /volumes/create
POST /sessions/start
GET  /sessions/{id}/read?offset=&length=
PUT  /sessions/{id}/write?offset=
POST /sessions/{id}/commit
POST /sessions/{id}/stop
GET  /sessions/{id}/stats
```

The control service exposes:

```text
POST /volumes/create
GET  /volumes/{id}
POST /sessions/start
POST /scheduler/force
GET  /nodes
```

`POST /sessions/start` accepts `{"volume_id":"...", "force_node":"node-1", "runtime":"http-block"}` for deterministic tests. Without `runtime`, sessions default to `http-block`. Without `force_node`, the scheduler prefers the volume's healthy `last_node`, then falls back to another healthy node.

## Storage Semantics

A virtual volume has a `volume_id`, `size_bytes` defaulting to 10 GiB, `chunk_size` defaulting to 4 MiB, and a latest snapshot pointer. A snapshot manifest maps `chunk_index` to `chunk_id`, where `chunk_id` is the SHA-256 digest of the immutable chunk bytes. Missing manifest entries read as zero-filled chunks.

Reads check the dirty session overlay first, then local node cache, then MinIO, then zero-fill. Writes materialize the base chunk on first write, patch bytes into it, and mark it dirty. Commit hashes dirty chunks, uploads missing immutable chunks to MinIO, writes a new manifest, updates the latest snapshot pointer, keeps committed chunks in the local cache, and clears dirty state.

The dirty session overlay is disk-backed under each node's local cache volume at `dirty-sessions/{session_id}/{chunk_index}`. The node still tracks dirty chunk indexes in memory while the session is active, but the patched chunk bytes are written to disk until commit or stop. Commit reads those dirty chunk files, writes immutable chunks/manifests, then clears the overlay directory.

Commit processes dirty chunks in bounded batches. The default batch is 16 chunks, configurable with `COMMIT_BATCH_CHUNKS`. This keeps commit memory bounded now and leaves a clean path to make remote uploads asynchronous later.
