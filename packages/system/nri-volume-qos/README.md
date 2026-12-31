# nri-volume-qos

Enforces the per-volume IO limits that linstor-csi sets from the `qos.linbit.com/{riops,wiops,rbps,wbps}` StorageClass parameters. It is the upstream [nri-volume-qos](https://github.com/piraeusdatastore/nri-volume-qos) plugin: a DaemonSet that writes the limits to each container's cgroup v2 `io.max` through the containerd NRI interface.

Optional system package. Enable it with `cozystack.nri-volume-qos` in `bundles.enabledPackages`.

## Requirements

NRI has to be enabled in containerd on every node. Talos disables it by default. Enable it with this machine config patch:

```yaml
machine:
  files:
    - content: |
        [plugins]
          [plugins."io.containerd.nri.v1.nri"]
            disable = false
      path: /etc/cri/conf.d/20-customization.part
      op: create
```

On a node without NRI the plugin cannot connect and keeps restarting, and `NriVolumeQosUnavailable` fires.

## Limits of the mechanism

- Limits are set when a container starts. A container started while the plugin was unavailable runs unthrottled until it restarts.
- Limits apply per container. A pod with two containers that mount the same volume gets the limit twice.
- Volumes hotplugged into KubeVirt VMs are not covered, because QEMU's cgroup never receives those devices.
