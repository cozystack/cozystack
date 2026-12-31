# Managed ClickHouse Service

ClickHouse is an open source high-performance and column-oriented SQL database management system (DBMS).
It is used for online analytical processing (OLAP).

## TLS and external access

By default ClickHouse is reachable only inside the cluster, in plaintext, through the `chendpoint-clickhouse-<name>` Service on ports 8123 (HTTP) and 9000 (native protocol).

`tls.enabled: true` adds two TLS ports to that Service: 8443 (HTTPS) and 9440 (native protocol). The plaintext ports stay open inside the cluster, so existing clients keep working. Traffic between replicas, to ClickHouse Keeper, and Distributed queries stay in plaintext too.

Switching TLS on or off restarts the ClickHouse pods, one replica of a shard at a time; with several shards, more than one shard can restart at once. A shard with a single replica is unavailable while its pod restarts.

### Publishing outside the cluster

Turn TLS on first, then attach an address with an `EndpointAttachment`. For a ClickHouse named `events`:

```yaml
apiVersion: local.sdn.cozystack.io/v1alpha1
kind: EndpointAttachment
metadata:
  name: events
spec:
  applicationRef:
    kind: ClickHouse
    name: events
  endpoint:
    serviceName: chendpoint-clickhouse-events
  loadBalancer:
    ports: [8443, 9440]
```

Always list the ports. Without `ports` the attachment publishes every port of the Service, and passwords can then cross the public network in plaintext on 8123 and 9000. The attachment draws its address from an `IPAddressClass`, which the platform administrator provides.

### TLS and the legacy backup CronJob

With `tls.enabled: true` and `backup.schedule` set, the `backup` account accepts logins only from private address ranges, because the CronJob connects from another pod. On a cluster whose pod network is outside those ranges the login is refused, and the CronJob can finish without taking a snapshot. Use the BackupClass flow there: its sidecar connects from inside the pod.

### Verifying the server certificate

Each release has its own CA. A ClickHouse named `events` publishes the CA certificate as `clickhouse-events.tenant-ca`, which holds `ca.crt` and no private key. Tenants read it through `tenantsecrets`:

```bash
kubectl get tenantsecret clickhouse-events.tenant-ca --namespace <namespace> --output jsonpath='{.data.ca\.crt}' | base64 --decode > ca.crt
curl --cacert ca.crt --user <user> 'https://clickhouse-events.<tenant host>:8443/?query=SELECT%201'
```

The server certificate covers the in-cluster Service names and `clickhouse-<name>.<tenant host>`. It does not cover the attached address, so connect by name: point a DNS record at the address of the attachment, or map the name on the client. The platform does not create this record.

cert-manager renews the server certificate 30 days before it expires. ClickHouse loads the new one without a restart. The CA certificate is valid for five years and is renewed on the same key, so read `ca.crt` again within that time.

## Backup orchestration

Two backup paths coexist on the chart; pick one per release.

### Recommended: BackupClass + Plan via the Altinity strategy

The cluster-scoped `Altinity` strategy
(`strategy.backups.cozystack.io/v1alpha1`) wraps
[Altinity's `clickhouse-backup`][altinity-clickhouse-backup] in a one-shot
`batch/v1.Job` per `BackupJob` / `RestoreJob`. It is engine-aware (FREEZE +
upload), supports both in-place and `targetApplicationRef` (to-copy) restore,
and does not require any in-chart `CronJob`.

Wiring per release:

1. Set `backup.enabled: true` plus the `s3*` (or `s3CredentialsSecret.name`)
   fields on the chart values. The chart materialises a Secret named
   `<release>-backup-s3` carrying bucket coordinates and credentials. That
   Secret is consumed by the chart-emitted `clickhouse-backup` sidecar
   (rendered into the ClickHouseInstallation Pod by
   `templates/clickhouse.yaml`); the strategy Pod itself is a curl/jq
   client that reaches the sidecar's HTTP API on port 7171 and never
   reads the Secret directly.
2. Cluster admin one-time installs an `Altinity` strategy and a `BackupClass`
   that maps `apps.cozystack.io/ClickHouse` to it (see
   `examples/backups/clickhouse/01-create-strategy.sh` and `02-create-backupclass.sh`).
3. Tenant creates a `Plan` (cron schedule) or submits an ad-hoc `BackupJob`
   referencing the BackupClass. Restoring is a `RestoreJob` referencing the
   resulting `Backup`; omit `targetApplicationRef` for in-place, set it to a
   second ClickHouse instance for to-copy.

#### Bringing your own S3 credentials Secret

Setting `backup.s3CredentialsSecret.name` makes the chart skip the
materialisation of `<release>-backup-s3` and points the sidecar at the
referenced Secret instead. The Secret must hold the five S3 fields as
**separate string keys**, not a JSON blob; the per-key field names default
to `bucketName` / `endpoint` / `region` / `accessKey` / `secretKey` and
can be remapped via `backup.s3CredentialsSecret.{bucketKey,endpointKey,…}`.

Example:

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: my-s3-creds
  namespace: tenant-test
type: Opaque
stringData:
  bucketName: my-clickhouse-archive
  endpoint:   https://s3.example.org
  region:     us-east-1
  accessKey:  AKIAIOSFODNN7EXAMPLE
  secretKey:  wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY
---
# In ClickHouse values.yaml:
backup:
  enabled: true
  s3CredentialsSecret:
    name: my-s3-creds
```

> The Cozystack `Bucket` app's BucketInfo Secret (`bucket-<name>-<user>`,
> single `BucketInfo` key holding a JSON blob) is **not directly
> consumable** as `s3CredentialsSecret`. Either let the chart read the raw
> values via `backup.s3*` (as
> `examples/backups/clickhouse/03-create-bucket.sh` does — extract
> coordinates from BucketInfo and pass them to the chart values), or
> materialise an intermediate Secret with the five string keys above.

### Legacy: chart-emitted Restic CronJob

The chart still ships a CronJob that streams per-table `SHOW CREATE TABLE`
+ `SELECT * FORMAT TabSeparated` into a Restic repository. This path is
kept for backward compatibility; new installations should prefer the
BackupClass flow above.

To opt in:

1. Set `backup.enabled: true`, `backup.schedule: "0 2 * * *"` (or another
   non-empty cron), `backup.s3*` and `backup.resticPassword`.
2. To restore manually:

   ```bash
   restic -r s3:s3.example.org/clickhouse-backups/table_name snapshots
   restic -r s3:s3.example.org/clickhouse-backups/table_name restore latest --target /tmp/
   ```

   For more details, read
   [Restic: Effective Backup from Stdin](https://blog.aenix.io/restic-effective-backup-from-stdin-4bc1e8f083c1).

The legacy `backup.schedule`, `backup.cleanupStrategy`, and
`backup.resticPassword` values are deprecated and will be removed once the
Altinity strategy is the default in all reference deployments. The
chart-emitted CronJob renders only when `backup.schedule` is non-empty.

[altinity-clickhouse-backup]: https://github.com/Altinity/clickhouse-backup

> `storageClass` is annotated as immutable in the chart schema — see [storageClass immutability](https://cozystack.io/docs/v1/operations/storage-class-immutability/) for the contract and which consumers enforce it.

## Parameters

### Common parameters

| Name                 | Description                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                            | Type       | Value      |
| -------------------- | -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- | ---------- | ---------- |
| `vpc`                | VirtualPrivateCloud the ClickHouse and Keeper pods run in. Their Services get addresses and DNS names in the VPC, so clients in it connect by the usual names. Empty keeps the pods on the default network. The VPC is chosen when the application is created and cannot be changed afterwards. Backups are uploaded by the ClickHouse pods themselves, so the VPC needs a route to the S3 endpoint: `gateway.enabled` with `gateway.nat` on the VirtualPrivateCloud, and SecurityGroups the pods are in need an egress rule to that endpoint. Needs the cozyplane networking variant. | `object`   | `{}`       |
| `vpc.name`           | Name of a VirtualPrivateCloud in this namespace.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                       | `string`   | `""`       |
| `vpc.securityGroups` | Names of SecurityGroups of that VirtualPrivateCloud to attach the pods to, at most 16. Attached pods pass only what their groups admit, and a name no SecurityGroup of the VPC has closes them until one exists. The groups have to admit what the application needs: its pods to each other, its clients, and the cluster's pod range, from which the operator and monitoring connect. Can be changed later; the operator may restart the pods to apply it.                                                                                                                           | `[]string` | `[]`       |
| `replicas`           | Number of ClickHouse replicas.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                         | `int`      | `2`        |
| `shards`             | Number of ClickHouse shards.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                           | `int`      | `1`        |
| `resources`          | Explicit CPU and memory configuration for each ClickHouse replica. When omitted, the preset defined in `resourcesPreset` is applied.                                                                                                                                                                                                                                                                                                                                                                                                                                                   | `object`   | `{}`       |
| `resources.cpu`      | CPU available to each replica.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                         | `quantity` | `""`       |
| `resources.memory`   | Memory (RAM) available to each replica.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                | `quantity` | `""`       |
| `resourcesPreset`    | Default sizing preset used when `resources` is omitted.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                | `string`   | `t1.small` |
| `size`               | Persistent Volume Claim size available for application data.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                           | `quantity` | `10Gi`     |
| `storageClass`       | StorageClass used to store the data.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                   | `string`   | `""`       |
| `version`            | ClickHouse major.minor version to deploy. Applies to both the ClickHouse server and ClickHouse Keeper images. Downgrading to an older major is unsafe (ClickHouse cannot read data written by a newer server and Keeper snapshots are not backward compatible) — only increase this value.                                                                                                                                                                                                                                                                                           | `string`   | `v24.9`    |


### TLS parameters

| Name          | Description                                                                                                                                                                                                                    | Type     | Value   |
| ------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ | -------- | ------- |
| `tls`         | TLS configuration.                                                                                                                                                                                                             | `object` | `{}`    |
| `tls.enabled` | Serve HTTPS on 8443 and the native protocol over TLS on 9440, next to the plaintext ports. Limits the logins of the platform's own `backup` account to the pod or to private networks. Turning it on or off restarts the pods. | `bool`   | `false` |


### Application-specific parameters

| Name                   | Description                                                                                                                                                                                                                                                                                                                                                                                                                                                                           | Type                | Value   |
| ---------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- | ------------------- | ------- |
| `logStorageSize`       | Size of Persistent Volume for logs.                                                                                                                                                                                                                                                                                                                                                                                                                                                   | `quantity`          | `2Gi`   |
| `logTTL`               | TTL (expiration time) for `query_log` and `query_thread_log`.                                                                                                                                                                                                                                                                                                                                                                                                                         | `int`               | `15`    |
| `users`                | Users configuration map. Passwords are issued through the Cozystack credentials API: a mint on the user's `Credential` (`core.cozystack.io`) returns a new password once and stores only its SHA-256, and a revoke retires the password without issuing one. A user can log in once a password has been minted, after the release has upgraded with it. The names `backup`, `default` and `clickhouse_operator` are reserved for platform accounts. A `password` key here is ignored. | `map[string]object` | `{}`    |
| `users[name].readonly` | User is readonly (default: false).                                                                                                                                                                                                                                                                                                                                                                                                                                                    | `bool`              | `false` |


### Backup parameters

| Name                                            | Description                                                                                                                                                                                                                                                                                                                                                                                                                                            | Type     | Value                                                  |
| ----------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ | -------- | ------------------------------------------------------ |
| `backup`                                        | Backup configuration.                                                                                                                                                                                                                                                                                                                                                                                                                                  | `object` | `{}`                                                   |
| `backup.enabled`                                | Enable backup integration. Materialises the chart-emitted `<release>-backup-s3` Secret consumed by the Altinity backup strategy and, when `schedule` is non-empty, also renders the legacy chart-managed CronJob.                                                                                                                                                                                                                                      | `bool`   | `false`                                                |
| `backup.useSystemBucket`                        | Opt-in: when true, the chart-emitted `<release>-backup-s3` Secret is skipped and the `clickhouse-backup` sidecar reads bucket coordinates + S3 credentials from the platform-projected `cozy-backups-creds` Secret. `S3_PATH` is set to `<namespace>/<release>` for cross-tenant isolation. Use together with the platform `cozy-default` BackupClass — tenants do not need to fill any `s3*` field below.                                           | `bool`   | `false`                                                |
| `backup.s3Region`                               | DEPRECATED. Per-tenant S3 configuration is being phased out in favour of the platform-managed `cozy-default` BackupClass. Optional now so tenants on `useSystemBucket: true` can omit it.                                                                                                                                                                                                                                                              | `string` | `us-east-1`                                            |
| `backup.s3Bucket`                               | DEPRECATED. Optional; see `s3Region`.                                                                                                                                                                                                                                                                                                                                                                                                                  | `string` | `s3.example.org/clickhouse-backups`                    |
| `backup.endpoint`                               | DEPRECATED. S3 endpoint URL for the legacy chart-emitted sidecar.                                                                                                                                                                                                                                                                                                                                                                                      | `string` | `""`                                                   |
| `backup.s3PathOverride`                         | DEPRECATED. Object-key prefix inside the legacy `s3Bucket`; the new platform flow scopes by namespace automatically.                                                                                                                                                                                                                                                                                                                                   | `string` | `""`                                                   |
| `backup.schedule`                               | Legacy. Cron schedule for the chart-emitted CronJob that runs the dump+restic backup. Empty (default) skips the legacy CronJob; recommended when a `BackupClass` + `Plan` from `backups.cozystack.io` already drives backup orchestration via the Altinity strategy.                                                                                                                                                                                   | `string` | `""`                                                   |
| `backup.cleanupStrategy`                        | Legacy. Restic retention policy passed to the legacy CronJob (`restic forget …`). Unused by the Altinity strategy.                                                                                                                                                                                                                                                                                                                                   | `string` | `--keep-last=3 --keep-daily=3 --keep-within-weekly=1m` |
| `backup.s3AccessKey`                            | DEPRECATED. Tenants no longer supply S3 keys; the platform-managed Bucket Secret is the source of truth. Optional now so `useSystemBucket: true` tenants can omit it.                                                                                                                                                                                                                                                                                  | `string` | `<your-access-key>`                                    |
| `backup.s3SecretKey`                            | DEPRECATED. Optional; see `s3AccessKey`.                                                                                                                                                                                                                                                                                                                                                                                                               | `string` | `<your-secret-key>`                                    |
| `backup.resticPassword`                         | Legacy. Password for Restic backup encryption used by the legacy CronJob. Unused by the Altinity strategy.                                                                                                                                                                                                                                                                                                                                             | `string` | `<password>`                                           |
| `backup.s3CredentialsSecret`                    | DEPRECATED. Pre-existing Secret reference for the legacy chart-emitted sidecar. The platform flow projects `cozy-backups-creds` instead.                                                                                                                                                                                                                                                                                                               | `object` | `{}`                                                   |
| `backup.s3CredentialsSecret.name`               | Name of the Secret in the application namespace. Empty means the chart materialises `<release>-backup-s3` from the legacy `s3*` fields.                                                                                                                                                                                                                                                                                                                | `string` | `""`                                                   |
| `backup.s3CredentialsSecret.bucketKey`          | Key in the Secret holding the bucket name. Defaults to `bucketName`.                                                                                                                                                                                                                                                                                                                                                                                   | `string` | `""`                                                   |
| `backup.s3CredentialsSecret.endpointKey`        | Key in the Secret holding the S3 endpoint URL. Defaults to `endpoint`.                                                                                                                                                                                                                                                                                                                                                                                 | `string` | `""`                                                   |
| `backup.s3CredentialsSecret.regionKey`          | Key in the Secret holding the S3 region. Defaults to `region`.                                                                                                                                                                                                                                                                                                                                                                                         | `string` | `""`                                                   |
| `backup.s3CredentialsSecret.accessKeyIDKey`     | Key in the Secret holding the access key ID. Defaults to `accessKey`.                                                                                                                                                                                                                                                                                                                                                                                  | `string` | `""`                                                   |
| `backup.s3CredentialsSecret.secretAccessKeyKey` | Key in the Secret holding the secret access key. Defaults to `secretKey`.                                                                                                                                                                                                                                                                                                                                                                              | `string` | `""`                                                   |
| `backup.endpointCA`                             | CA bundle the sidecar trusts when the S3 endpoint's certificate is signed by a private CA (e.g. Cozystack's in-cluster SeaweedFS). Applies to both the per-tenant and the `useSystemBucket` flow, and to the `clickhouse-backup` sidecar only — the legacy `schedule` CronJob writes to S3 through restic and does not consume it, so a private-CA endpoint combined with `schedule` still fails TLS. Use the BackupClass flow for such an endpoint. | `object` | `{}`                                                   |
| `backup.endpointCA.name`                        | Name of the Secret in the application namespace. Empty (default) mounts nothing and leaves the sidecar on the system trust store only.                                                                                                                                                                                                                                                                                                                 | `string` | `""`                                                   |
| `backup.endpointCA.key`                         | Key inside the Secret holding the PEM CA bundle. Defaults to `ca.crt`.                                                                                                                                                                                                                                                                                                                                                                                 | `string` | `ca.crt`                                               |


### ClickHouse Keeper parameters

| Name                               | Description                                                  | Type       | Value      |
| ---------------------------------- | ------------------------------------------------------------ | ---------- | ---------- |
| `clickhouseKeeper`                 | ClickHouse Keeper configuration.                             | `object`   | `{}`       |
| `clickhouseKeeper.enabled`         | Deploy ClickHouse Keeper for cluster coordination.           | `bool`     | `true`     |
| `clickhouseKeeper.size`            | Persistent Volume Claim size available for application data. | `quantity` | `1Gi`      |
| `clickhouseKeeper.resourcesPreset` | Default sizing preset.                                       | `string`   | `t1.micro` |
| `clickhouseKeeper.replicas`        | Number of Keeper replicas.                                   | `int`      | `3`        |


### Scheduling parameters

| Name              | Description                                                                                                                                                                                                                                                                                                                                                                                                                                                                                         | Type     | Value |
| ----------------- | --------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- | -------- | ----- |
| `schedulingClass` | Name of a SchedulingClass CR (cluster-scoped, group cozystack.io) used in place of the tenant's for this application's pods. A pod gets its class when it is created, so running pods keep theirs until they are recreated. Must be the tenant's own class or one listed in the tenant's `allowedSchedulingClasses`. Setting any other value is refused, and the pods of an application whose class is not, or no longer, in that list get the tenant's class. Empty means inherit from the tenant. | `string` | `""`  |


## Parameter examples and reference

### resources and resourcesPreset

`resources` sets explicit CPU and memory configurations for each replica.
Every resource it leaves unset is taken from the preset defined in `resourcesPreset`.

```yaml
resources:
  cpu: 4000m
  memory: 4Gi
```

`resourcesPreset` sets named CPU and memory configurations for each replica.
This setting is ignored if the corresponding `resources` value is set.

| Preset name | CPU    | memory  |
|-------------|--------|---------|
| `nano`      | `250m` | `128Mi` |
| `micro`     | `500m` | `256Mi` |
| `small`     | `1`    | `512Mi` |
| `medium`    | `1`    | `1Gi`   |
| `large`     | `2`    | `2Gi`   |
| `xlarge`    | `4`    | `4Gi`   |
| `2xlarge`   | `8`    | `8Gi`   |
