# OverlayBD Workspace Master/Slave Demo

> Code-reading sample: deployment addresses and image names are placeholders. The original demonstration flow is retained for review, not provided as a ready-to-run environment.

Interactive demo for the single-tenant Docker/Sysbox/OverlayBD path.
See [architecture.md](architecture.md) for the component map and data flow.

The topology names are intentional:

- `master`: the node that hosts the registry, default `root@node-a.example.com`.
- `slave`: the second runtime node, default `dev@node-b.example.com`.

The local Python runner only orchestrates SSH, confirmations, and timing tables.
By default, the confirmation prompt stays compact and only shows which remote
script will run. Add `--show-commands` to print the expanded SSH command and the
main remote commands, such as `ctr rpull`, `ctr run`, `overlaybd-apply`,
`overlaybd-commit`, and registry `curl` uploads, before each step.

## Scenario

1. Clean demo environments on master and slave.
2. Run the base example workspace image on master until the Join URL.
3. Run the base example workspace image on slave until the Join URL.
4. Run the base example workspace image on slave again until the Join URL.
5. Clone and build Spring Petclinic on slave.
6. Export the slave overlay upperdir, convert it to an OverlayBD layer, and push
   the derived image to the master registry.
7. Run the derived example workspace image on slave until the Join URL.
8. Grep the preserved Petclinic checkout and read the generated tarball on
   slave from the first-use derived image.
9. Grep the preserved Petclinic checkout and read the generated tarball on
   master from the first-use derived image.
10. Grep the preserved Petclinic checkout and read the generated tarball on
   master again.

Step 5 is "coldish": the workspace/base image layers have already been warmed on
slave by Steps 3 and 4, but the Petclinic checkout, Maven cache, build output,
jar, and generated tarball are new user state for this environment.

Step 7 proves the derived image still boots the real workspace entrypoint and
reaches the connection line. Steps 8 and 9 are also "coldish": the Petclinic
checkout, `.m2`, build output, jar, and generated tarball are preserved in the
derived image, but the new derived OverlayBD layer may be first-use on that node
after the commit.

The cleanup step keeps durable state intact: registry blobs and MySQL metadata
are not deleted. It clears local OverlayBD image refs, snapshots, content, and
cache directories so the demo warms each node through the scripted runs.

Every container-run step reports `first user text appears`, measured from the
host-side `ctr run` start until the first line of stdout/stderr is read from the
container.

The demo expects OverlayBD `rwMode=overlayfs`. Cleanup enforces it on both
nodes. This keeps Sysbox startup on the fast overlayfs path while preserving
container writes through the overlay upperdir.

## Run

```bash
python3 demos/overlaybd-two-node/demo.py
```

Useful overrides:

```bash
python3 demos/overlaybd-two-node/demo.py \
  --master root@node-a.example.com \
  --slave dev@node-b.example.com \
  --registry node-a.example.com:5000 \
  --master-registry 127.0.0.1:5000
```

For a non-interactive rehearsal:

```bash
python3 demos/overlaybd-two-node/demo.py --yes --dry-run
```

For a verbose rehearsal with the pre-step command preview:

```bash
python3 demos/overlaybd-two-node/demo.py --yes --dry-run --show-commands
```

## Structure

- `demo.py`: local interactive orchestrator; optionally prints each remote
  script invocation and main command before running it over SSH.
- `remote/cleanup.sh`: clears local demo state and OverlayBD caches.
- `remote/run-workspace-until-join.sh`: runs the workspace image until the Join
  URL.
- `remote/petclinic-build-mutable.sh`: clones Spring Petclinic on slave, runs
  the first Maven package build, creates a tarball artifact, stops the task,
  and records the overlay upperdir plus the base OverlayBD config.
- `remote/commit-snapshot.sh`: exports the overlay upperdir as an OCI diff tar,
  converts it into an OverlayBD layer with `overlaybd-apply` and
  `overlaybd-commit`, then pushes a derived manifest.
- `remote/petclinic-read-artifact.sh`: runs the derived image and measures a
  grep against the preserved checkout plus a sequential read of the generated
  tarball.
