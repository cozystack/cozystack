# linstor

## Talos satellite graceful shutdown

Cozystack's Talos configuration removes the systemd `drbd-shutdown-guard`. The optional satellite preStop hook releases unused Secondary DRBD resources so their backing devices, including ZFS zvols, can be released during normal shutdown.

| Parameter | Default | Effect |
| --- | --- | --- |
| `talos.gracefulShutdown.enabled` | `false` | Add the satellite preStop hook when both `talos.enabled` and `drbd.enabled` are also `true`. |

The default satellite lifecycle is unchanged. To enable the hook, set these values for the `linstor` component of the `cozystack.linstor` package:

```yaml
talos:
  gracefulShutdown:
    enabled: true
```

Keep the setting in the package's declarative configuration at `spec.components.linstor.values.talos.gracefulShutdown.enabled`. The LINSTOR Helm chart embeds `hack/satellite-pre-stop.py` in `LinstorSatelliteConfiguration/cozystack-talos`; Piraeus converts its `podTemplate` to a strategic merge patch for each selected satellite DaemonSet. Package reconciliation and upgrades therefore retain the hook while the value remains enabled. Editing a generated Pod or DaemonSet directly does not persist through reconciliation. The hook uses Python and `drbdsetup` already supplied by the Cozystack satellite image.

The hook runs on every graceful satellite container stop, including ordinary pod restarts. It skips all Primary resources and any resource with an open device, rechecks each candidate, then calls `drbdsetup down` without force. Unknown or malformed status, command failure and timeout stop further actions. It does not demote resources, call the Kubernetes API, or change access permissions.

Enable it only when satellite and node restarts are performed sequentially, with replication and quorum checked between nodes. Piraeus creates a separate DaemonSet for each node; this chart does not serialize their rollouts. A shared configuration or image update can therefore stop unused Secondary replicas on several nodes at once and pause I/O until they return. Changing or disabling the setting can trigger a pod rollout, and the old pod still runs its existing hook.

Drain workloads before a planned node shutdown. The hook has a 60-second work budget, with each status command limited to 4 seconds and each down command to 10 seconds, and requests a 90-second pod termination grace period. The kubelet's node-shutdown budget can terminate the hook earlier; the pod grace period does not override that budget. Forced reboot, failed kubelet shutdown, still-open devices and unfinished replication are not fixed by this hook.

Related upstream discussion: [Piraeus orderly shutdown on Talos](https://github.com/piraeusdatastore/piraeus-operator/issues/860).

Run `make test` in this directory with Helm, helm-unittest and Python 3.11 or later. The tests cover rendering with each feature flag, resource selection and rechecks, bounded errors and timeouts, dry-run behavior, and logging in the shared pod PID namespace.

## Moving a LINSTOR cluster to blockstor

**Experimental.** blockstor is experimental, and this procedure has been run on test clusters only. Run it in a maintenance window, after the runbook's pre-flight checks.

blockstor adopts the volumes of a LINSTOR cluster in place with `linstor-migrate`, following [blockstor's migration runbook](https://github.com/cozystack/blockstor/blob/main/docs/linstor-migration.md). The runbook freezes CSI and stops LINSTOR first, deploys blockstor, applies the converted manifests, waits for adoption, and repoints CSI last. Setting `storage.backend: blockstor` alone does all of that in one step: piraeus-operator goes to external mode, deletes linstor-controller and repoints linstor-csi before a single volume is adopted, and the blockstor controller starts before its manifests are in.

`storage.blockstorMigration` on the `cozystack.cozystack-platform` Package, passed to this chart as `blockstorMigration`, splits the switch into the runbook's steps. With `hold` or `adopt` every piraeus object renders exactly as under backend `linstor`. `hold` keeps the blockstor controller at zero replicas, and the release owns that count, so a retried upgrade does not start it. linstor-scheduler and linstor-gui stay on LINSTOR through both steps and move to blockstor-apiserver with linstor-csi, when the value is removed: until then blockstor serves no Resources, or Resources it has not adopted, and the scheduler extender cannot place a pod on those.

piraeus-operator keeps running throughout, as in the runbook. Given LINSTOR's shape it has nothing to change: it applies its Deployments without a replica count, since the `LinstorCluster` sets none, so `linstor-controller` and `linstor-csi-controller` stay at the zero the freeze gave them, and with linstor-controller down its calls to the LINSTOR API fail and are retried. Its validating webhooks keep serving, so the release passes them at every step.

Run each step below as its own change, never together with a Cozystack upgrade. A platform upgrade can bring a new piraeus-operator or linstor-csi, and the running operator would roll their pods out in the middle of the migration.

Each step says how to go back from it. Every way back up to step 4 ends the same way, called "back to LINSTOR" below: set `storage: {backend: linstor, acknowledgeBackendChange: linstor}` without `blockstorMigration` in one change and wait for the `linstor` release, which removes blockstor's controller, apiserver and satellites, then scale `linstor-controller` to 1, unlock it, and scale `linstor-csi-controller` back to its count from step 1. The restarted controller starts with its master key locked, because the `LinstorCluster` this chart renders sets no `linstorPassphraseSecret`: existing LUKS volumes keep running and moving, but a new LUKS volume fails with `Unable to create encrypt key without having a master key` until `linstor encryption enter-passphrase` is given the value of `MASTER_PASSPHRASE` in the `linstor-passphrase` Secret. Any restart of linstor-controller under this chart behaves the same; setting `linstorPassphraseSecret: linstor-passphrase` on the `LinstorCluster` would unlock it on start instead. The blockstor CRDs and their objects stay behind; nothing reads them under `linstor`.

Starting the migration again after a way back begins at step 1 with a fresh dump and conversion; the old manifests describe a LINSTOR state that has moved on. A way back from step 1 or 2 leaves no converted objects, and applying the new keyring Secret replaces the old one. A way back from step 3 or 4 leaves every converted `Node`, `StoragePool`, `ResourceGroup`, `ResourceDefinition`, `Resource` and `Snapshot` in place. The new server-side apply overwrites the objects that come back under the same names, but not the others: one for a volume deleted under LINSTOR meanwhile stays and is brought back by the next adoption. Do not remove those objects with a plain `kubectl delete`. A blockstor satellite holds a finalizer on each `Resource` and `Snapshot` and releases it only after it has deleted that replica's storage, so the delete waits while no satellite runs and destroys the volume, LINSTOR's included, as soon as the next `hold` starts one. If such objects are left, clear their finalizers while the backend is `linstor`, with no blockstor satellite running, and only then delete them; this path has not been tested. A retry after step 3 or 4 also finds the old `Resource`s' LUKS passwords wrapped under the keyring already in the cluster, so convert into that keyring with `-keyring-in` (the `keyring.json` key of the `blockstor-master-key` Secret in `cozy-linstor`) and `-blockstor-passphrase-file` (the LINSTOR passphrase, which opens it), as the runbook describes, rather than writing a new one with `-keyring-out`.

1. Do the runbook's pre-flight checks and write down the replica count of `deploy/linstor-csi-controller`. Freeze: scale `deploy/linstor-csi-controller` and then `deploy/linstor-controller` to 0. Take the dump and convert it now, with nothing left to write to the LINSTOR database, and apply the converted keyring Secret into `cozy-linstor`. Back: scale `linstor-controller` to 1, unlock it as above, and scale `linstor-csi-controller` back; the keyring Secret is not read under `linstor` and can be deleted.
2. Set `storage: {backend: blockstor, acknowledgeBackendChange: blockstor, blockstorMigration: hold}` and wait for the `linstor` HelmRelease to become Ready. blockstor-apiserver and the satellites run, the controller is 0/0, and `ControllerConfig/default` names the passphrase Secret. Nothing of piraeus's own objects changes, and linstor-scheduler still points at linstor-controller. Back: back to LINSTOR.
3. Confirm that the `keyID` in the keyring Secret's `keyring.json` matches `luksKey.keyID` in the manifests; `blockstor encryption list-passphrases` cannot tell here, it prints `encryption: unset` while the controller is at zero. Then apply the converted manifests server-side, `kubectl apply --server-side --field-manager=linstor-migrate -f <manifests>`. `ControllerConfig/default` among them carries LINSTOR's cluster-wide DRBD options, and a client-side apply leaves them owned by `kubectl-client-side-apply`, which any later `kubectl apply --server-side` of that object, by whoever runs it, takes over and removes along with every field it does not name; the satellites then adjust every resource to the defaults on live connections. The release's own hook only merge-patches `passphraseSecretRef` and cannot do that, but a hand-run apply still could. Back: back to LINSTOR. With the controller never started, the applied objects have acted on nothing.
4. Set `blockstorMigration: adopt`. The controller starts; wait for adoption to converge as the runbook describes. Back: back to LINSTOR, which is the runbook's rollback (scale blockstor to 0, `linstor-controller` back to 1, CSI still on LINSTOR); the runbook calls it a control-plane-only revert for most replicas, and its rollback section lists the cases where it is not.
5. Remove `blockstorMigration`. `LinstorCluster` goes to external mode; the operator deletes linstor-controller, repoints linstor-csi at blockstor-apiserver and rolls its satellite pods. linstor-scheduler and linstor-gui are repointed at blockstor-apiserver in the same change, and each shows one `UpgradeFailed` (`the LinstorCluster has no spec.externalController.url yet`) before the `linstor` release has written the external controller. That is expected: they retry on their own and are Ready about 30 seconds later. Back: none is documented or tested from here on. The linstor-controller Deployment is gone and CSI already talks to blockstor, so treat this step as the point of no return and do it only once step 4 has converged.
6. Scale `linstor-csi-controller` back by hand to the count from step 1: the operator repoints it in step 5 but keeps the 0 it found, and nothing in the release sets it. Then run the runbook's verification. Back: none. From here new volumes exist in blockstor only, and LINSTOR knows nothing of them.

## Tenant-key StorageClasses

Where blockstor serves the storage API, this package ships blockstor-csi in place of linstor-csi. It keeps the provisioner name `linstor.csi.linbit.com`, so existing classes and volumes move over unchanged, and a class without the option below behaves as before.

A tenant-key class encrypts each volume under the key of the namespace its PersistentVolumeClaim lives in. The key is the Secret `default.encryption-key` in that namespace. It holds a key-encryption key (KEK), either itself (`kek`, base64 of 32 random bytes, with its public ID in `kek-id`) or wrapped by the tenant's own KMS (`wrapped-kek` with the KMS coordinates). kubelet hands that Secret to the CSI node plugin on the node where the volume is attached, and the node plugin opens LUKS with the KEK above DRBD, or above the storage device in a class without DRBD. DRBD replicates ciphertext, and blockstor never sees a tenant key. Cozystack ships no such class; a platform administrator writes one, the same way as `replicated`. One class serves every tenant:

```yaml
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: replicated-tenant-key
  labels:
    encryption.cozystack.io/mode: tenant-key
provisioner: linstor.csi.linbit.com
parameters:
  linstor.csi.linbit.com/storagePool: "data"
  linstor.csi.linbit.com/autoPlace: "3"
  linstor.csi.linbit.com/layerList: "drbd storage"
  linstor.csi.linbit.com/allowRemoteVolumeAccess: "true"
  blockstor.cozystack.io/encryption: "tenant-key"
  csi.storage.k8s.io/node-stage-secret-name: default.encryption-key
  csi.storage.k8s.io/node-stage-secret-namespace: ${pvc.namespace}
  csi.storage.k8s.io/node-expand-secret-name: default.encryption-key
  csi.storage.k8s.io/node-expand-secret-namespace: ${pvc.namespace}
volumeBindingMode: Immediate
allowVolumeExpansion: true
```

The option is `blockstor.cozystack.io/encryption`, not `linstor.csi.linbit.com/encryption`: piraeus-operator validates the latter as a boolean and refuses the class. The node-stage Secret has to be `default.encryption-key` in `${pvc.namespace}`, and the layer list must not hold `luks`. A class with a fixed Secret namespace would put every tenant on it under one key, and blockstor-csi refuses a class with any other key under `blockstor.cozystack.io/` or another value; cozystack-controller treats neither as a tenant-key or raw-ciphertext class and records a `TenantKeyOptionRefused` Warning Event on it. cozystack-controller sets the `encryption.cozystack.io/mode` label on every class from its parameters, `tenant-key` or `raw-ciphertext`, so consoles and integrations can find them. A volume whose namespace has no key yet waits in `ContainerCreating` until there is one; nothing is formatted without it.

The Tenant decides who writes the key, in its values:

```yaml
encryption:
  mode: platform   # or external
  state: Active    # Active, Locked or Destroyed
```

In the `platform` mode, the default, cozystack-controller writes the key when the first claim in a class labelled `encryption.cozystack.io/mode: tenant-key` appears in a namespace without one: a random KEK and its ID, written once even when several claims arrive together. `Locked` moves the Secret to `default.disabled-encryption-key`, which no class names, so no volume opens again until the state is `Active`; volumes open now stay open until their pod stops. `Destroyed` moves it there too, stamped with `encryption.cozystack.io/deletion-at` seven days ahead, and deletes it after that, but never while a volume under it is still attached to a node. `Active` or `Locked` before then cancels the deletion. Nothing under a deleted key opens again, and no new key is written while the state is not `Active`. In the `external` mode the tenant or its own tooling writes `default.encryption-key`, for instance with a KEK wrapped by the tenant's KMS, and cozystack-controller never creates, moves or deletes it. A Secret at that name that cozystack-controller did not write is left alone in either mode. cozystack-controller records what it does as Events on the tenant's Namespace.

The node plugin passes discards through LUKS (`allow_discards`), so space freed in a guest goes back to the thin pool. Whoever administers the storage can see which blocks of a tenant-key volume are free; the data in the others stays encrypted.

Rolling back to linstor-csi once a tenant-key volume exists is not supported: linstor-csi would stage the LUKS device as if it were the volume.

A DataVolume that clones a claim under another key, such as a golden image from `cozy-public` into a tenant-key class or a disk from another tenant, is made a CDI host-assisted copy: lineage-controller-webhook sets `cdi.kubevirt.io/cloneType: copy` on it, so kubelet opens each side with its own key and the copy reads and writes plaintext through them. A clone under one key stays a CSI clone. A DataVolume that clones a tenant-key claim into a plain class is refused with the reason `TenantKeyToPlainClass` in `details.causes`, because the copy would hold the tenant's data in plaintext. A DataVolume that restores a snapshot under another key is refused with the reason `SnapshotRestoreAcrossKeys`, because CDI restores such a snapshot into a temporary volume of a class it picks itself; restore it under the snapshot's key first, in a DataVolume of the source's class in the source's namespace, and clone that. A DataVolume whose source does not exist yet is admitted with a warning; once the source appears, cozystack-controller records a Warning Event on it if it crosses keys or would be refused, and while a VolumeSnapshot it restores is missing, a `SourceSnapshotNotFound` Event says so. blockstor-csi refuses a copy across keys in any case.

Velero restores into a tenant-key class are created in `cozy-velero` and rebound to the tenant's claim afterwards. The CSI controller resolves the tenant namespace from the Velero objects behind such a claim, and the patched external-provisioner this package ships writes the PV with that namespace's Secret (`blockstorCSI.platformNamespaces`, which also lists `cozy-public` for CDI's own temporary claims).

### Backups of tenant-key volumes

The DRBD device of a tenant-key volume is ciphertext, so backups stay ciphertext too: the backup holds the LUKS header and data, is useless without the tenant's key, and goes with the key when the key is destroyed. For that, Velero's data mover reads the backup copy without opening LUKS, through a second class in `raw-ciphertext` mode with the same pool and placement:

```yaml
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: replicated-tenant-key-raw
  labels:
    encryption.cozystack.io/mode: raw-ciphertext
provisioner: linstor.csi.linbit.com
parameters:
  linstor.csi.linbit.com/storagePool: "data"
  linstor.csi.linbit.com/autoPlace: "3"
  linstor.csi.linbit.com/layerList: "drbd storage"
  linstor.csi.linbit.com/allowRemoteVolumeAccess: "true"
  blockstor.cozystack.io/encryption: "raw-ciphertext"
volumeBindingMode: Immediate
```

cozystack-controller maps every tenant-key class to a raw-ciphertext class, read-only, in the `backupPVC` section of the configuration Velero's node-agent actually reads: the ConfigMap named in the node-agent DaemonSet's `--node-agent-configmap` flag, which the velero package sets to `cozystack-node-agent-config` and an operator may point at their own through `nodeAgent.extraArgs`. Entries for other classes and the rest of the configuration are left alone. The node-agent reads the ConfigMap only at start, so it is restarted when the entries change, by reloader for the package's ConfigMap and by cozystack-controller otherwise. If the node-agent reads no ConfigMap, or the one it names is missing, not JSON or not writable, every tenant-key class gets a `BackupMappingNotApplied` Warning Event: a data-mover backup of such a class would read the volume through the tenant's key and upload plaintext. With one raw-ciphertext class it is the one for every tenant-key class; with several, the tenant-key class names its own in the annotation `encryption.cozystack.io/raw-ciphertext-class`. A tenant-key class left without one gets a `NoRawCiphertextClass` Warning Event, and its backups are not kept in ciphertext. A raw-ciphertext volume is the ciphertext itself: whatever writes to it destroys the copy, which is why the data mover gets it read-only.

The default BackupClass `cozy-default` needs no change: VMDisk and VMInstance go through the Velero strategy with `snapshotMoveData`, and the mapping decides which class the backup copy uses. Only block volumes can be backed up this way, which VM disks are; a filesystem volume in a tenant-key class has no such path. A restore into a tenant-key class writes the ciphertext back as it was, and the volume opens with the tenant's key once the restore is done.

A namespace backup holds no key. cozystack-controller labels both key Secrets it writes, `default.encryption-key` and `default.disabled-encryption-key`, with `velero.io/exclude-from-backup: "true"`, and puts the label back if someone removes it, so a backup never stores the key next to the ciphertext it opens; a tenant writing its own key in the `external` mode should set the label too. A restore into the same cluster while the tenant's key still exists opens with that key. A restore into another cluster, or after the tenant and its key were deleted, has no key, and its volumes do not open unless the same KEK is written there in the `external` mode.

When a tenant's key is destroyed after its scheduled deletion, cozystack-controller deletes its Secret and nothing else. Velero backups of the tenant's volumes stay until their own retention removes them, as ciphertext nothing opens any more. The KEK then exists nowhere but in etcd backups taken while the key existed, so the destruction is final once the last of those has expired.

## Upgrading the blockstor satellites

The `blockstor-satellite` DaemonSet replaces its pods one node at a time and holds the rollout on each node for `blockstorSatellite.minReadySeconds` (180 by default) after the new pod turns Ready. Ready only means the satellite's caches have synced, which takes seconds; its first pass, which re-renders and adjusts every DRBD resource on the node, ended 1.5 to 2.7 minutes after Ready on a test cluster with about 110 resources per node. The default covers that, so first passes on two nodes do not overlap; a node with more resources needs a longer pause. `maxUnavailable` is always 1 and `maxSurge` always 0, and the chart refuses other values: a wider rollout would run several first passes at once, and a second satellite on the node would drive the same DRBD resources.

The pause stops the rollout only if the satellite exits or restarts within it. Readiness does not drop when resources fail to adjust: a satellite that renders a bad `.res`, or whose `drbdadm adjust` fails, keeps running and stays Ready, and the next node follows once the pause is over. For an upgrade that changes how the satellite renders DRBD resources, the per-node procedure below is the only check that catches that.

The `linstor` HelmRelease waits for the whole rollout, and every node adds its pause to it: about 3.5 minutes per node at the default. cozystack-operator gives a package upgrade 10 minutes (`--helmrelease-upgrade-timeout`), which covers two nodes with room and three only just. On a larger cluster the first upgrade attempt times out while the DaemonSet keeps rolling; the release retries the upgrade, becomes Ready once the last node is done, and runs its post-upgrade hooks with the attempt that succeeds. Lower `minReadySeconds`, or raise the operator's timeout, if that is not acceptable. Changing either value does not restart the satellites. While the rollout runs:

- the HelmRelease is not Ready, and `HelmReleaseNotReady` fires once that has lasted 5 minutes, so on a satellite image change for any cluster of two nodes or more;
- `cozystack.linstor-scheduler` and `cozystack.linstor-gui` depend on `cozystack.linstor`, and their own upgrades wait for it.

For an upgrade that changes how the satellite renders DRBD resources, check each node before the next one goes. Set `blockstorSatellite.updateStrategy.type: OnDelete` in `spec.components.linstor.values` of the `cozystack.linstor` Package before the upgrade, so that nothing moves until a pod is deleted. Run every command below in the `satellite` container of that node's pod, `kubectl -n cozy-linstor exec <pod> -c satellite -- <command>`: it holds the rendered `/etc/drbd.d`, and `drbdadm` on the host or in another container reads a different configuration.

1. Before the upgrade, save `drbdsetup show` and `drbdsetup status --verbose` from every node.
2. Upgrade. The controller and the apiserver roll; the satellites stay on the old version.
3. Delete the satellite pod on one node and wait for the new one to be Ready and for its first pass to finish. Nothing reports the end of the pass yet. Every `.res` file whose rendering the release changes gets a new modification time in `/etc/drbd.d` (`ls -l --time-style=full-iso /etc/drbd.d`), and step 4 shows whether anything is still pending; wait at least 3 minutes after Ready on a node with about a hundred resources.
4. On that node, `drbdadm -d adjust all` prints nothing, `drbdsetup show` differs from the saved copy only where the release notes say it does, and `drbdsetup status` shows every resource in the role, disk and connection state it had before, none of them suspended. If `drbdadm -d adjust all` still prints something, the pass has not finished or has failed: wait and run it again, and read the satellite's log before going on.
5. Repeat steps 3 and 4 for the next node, then set the strategy back to `RollingUpdate`.

Under `OnDelete` the HelmRelease cannot become Ready until every satellite has been replaced by hand: the upgrade attempt times out and retries, as above, and everything listed above lasts until the last pod, which may be hours. To roll back, first revert the change that brought the new version, the platform version or the `cozystack.linstor` Package values, rather than running `helm rollback`, which helm-controller undoes; then replace the satellites one node at a time the same way.
