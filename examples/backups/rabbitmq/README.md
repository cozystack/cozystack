# RabbitMQ backup/restore demo

This demo backs up and restores a Cozystack-managed RabbitMQ instance, proving data integrity by round-tripping a sentinel definition through object storage. It provisions its own `Bucket`, `Rabbitmq` strategy and `BackupClass` so the round-trip is self-contained; the platform ships an equivalent `cozy-default-rabbitmq` strategy that writes to the shared `cozy-backups` system bucket, which you can route to from your own `BackupClass` instead.

## What is backed up

RabbitMQ's cluster operator ships no backup CRD, and RabbitMQ has no consistent online export of message payloads. This strategy therefore backs up broker **definitions** — vhosts, users, permissions, queues, exchanges, bindings, policies and parameters — via the management HTTP API (`GET /api/definitions`), and restores them with `POST /api/definitions`. **Message payloads are out of scope here**, and there is **no point-in-time recovery**. To keep the messages too, use the `cozy-rabbitmq-messages` class described [below](#backups-with-messages).

Definitions import is additive: an in-place restore re-creates dropped definitions but does not delete objects that exist live but not in the backup.

## Prerequisites

The `backupstrategy-controller` and the backup CRDs must be installed (the platform default backups stack). `run-all.sh` provisions its own `Bucket`, reads the S3 coordinates from its `BucketInfo`, projects them into a `rabbitmq-backup-creds` Secret, copies the endpoint's CA into `rabbitmq-backup-ca`, and reuses the container image the shipped `cozy-default-rabbitmq` strategy runs — so that strategy must be present, but this demo does not write to the system bucket.

To-copy restore imports the source's definitions into a separate broker via `POST /api/definitions`, which merges the source's vhosts, queues and policies into the target. Users are not imported: the target keeps its own users and passwords, and the source's credentials are not valid there. An in-place restore keeps the current passwords in the same way.

Each backup is stored under a per-run key (`<namespace>/<application>/<backup-name>/definitions.json`), so distinct backups of one application do not overwrite each other and a restore reads the exact object its Backup recorded.

## Backups with messages

The platform also ships the `cozy-rabbitmq-messages` `BackupClass`. It copies the volumes of all brokers, so queues come back with their messages:

```yaml
apiVersion: backups.cozystack.io/v1alpha1
kind: BackupJob
metadata:
  name: rabbitmq-messages
spec:
  applicationRef:
    apiGroup: apps.cozystack.io
    kind: RabbitMQ
    name: rabbitmq-src
  backupClassName: cozy-rabbitmq-messages
```

What to expect from a backup:

- Clients are disconnected for a short time while the brokers write everything to disk and their volumes are snapshotted. They can connect again before the upload starts. If the pause reaches its limit, the brokers open again and the `BackupJob` fails.
- The storage class of the brokers has to support snapshots.
- The rights to run commands in the brokers and to stop them come from the chart of each RabbitMQ application, in a `Role` named `<release>-backup`. If the application was not upgraded to a chart that has it, a backup or a restore with messages fails before it touches the brokers.
- The definitions are exported right after the pause and stored next to the volumes. If that fails, the backup is still good, but only for the same application. The `Ready` condition of the `BackupJob` says so.
- A message which was not acknowledged when the backup was taken is delivered again after a restore, even if a consumer has already processed it.

What to expect from a restore:

- Messages come back only in the application the backup was taken from, with the same number of replicas. The brokers have to be running when it starts.
- With `targetApplicationRef` set to another application, only the definitions are imported, the same way as from a backup of definitions. The `RestoreJob` says so in its `Ready` condition.
- The RabbitMQ version must be from the same `major.minor` series, and its patch release the same or later.
- The new volumes are filled while the brokers still work. Then the brokers are stopped, get the new volumes and start again. Clients are cut off for that time, a few minutes. The old volumes are deleted once every broker is ready with all its virtual hosts running. Everything written after the backup is lost.
- Users, passwords and permissions stay as they are now, as with definitions.
- A resize of the application waits until the restore ends.
- If the brokers don't start on the new volumes, they get the old ones back and the `RestoreJob` fails. Deleting the `RestoreJob` before it ends does the same.

Don't remove the finalizer of a `RestoreJob` by hand. Without it nobody finishes the restore, and the brokers can stay stopped until the next `RestoreJob` for this application, which first puts that right. The progress is kept in the `rabbitmq-restore.<namespace>.rabbitmq-<application>` Secret in the namespace of the controller.

## Flow

- `00-helpers.sh` — shared bash helpers (waiters, sentinel seed/check via `rabbitmqctl`).
- `00-bucket.yaml` — the demo `Bucket` backing the round-trip.
- `03-rabbitmq-strategy.yaml` — the `Rabbitmq` strategy (S3 coordinates filled from the Bucket by `run-all.sh`).
- `04-backupclass.yaml` — the `rabbitmq-default` `BackupClass` mapping `RabbitMQ` to that strategy.
- `05-rabbitmq-src.yaml` — the source application (no `backup:` block; the strategy carries the S3 coordinates).
- `10-backupjob-adhoc.yaml` — an ad-hoc `BackupJob` routed to `rabbitmq-default`.
- `15-plan.yaml` — a cron `Plan` for scheduled backups.
- `20-rabbitmq-target.yaml` — a separate application for restore-to-copy.
- `25-restorejob-in-place.yaml` / `30-restorejob-to-copy.yaml` — the two restore flows.

Run the whole round-trip:

```bash
./run-all.sh          # backup, drop the sentinel, restore in place, then restore to a copy
./cleanup.sh          # remove this demo's objects (idempotent)
```

`SKIP_RESTORE=1 ./run-all.sh` stops after a successful backup (backup-only smoke). Override `NAMESPACE` (default `tenant-root`) to run elsewhere. `BucketInfo` advertises the external S3 ingress endpoint, which in-cluster Pods cannot always reach or TLS-validate; set `S3_ENDPOINT=https://seaweedfs-s3.<ns>.svc:8333` to target the in-cluster SeaweedFS instead — the `.svc` FQDN is the name the SeaweedFS serving cert's SAN covers, so `curl` can verify TLS against the copied CA (the e2e harness does this).
