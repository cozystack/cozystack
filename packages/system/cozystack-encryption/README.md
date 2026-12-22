# cozystack-encryption

The key controller of tenant volume encryption, with the admission policies that limit what it and anyone else may do with tenants' key Secrets, and the role that lets tenants read their VolumeEncryptionKey. Nothing here depends on the storage backend: the drivers in `pkg/encryptionkey/driver` say which StorageClasses are tenant-key and what the backend records under a key. The key Secret's data is in the one form blockstor-csi reads, defined in `pkg/encryptionkey`, since blockstor-csi is the only driver.

## Tenant keys

The key controller, `cozystack-key-controller` in `cozy-system`, looks after the key Secrets of tenant-key classes. The platform installs this package where the storage backend has a driver that encrypts under a tenant key, blockstor-csi today, which the linstor package ships where blockstor serves the storage API; the `drivers` value names them, and the package refuses to render without one. It runs only where the cluster serves ValidatingAdmissionPolicy (Kubernetes 1.30 and later), since the admission policies below are what limits its Secret writes. The VolumeEncryptionKey CRD ships in the `cozystack-encryption-crd` package, installed first. It reads one thing from a tenant: the ConfigMap `volume-encryption` that the tenant chart renders into every tenant namespace, `tenant-root` included, from the Tenant's values. In a namespace without that ConfigMap it creates and changes nothing.

```yaml
encryption:
  mode: platform     # or external
  state: Active      # Active, Locked or Destroyed
  keyGeneration: 1   # raise to ask for a new key after a destroy
```

The Tenant lives in its parent's namespace, so its owner, the parent tenant or the provider, sets these values, and a tenant cannot lock or destroy its own key in the `platform` mode. Lock and destroy are the provider's decisions, made on the tenant's request; a tenant that wants that control on its own side uses the `external` mode with its own KMS. `tenant-root` keeps its Tenant in its own namespace, so its admins, the platform admins, set their own. Each tenant's state is its own: locking a parent does not lock its children. Deleting a parent tenant deletes the namespaces of all its descendants and with them every descendant's key at once, with no grace period. The ConfigMap follows the values when Flux reconciles the tenant chart, so a lock takes effect then.

In the `platform` mode, the default, the key controller creates the key when the first claim in a tenant-key class appears in a namespace without one. A tenant-key class is labelled `encryption.cozystack.io/mode: tenant-key` and carries a driver's tenant-key option; the class format of blockstor-csi is in the linstor package's README. The key is a random KEK and a `kek-id` that starts with the key generation, such as `g1-`, created once even when several claims arrive together.

- `Locked` moves the Secret to `default.disabled-encryption-key`, which no class names: it creates the copy first and then deletes the original, and a crash between the two leaves both, which the next pass resolves towards the state asked for. kubelet then finds no key, so no volume opens again; the pod shows "secret not found". Volumes open now stay open until their pod stops. `Active` moves the Secret back. A locked key blocks live migration of the VMs that use it, and with it the drain of their node.
- `Destroyed` moves the Secret aside at once and records in VolumeEncryptionKey when it is deleted: `keyController.destroyGrace` later, 168h by default. `Active` before then cancels the destroy and moves the Secret back. After the grace period the key controller deletes the Secret, but never while a claim under the key is attached to a node; it waits and lists those claims in `openVolumes`. Nothing under a deleted key opens again, ciphertext backups included, and the destroy is final once the etcd backup retention period has passed as well, which the operator has to document. The PVCs, PVs and snapshots under the key are not deleted: they keep their storage and quota until the applications that own them are deleted, and VolumeEncryptionKey keeps counting them.

The key controller reads the `kek-id` each volume and snapshot records in the storage backend, through its driver, and never creates a key while any of them records one of the requested `keyGeneration` or a later one. A lost VolumeEncryptionKey, or a namespace restored from Velero without its key, therefore gives the next claim no new KEK that the existing volumes would fail on; VolumeEncryptionKey says `NewKeyBlocked` instead. A volume no node has staged yet records no `kek-id` and holds no data, so it counts among the volumes but never blocks a key. A volume that may hold data under a key it records no ID of, such as restored ciphertext whose header no node has read yet, blocks a new key until it is deleted. Raising `keyGeneration` above the recorded generations asks for a new key, and does nothing while a platform key exists. There is no rotation: a tenant that wants a new key without destroying the old one copies its volumes into another namespace.

In the `external` mode someone else writes `default.encryption-key`, for instance with a KEK wrapped by the tenant's KMS, and the key controller never creates, moves, deletes or reads it. `Locked` and `Destroyed` cannot work there and are reported as `StateNotSupported`; the tenant revokes the key in its own store or KMS. A mode change while a key exists, or while volumes record a `kek-id` the key controller did not mint, is refused with `ModeChangeBlocked`, and nothing changes until the mode is set back or the key is destroyed and no volume records it.

The key controller reports each namespace's key in the VolumeEncryptionKey named `default` there. It has no spec and holds no key material, and tenants can read it, through a ClusterRole aggregated into the tenant view role. It carries `velero.io/exclude-from-backup: "true"`, and the key controller rebuilds a deleted one from the backend's records. The counts follow a deleted volume within seconds of its PersistentVolume going away; any other change in the backend's records, a snapshot deleted for instance, shows within the ten-minute resync.

```yaml
apiVersion: encryption.cozystack.io/v1alpha1
kind: VolumeEncryptionKey
metadata:
  name: default
  namespace: tenant-acme
status:
  mode: platform
  kekId: g1-3f9c0a7d21b4e865
  keyGeneration: 1
  volumes: 4
  snapshots: 3
  openVolumes:
    - vm-disk-system
  conditions:
    - type: EncryptionKey
      status: "True"
      reason: KeyActive
```

The reasons are stable: `KeyActive` and `External` (True), and `KeyLocked`, `DestroyPending`, `VolumesOpen`, `KeyDestroyed`, `NewKeyBlocked`, `ModeChangeBlocked`, `StateNotSupported`, `KeyMissing` (no tenant-key claim yet in the `platform` mode, or no key written yet in the `external` mode) and `KmsAccessDenied` (False). `KmsAccessDenied` is reported in the `external` mode while an Event with that reason, which blockstor-csi's node plugin records when the tenant's KMS refuses the key, is in the namespace. The node plugin also records an Event on the claim on every open and close, with the node and the `kek-id`. Events expire after the API server's event TTL, one hour by default, so a lasting record needs an event exporter.

RBAC cannot limit a Secret create by name, so four admission policies do it, three of them with the namespace's `volume-encryption` ConfigMap as their parameter:

- the key controller writes only the two key names, and only in tenant namespaces;
- it writes them only where the ConfigMap says `platform`;
- where the ConfigMap says `platform`, nobody else creates, updates or deletes the two names;
- nobody updates a Secret the key controller wrote, labelled `app.kubernetes.io/managed-by: cozystack-key-controller`, and only the key controller creates or deletes one, whatever the ConfigMap says later.

The namespace controller, deleting a namespace, is exempt from the last two. The second policy admits the key controller in a namespace without the ConfigMap rather than refusing it: the API server looks a policy's parameter up before it evaluates the policy's conditions, so refusing a missing parameter would refuse every Secret write by anyone in every namespace without the ConfigMap. The key controller does nothing in such a namespace anyway.

## Backups

A namespace backup holds no key. The key controller writes both key Secrets, `default.encryption-key` and `default.disabled-encryption-key`, with `velero.io/exclude-from-backup: "true"`, and its admission policies let nobody change a Secret it wrote, so a backup never stores the key next to the ciphertext it opens. Where the API server serves MutatingAdmissionPolicy (`admissionregistration.k8s.io/v1` from Kubernetes 1.36, or `v1beta1`, off by default, from 1.34), this package also ships a policy that sets the same label on both names whoever creates or updates them, so a key written in the `external` mode, by an operator or External Secrets Operator, is kept out of backups as well. On a cluster that serves neither version, whoever writes the key in the `external` mode has to set the label themselves.

When a tenant's key is destroyed, the key controller deletes its Secret and nothing else; what that means for backups of the tenant's volumes is in the linstor package's README.

The policies protect a key from deletion and replacement, not from being read: whoever may read every Secret in the cluster, cozystack-controller among them, can read the key too.
