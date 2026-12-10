# LINSTOR Server Patches

Custom patches for piraeus-server (linstor-server) v1.33.3.

- **allow-toggle-disk-retry.diff** — Backport maintainer implementation of toggle-disk retry/abort
  - Source PR/comment: [#475](https://github.com/LINBIT/linstor-server/pull/475), [maintainer note](https://github.com/LINBIT/linstor-server/pull/475#issuecomment-3949630419)
  - Backported from upstream commit: [`3d97f71c9`](https://github.com/LINBIT/linstor-server/commit/3d97f71c95a493588d3d521c63eac4d846935fb3)
- **fix-duplicate-tcp-ports.diff** — Preserve DRBD TCP ports during toggle-disk and avoid redundant `ensureStackDataExists()`
  - Source PR/review: [#476](https://github.com/LINBIT/linstor-server/pull/476), [review suggestion](https://github.com/LINBIT/linstor-server/pull/476#discussion_r3007725079)
  - Backported from commits: [`79d6375c5`](https://github.com/kvaps/linstor-server/commit/79d6375c55d6181b35a7b7f0fe8dbdfb86e126cd), [`bcc89902f`](https://github.com/kvaps/linstor-server/commit/bcc89902f4f61ac1589dd07ebb7f5aae1935370d)
- **fix-luks-header-size.diff** — Account for LUKS2 `--offset`, metadata/keyslots sizing, and device `optimal_io_size`
  - Source PR/comment: [#472](https://github.com/LINBIT/linstor-server/pull/472), [maintainer note](https://github.com/LINBIT/linstor-server/pull/472#issuecomment-3949687603)
  - Backported from commits: [`ccc85fbd2`](https://github.com/LINBIT/linstor-server/commit/ccc85fbd2c65f0b97c52403fa80f1efdb886ec4e), [`71b601554`](https://github.com/LINBIT/linstor-server/commit/71b601554f41bcb50cd5bd06989c5b0d3a814acd)
  - Note: upstream commit [`3d0402a0c`](https://github.com/LINBIT/linstor-server/commit/3d0402a0c25f0a4b57b380321f10e89982f26e7a) is already included in `v1.33.1`
- **fix-k8s-create-already-exists.diff** — Adopt the existing object when a create in the Kubernetes CRD backend returns 409 AlreadyExists. The HTTP client retries a POST after a 5xx or a dropped connection, so a create the apiserver already persisted comes back as 409; a single-object transaction has no rollback entry, the key is dropped from memory while the CR stays, and every later write of that key fails until the controller restarts. Seen as a PV stuck in `Released` because linstor-csi could not set `BalanceResourcesEnabled` on the resource definition.
  - Source PR: [#531](https://github.com/LINBIT/linstor-server/pull/531)
  - Backported from commit: [`8badf8f05`](https://github.com/lexfrei/linstor-server/commit/8badf8f0526ff3b1b391857e4a046ed46b95a79c)
- **retry-adjust-after-stale-bitmap.diff** — Retry `drbdadm adjust` after detaching a stale local bitmap state
  - Source PR: [#491](https://github.com/LINBIT/linstor-server/pull/491)
  - Backported from commit: [`51ae50a84`](https://github.com/kvaps/linstor-server/commit/51ae50a84dcb98093f543b819652c750a94d96c9)
- **retry-secondary-after-mkfs.diff** — Retry `drbdadm secondary` after mkfs when DRBD reports the device as held open by an external probe (Talos block-controller, udev, multipathd, etc.). Without this retry, a transient `Device is held open by someone` aborts resource initialization, leaves the satellite in an intermediate state, and prevents the controller from receiving the final `UpToDate` event — orphan PVs in `Released` then cannot be cleaned up.
  - Related upstream issue: [#268](https://github.com/LINBIT/linstor-server/issues/268)
  - Related upstream issue: [drbd #74](https://github.com/LINBIT/drbd/issues/74) (same EBUSY pattern with multipathd)

- **fix-min-io-probe-device-wait.diff** — Wait for temporary probe devices before reading pool I/O properties; retry failures and fall back to a probe when ZFS volumes have no usable device path.
  - Source PR: [#528](https://github.com/LINBIT/linstor-server/pull/528), fixes [#527](https://github.com/LINBIT/linstor-server/issues/527)
  - Adapted for v1.33.3; inactive LVM volumes retain the existing no-probe behavior.

- **native-protoc.diff** — Download the protoc build for the build host's architecture instead of always `linux-x86_64`. The builder stage runs on `$BUILDPLATFORM`, so on a native arm64 builder the x86_64 protoc cannot execute and `./gradlew generateJava` fails with `Syntax error: ")" unexpected`.
  - Not proposed upstream yet.

- **snapshot-restore-drbd-initialized.diff** — Mark the volume definitions of a restored snapshot as DRBD-initialized, unless the restored resource definition carries `DrbdOptions/ForceInitialSyncPermanent`, which keeps the existing path that recreates metadata, as for a backup. Without the flag the initial UpToDate race is still open on a restored volume, and `Linstor/Drbd/InitialUptoDateOn`, copied from the source volume through the snapshot, names whichever node won it for the source. When linstor-csi autoplaces a replica on that node, the empty new volume wins the race, gets mkfs and goes StandAlone against the restored replica, so a pod attached there sees an empty filesystem. With the flag set, nothing wins the race, and an autoplaced replica resyncs from the restored one like any replica added to an existing volume.
  - Backported from upstream commit: [`9d8cdf511`](https://github.com/LINBIT/linstor-server/commit/9d8cdf5118338fc72a34bb99799e452e031ea8f6), first released in v1.34.0; the `CHANGELOG.md` hunk is left out
  - Drop when LINSTOR is upgraded to v1.34.0 or later
  - On ZFS and thin pools the autoplaced replicas still skip the initial sync and rely on the source volume's day0 UUID being in the restored replica's history, upstream included; if it is not, DRBD reports unrelated data and goes StandAlone rather than syncing
  - Fixes [cozystack/cozystack#4862](https://github.com/cozystack/cozystack/issues/4862)
- **volume-initialized-after-mkfs.diff** — Create the file system before the initial replica reports the volume initialized. The satellite used to report `DRBD_INITIALIZED` first; when the wait for a primary-capable state then failed with `Device did not get ready within 2000ms`, the flag was already set, mkfs never ran again, and the PVC bound to an empty device that every replica reported `UpToDate`. The wait itself failed without waiting, because a diskful volume that was not attached yet reported `DISKLESS`, which counted as ready, and a single `wait` was followed by a second, independent check. The patch no longer counts `DISKLESS` as ready for a diskful resource, waits in a loop that decides on one evaluation per wakeup, notifies the controller only after the file system exists, and keeps a volume marked for mkfs until it is dealt with, so a failure is retried on the next run. A diskful initial replica whose backing disk is not attached when the volume is created no longer creates the file system through its peers: the volume stays uninitialized and without a file system until the disk is attached and a later device manager run formats it.
  - Applies on top of `retry-secondary-after-mkfs.diff` and `snapshot-restore-drbd-initialized.diff`; the file name keeps it last in `git apply` order
  - Issue: [cozystack#3854](https://github.com/cozystack/cozystack/issues/3854), upstream [LINBIT/linstor-server#526](https://github.com/LINBIT/linstor-server/issues/526)
  - Source PR: [#601](https://github.com/LINBIT/linstor-server/pull/601), ported by hand onto v1.33.3: the wait there is a single `wait` followed by an independent check, and the methods take an access context; the counterpart on `main` is cozystack#5683
