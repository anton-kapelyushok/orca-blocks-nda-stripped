# Demo Technical Notes

## Registry And MySQL

The registry stores real OCI images:

```text
base-obd manifest     -> blob A' + blob B'
derived-obd manifest  -> blob A' + blob B' + blob C'
```

The blobs are stored once in the shared registry blob store. Multiple image
manifests can point to the same blobs. In the example above, the base image and
derived image both reference `A'` and `B'`; only `C'` is new user state.

MySQL does not store user files or blocks. It is a shared OverlayBD conversion
index. The important table maps a normal Docker filesystem chain to an
OverlayBD blob:

```text
registry/repo + chain_id -> overlaybd blob digest + size
```

That lets the converter decide:

```text
base chain already converted -> reuse existing OverlayBD blob
new user chain not found     -> convert and push only the new layer
```

This is why derived images can be incremental. The durable bytes are still in
the registry; MySQL is metadata that helps builders and nodes agree which
converted blobs already exist.

## Garbage Collection

The demo treats registry and MySQL state as mostly append-only; garbage collection is not implemented.

Deleting an image tag or manifest is not enough to reclaim bytes, because
multiple images can reference the same blobs. Reclaiming storage requires reachability tracking:

```text
live environment
  -> image manifest
  -> layer/blob digests
  -> OverlayBD metadata rows
  -> registry blobs
```

Minimum GC model:

| State | GC action |
| --- | --- |
| Env image tags/manifests | Delete expired/unneeded manifests. |
| Registry blobs | Let registry GC remove blobs no remaining manifest references. |
| OverlayBD MySQL rows | Remove rows no live image can need, or keep them as cache metadata with TTL. |
| Node-local caches | Evict independently by disk pressure/LRU; durable source is registry plus metadata DB. |
| containerd refs/snapshots | Prune stopped envs and stale local refs. |
