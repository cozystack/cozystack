# Virtual Machine

A Virtual Machine (VM) simulates computer hardware, enabling various operating systems and applications to run in an isolated environment.

## Deployment Details

The virtual machine is managed and hosted through KubeVirt, allowing you to harness the benefits of virtualization within your Kubernetes ecosystem.

- Docs: [KubeVirt User Guide](https://kubevirt.io/user-guide/)
- GitHub: [KubeVirt Repository](https://github.com/kubevirt/kubevirt)

## Accessing virtual machine

You can access the virtual machine using the virtctl tool:
- [KubeVirt User Guide - Virtctl Client Tool](https://kubevirt.io/user-guide/user_workloads/virtctl_client_tool/)

To access the serial console:

```
virtctl console <vm>
```

To access the VM using VNC:

```
virtctl vnc <vm>
```

To SSH into the VM:

```
virtctl ssh <user>@<vm>
```

## Parameters

### Common parameters

| Name                                             | Description                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                | Type       | Value       |
| ------------------------------------------------ | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ | ---------- | ----------- |
| `external`                                       | Enable external access from outside the cluster.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                           | `bool`     | `false`     |
| `externalMethod`                                 | Method to pass through traffic to the VM. WholeIP is refused on a cluster whose load balancer forwards to node ports.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                      | `string`   | `PortList`  |
| `externalPorts`                                  | Ports to forward from outside the cluster. On a cluster whose load balancer forwards to node ports they carry TCP only, at least one is required, and the balancer may limit how many it exposes.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                          | `[]int`    | `[22]`      |
| `externalAllowICMP`                              | Whether to accept ICMP traffic to the VM in PortList mode (preserves ping and PMTU discovery). No effect in WholeIP mode, nor on a cluster whose load balancer forwards to node ports. Default true so ping behaves as users expect even when port filtering is in effect.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                 | `bool`     | `true`      |
| `runStrategy`                                    | Requested running state of the VirtualMachineInstance                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                      | `string`   | `Always`    |
| `instanceType`                                   | Virtual Machine instance type. Ignored when `resources` sizes the VM, which needs whole-number cpu and sockets plus memory; the whole type is dropped then, so any dedicated CPU placement, hugepages, NUMA or realtime settings it carries go with it. While this field is set, a `resources` block that sizes only part of the VM is rejected outright instead of ignored, so complete it or clear it.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                   | `string`   | `u1.medium` |
| `instanceProfile`                                | Virtual Machine preferences profile.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                       | `string`   | `ubuntu`    |
| `disks`                                          | List of disks to attach.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                   | `[]object` | `[]`        |
| `disks[i].name`                                  | Disk name.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                 | `string`   | `""`        |
| `disks[i].bus`                                   | Disk bus type (e.g. "sata").                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                               | `string`   | `""`        |
| `disks[i].bootOrder`                             | Boot priority of the disk, 1 being tried first. Unset falls back to the disk's position in `disks` (the first disk gets 1), not counting hotpluggable disks, which get no order; set it to boot from a disk other than the first, such as an attached installer or rescue ISO, without reordering the list. Effective boot orders must be unique across disks: when one disk is given a value that another takes from its position, set both.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                              | `*int`     | `null`      |
| `disks[i].hotpluggable`                          | Allow attaching and detaching the disk while the VM is running. Requires the DeclarativeHotplugVolumes feature gate on the cluster, and bus to be "scsi" or "virtio". Such a disk has no boot priority unless bootOrder is set, so set it on a disk the VM boots from.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                     | `bool`     | `false`     |
| `primaryInterface`                               | The VM's pod interface, the one with the default route. Empty keeps it on the default network; `vpc.name` puts it in a VirtualPrivateCloud, which needs the cozyplane networking variant and cannot change after the VM is created: to move a VM, delete it and create it again, keeping its disks.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                        | `object`   | `{}`        |
| `primaryInterface.vpc`                           | VirtualPrivateCloud the interface attaches to. Requires the cozyplane networking variant, where an additional interface has to name one.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                   | `object`   | `{}`        |
| `primaryInterface.vpc.name`                      | Name of a VirtualPrivateCloud in this namespace. Lowercase letters, digits and -: an additional interface is named after it, and an interface name takes no dot.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                           | `string`   | `""`        |
| `primaryInterface.vpc.securityGroups`            | Names of the cozyplane SecurityGroups of this VirtualPrivateCloud that the VM's interface is attached to; cozyplane takes at most 16. An interface attached to a group passes only what its groups admit, and a name no SecurityGroup of the VPC has closes it until one exists. Can change while the VM runs, without a restart.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                          | `[]string` | `[]`        |
| `primaryInterface.vpc.routeTable`                | Name of a cozyplane RouteTable of this VirtualPrivateCloud that routes the interface's traffic. Empty uses the VPC's default table. Only for primaryInterface: cozyplane routes an additional interface by the default table.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                              | `string`   | `""`        |
| `primaryInterface.networkAttachment`             | Name of a NetworkAttachmentDefinition in this namespace that the interface attaches to, such as the one of a VPC subnet, instead of `vpc`. For additionalInterfaces on a cluster without the cozyplane networking variant. Lowercase letters, digits and -: the interface is named after it.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                               | `string`   | `""`        |
| `primaryInterface.ip`                            | Address to give the interface in its VirtualPrivateCloud, such as 10.0.0.5 or fd00::5, written in canonical form. Empty lets the VPC assign one. The address must lie in the VPC's first range and be free, or the VM does not start. It cannot be changed while the VM has the interface: on primaryInterface it lasts as long as the VM, on an additional interface until the interface is removed from the VM and the VM restarted.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                     | `string`   | `""`        |
| `primaryInterface.extraAddresses`                | Further addresses on the interface in its VirtualPrivateCloud, at most 8. Each is a cozyplane PortClaim that is a child of the interface's claim, named <VM>.<VPC>.<address> after the VM's full name. KubeVirt's DHCP offers the guest one address per interface. With netplanDhcp the chart adds the further ones to the interface in cloud-init network-data, so a new VM has them from its first boot; any other guest adds them itself. An address added reaches a running VM at its next restart; one removed is released at once.                                                                                                                                                                                                                                                                                                                                                                                                   | `[]object` | `[]`        |
| `primaryInterface.extraAddresses[i].name`        | Address name, unique among the addresses of its interface.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                 | `string`   | `""`        |
| `primaryInterface.extraAddresses[i].ip`          | Address to request, such as 10.0.0.6, written in canonical form. It cannot be changed while the address exists: to use another, remove the address and add one under another name.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                         | `string`   | `""`        |
| `additionalInterfaces`                           | Further interfaces of the VM next to the pod interface, each named after what it attaches to. On the cozyplane networking variant each entry names a VirtualPrivateCloud in `vpc.name`, each one once and not the one of primaryInterface, at most 16; the interface has no default route, and the guest configures it over DHCP (see netplanDhcp). Otherwise each entry names a NetworkAttachmentDefinition in `networkAttachment`. An interface removed from a running VM stays attached, with its address, until the VM restarts. When the cluster live-updates VMs, KubeVirt attaches an interface added to a running VM at once, through a live migration, with the address requested here; otherwise it is attached at the VM's next restart.                                                                                                                                                                                        | `[]object` | `[]`        |
| `additionalInterfaces[i].vpc`                    | VirtualPrivateCloud the interface attaches to. Requires the cozyplane networking variant, where an additional interface has to name one.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                   | `object`   | `{}`        |
| `additionalInterfaces[i].vpc.name`               | Name of a VirtualPrivateCloud in this namespace. Lowercase letters, digits and -: an additional interface is named after it, and an interface name takes no dot.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                           | `string`   | `""`        |
| `additionalInterfaces[i].vpc.securityGroups`     | Names of the cozyplane SecurityGroups of this VirtualPrivateCloud that the VM's interface is attached to; cozyplane takes at most 16. An interface attached to a group passes only what its groups admit, and a name no SecurityGroup of the VPC has closes it until one exists. Can change while the VM runs, without a restart.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                          | `[]string` | `[]`        |
| `additionalInterfaces[i].vpc.routeTable`         | Name of a cozyplane RouteTable of this VirtualPrivateCloud that routes the interface's traffic. Empty uses the VPC's default table. Only for primaryInterface: cozyplane routes an additional interface by the default table.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                              | `string`   | `""`        |
| `additionalInterfaces[i].networkAttachment`      | Name of a NetworkAttachmentDefinition in this namespace that the interface attaches to, such as the one of a VPC subnet, instead of `vpc`. For additionalInterfaces on a cluster without the cozyplane networking variant. Lowercase letters, digits and -: the interface is named after it.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                               | `string`   | `""`        |
| `additionalInterfaces[i].ip`                     | Address to give the interface in its VirtualPrivateCloud, such as 10.0.0.5 or fd00::5, written in canonical form. Empty lets the VPC assign one. The address must lie in the VPC's first range and be free, or the VM does not start. It cannot be changed while the VM has the interface: on primaryInterface it lasts as long as the VM, on an additional interface until the interface is removed from the VM and the VM restarted.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                     | `string`   | `""`        |
| `additionalInterfaces[i].extraAddresses`         | Further addresses on the interface in its VirtualPrivateCloud, at most 8. Each is a cozyplane PortClaim that is a child of the interface's claim, named <VM>.<VPC>.<address> after the VM's full name. KubeVirt's DHCP offers the guest one address per interface. With netplanDhcp the chart adds the further ones to the interface in cloud-init network-data, so a new VM has them from its first boot; any other guest adds them itself. An address added reaches a running VM at its next restart; one removed is released at once.                                                                                                                                                                                                                                                                                                                                                                                                   | `[]object` | `[]`        |
| `additionalInterfaces[i].extraAddresses[i].name` | Address name, unique among the addresses of its interface.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                 | `string`   | `""`        |
| `additionalInterfaces[i].extraAddresses[i].ip`   | Address to request, such as 10.0.0.6, written in canonical form. It cannot be changed while the address exists: to use another, remove the address and add one under another name.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                         | `string`   | `""`        |
| `gpus`                                           | List of GPUs to attach (NVIDIA driver requires at least 4 GiB RAM).                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                        | `[]object` | `[]`        |
| `gpus[i].name`                                   | Resource name of the GPU to request directly.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                              | `string`   | `""`        |
| `gpus[i].className`                              | GPUClass to take GPUs of.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                  | `string`   | `""`        |
| `gpus[i].count`                                  | For class entries, a whole number of at least 1; omit count to use 1. All class entries of one VM together may not exceed 1024 GPUs. A raw-name entry is one GPU and ignores count; the API refuses count on it when the gpus list is written.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                             | `int`      | `0`         |
| `cpuModel`                                       | Model specifies the CPU model inside the VMI. List of available models https://github.com/libvirt/libvirt/tree/master/src/cpu_map                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                          | `string`   | `""`        |
| `firmware`                                       | Firmware and boot configuration (UEFI/BIOS selection, Secure Boot, persistent EFI NVRAM).                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                  | `object`   | `{}`        |
| `firmware.bootloader`                            | Bootloader to boot the VM with: "uefi" (OVMF) or "bios" (SeaBIOS). Empty inherits the instanceProfile default.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                             | `string`   | `""`        |
| `firmware.secureBoot`                            | Enable UEFI Secure Boot. Only applies when bootloader is "uefi".                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                           | `bool`     | `false`     |
| `firmware.efiPersistent`                         | Persist EFI NVRAM (e.g. enrolled Secure Boot keys, such as an updated Microsoft UEFI CA) across reboots. Only applies when bootloader is "uefi".                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                           | `bool`     | `false`     |
| `resources`                                      | Resource configuration for the virtual machine. Set whole-number cpu and sockets together with memory to size the VM directly, which overrides `instanceType`. Alongside an `instanceType`, a block that sizes only part of the VM is rejected; a whole-number cpu or sockets on its own sizes nothing and is ignored.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                     | `object`   | `{}`        |
| `resources.cpu`                                  | Number of CPU cores allocated, as a positive whole number such as `2`. Millicore or other unit-suffixed, fractional, zero, negative, above 4294967295 and quoted leading-zero values are rejected at render time, because the value becomes the VM's unsigned integer `domain.cpu.cores`.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                  | `quantity` | `""`        |
| `resources.memory`                               | Amount of memory allocated, as a quantity of at least `1Mi` such as `8Gi`. The API rejects a new or changed value below 1Mi before it stores the application.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                              | `quantity` | `""`        |
| `resources.sockets`                              | Number of CPU sockets (vCPU topology), as a positive whole number such as `1`. Millicore or other unit-suffixed, fractional, zero, negative, above 4294967295 and quoted leading-zero values are rejected at render time, because the value becomes the VM's unsigned integer `domain.cpu.sockets`.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                        | `quantity` | `""`        |
| `sshKeys`                                        | List of SSH public keys for authentication.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                | `[]string` | `[]`        |
| `cloudInit`                                      | Cloud-init user data.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                      | `string`   | `""`        |
| `netplanDhcp`                                    | Supply cloud-init network-data that requests DHCP on every `en*` and `eth*` interface and keeps the DNS search domains DHCP offers. Needed for a netplan guest (Ubuntu, Debian) to address a secondary network such as a VPC subnet. Leave it off for a guest rendered by anything other than netplan, which would lose DHCP on every interface, and for a guest that configures an interface statically through netplan, which this configuration would shadow. Turning it on for a VM that has neither `cloudInit` nor `sshKeys` adds a cloud-init disk, and the guest's next boot is then treated as a first boot. cloud-init applies network-data on a first boot only; the user-data this chart renders for `sshKeys` asks it to do so on every boot, so that further addresses (extraAddresses) bound after the first boot reach the guest. A VM with its own `cloudInit` needs `updates: {network: {when: [boot]}}` in it for that. | `bool`     | `false`     |
| `cloudInitSeed`                                  | Seed string to generate SMBIOS UUID for the VM.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                            | `string`   | `""`        |
| `terminationGracePeriodSeconds`                  | Seconds the guest gets to shut down cleanly (ACPI power button, or the guest agent) before the VM is stopped forcefully. Raise it for guests that need longer, such as Windows or databases. A change takes effect after the VM's next restart.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                            | `int`      | `30`        |
| `schedulingClass`                                | Name of a SchedulingClass CR (cluster-scoped, group cozystack.io) used in place of the tenant's for this application's pods. A pod gets its class when it is created, so running pods keep theirs until they are recreated. Must be the tenant's own class or one listed in the tenant's `allowedSchedulingClasses`. Setting any other value is refused, and the pods of an application whose class is not, or no longer, in that list get the tenant's class. Empty means inherit from the tenant.                                                                                                                                                                                                                                                                                                                                                                                                                                        | `string`   | `""`        |


### Substrate

| Name           | Description                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                        | Type     | Value      |
| -------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ | -------- | ---------- |
| `substrate`    | Which hypervisor runs the machine. `kubevirt` runs it as a pod inside this cluster. `proxmox` runs it on the external Proxmox VE cluster the platform's proxmox-vm package points at, with the same values: the disks are vm-disk objects of the same substrate, `networks` name entries of the platform's catalog (each port gets an address from the catalog's IP pool; an empty list means the platform's default tenant network, the counterpart of the pod network), `instanceType`, `instanceProfile` and `gpus` are mapped through the catalog, `cloudInit` plus `sshKeys` reach the guest as a NoCloud ISO, and `external` publishes the machine through the same Service. What Proxmox has no exact counterpart for maps to the nearest one and is listed in the release notes: `netplanDhcp` (the address is the platform's anyway), `runStrategy` RerunOnFailure and Once (start like Always), the `rt1` types (pinned cores, no realtime scheduling). A machine cannot move between substrates: the chart reads the live object and refuses to switch. | `string` | `kubevirt` |
| `proxmox`      | Proxmox substrate settings.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                        | `object` | `{}`       |
| `proxmox.node` | Proxmox node the machine runs on. Empty takes the node of its first disk, which is where all its disks have to be.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                 | `string` | `""`       |


## U Series

The U Series is quite neutral and provides resources for
general purpose applications.

*U* is the abbreviation for "Universal", hinting at the universal
attitude towards workloads.

VMs of instance types will share physical CPU cores on a
time-slice basis with other VMs.

### U Series Characteristics

Specific characteristics of this series are:
- *Burstable CPU performance* - The workload has a baseline compute
  performance but is permitted to burst beyond this baseline, if
  excess compute resources are available.
- *vCPU-To-Memory Ratio (1:4)* - A vCPU-to-Memory ratio of 1:4, for less
  noise per node.

## O Series

The O Series is based on the U Series, with the only difference
being that memory is overcommitted.

*O* is the abbreviation for "Overcommitted".

### UO Series Characteristics

Specific characteristics of this series are:
- *Burstable CPU performance* - The workload has a baseline compute
  performance but is permitted to burst beyond this baseline, if
  excess compute resources are available.
- *Overcommitted Memory* - Memory is over-committed in order to achieve
  a higher workload density.
- *vCPU-To-Memory Ratio (1:4)* - A vCPU-to-Memory ratio of 1:4, for less
  noise per node.

## CX Series

The CX Series provides exclusive compute resources for compute
intensive applications.

*CX* is the abbreviation of "Compute Exclusive".

The exclusive resources are given to the compute threads of the
VM. In order to ensure this, some additional cores (depending
on the number of disks and NICs) will be requested to offload
the IO threading from cores dedicated to the workload.
In addition, in this series, the NUMA topology of the used
cores is provided to the VM.

### CX Series Characteristics

Specific characteristics of this series are:
- *Hugepages* - Hugepages are used in order to improve memory
  performance.
- *Dedicated CPU* - Physical cores are exclusively assigned to every
  vCPU in order to provide fixed and high compute guarantees to the
  workload.
- *Isolated emulator threads* - Hypervisor emulator threads are isolated
  from the vCPUs in order to reduce emaulation related impact on the
  workload.
- *vNUMA* - Physical NUMA topology is reflected in the guest in order to
  optimize guest sided cache utilization.
- *vCPU-To-Memory Ratio (1:2)* - A vCPU-to-Memory ratio of 1:2.

## M Series

The M Series provides resources for memory intensive
applications.

*M* is the abbreviation of "Memory".

### M Series Characteristics

Specific characteristics of this series are:
- *Hugepages* - Hugepages are used in order to improve memory
  performance.
- *Burstable CPU performance* - The workload has a baseline compute
  performance but is permitted to burst beyond this baseline, if
  excess compute resources are available.
- *vCPU-To-Memory Ratio (1:8)* - A vCPU-to-Memory ratio of 1:8, for much
  less noise per node.

## RT Series

The RT Series provides resources for realtime applications, like Oslat.

*RT* is the abbreviation for "realtime".

This series of instance types requires nodes capable of running
realtime applications.

### RT Series Characteristics

Specific characteristics of this series are:
- *Hugepages* - Hugepages are used in order to improve memory
  performance.
- *Dedicated CPU* - Physical cores are exclusively assigned to every
  vCPU in order to provide fixed and high compute guarantees to the
  workload.
- *Isolated emulator threads* - Hypervisor emulator threads are isolated
  from the vCPUs in order to reduce emaulation related impact on the
  workload.
- *vCPU-To-Memory Ratio (1:4)* - A vCPU-to-Memory ratio of 1:4 starting from
  the medium size.

## Development

To get started with customizing or creating your own instancetypes and preferences
see [DEVELOPMENT.md](./DEVELOPMENT.md).

## Resources

The following instancetype resources are provided by Cozystack:

Name | vCPUs | Memory
-----|-------|-------
cx1.2xlarge  |  8  |  16Gi
cx1.2xlarge1gi  |  8  |  16Gi
cx1.4xlarge  |  16  |  32Gi
cx1.4xlarge1gi  |  16  |  32Gi
cx1.8xlarge  |  32  |  64Gi
cx1.8xlarge1gi  |  32  |  64Gi
cx1.large  |  2  |  4Gi
cx1.large1gi  |  2  |  4Gi
cx1.medium  |  1  |  2Gi
cx1.medium1gi  |  1  |  2Gi
cx1.xlarge  |  4  |  8Gi
cx1.xlarge1gi  |  4  |  8Gi
d1.2xlarge  |  8  |  32Gi
d1.2xmedium  |  2  |  4Gi
d1.4xlarge  |  16  |  64Gi
d1.8xlarge  |  32  |  128Gi
d1.large  |  2  |  8Gi
d1.medium  |  1  |  4Gi
d1.micro  |  1  |  1Gi
d1.nano  |  1  |  512Mi
d1.small  |  1  |  2Gi
d1.xlarge  |  4  |  16Gi
gn1.2xlarge  |  8  |  32Gi
gn1.4xlarge  |  16  |  64Gi
gn1.8xlarge  |  32  |  128Gi
gn1.xlarge  |  4  |  16Gi
m1.2xlarge  |  8  |  64Gi
m1.2xlarge1gi  |  8  |  64Gi
m1.4xlarge  |  16  |  128Gi
m1.4xlarge1gi  |  16  |  128Gi
m1.8xlarge  |  32  |  256Gi
m1.8xlarge1gi  |  32  |  256Gi
m1.large  |  2  |  16Gi
m1.large1gi  |  2  |  16Gi
m1.xlarge  |  4  |  32Gi
m1.xlarge1gi  |  4  |  32Gi
n1.2xlarge  |  16  |  32Gi
n1.4xlarge  |  32  |  64Gi
n1.8xlarge  |  64  |  128Gi
n1.large  |  4  |  8Gi
n1.medium  |  4  |  4Gi
n1.xlarge  |  8  |  16Gi
o1.2xlarge  |  8  |  32Gi
o1.4xlarge  |  16  |  64Gi
o1.8xlarge  |  32  |  128Gi
o1.large  |  2  |  8Gi
o1.medium  |  1  |  4Gi
o1.micro  |  1  |  1Gi
o1.nano  |  1  |  512Mi
o1.small  |  1  |  2Gi
o1.xlarge  |  4  |  16Gi
rt1.2xlarge  |  8  |  32Gi
rt1.4xlarge  |  16  |  64Gi
rt1.8xlarge  |  32  |  128Gi
rt1.large  |  2  |  8Gi
rt1.medium  |  1  |  4Gi
rt1.micro  |  1  |  1Gi
rt1.small  |  1  |  2Gi
rt1.xlarge  |  4  |  16Gi
u1.2xlarge  |  8  |  32Gi
u1.2xmedium  |  2  |  4Gi
u1.4xlarge  |  16  |  64Gi
u1.8xlarge  |  32  |  128Gi
u1.large  |  2  |  8Gi
u1.medium  |  1  |  4Gi
u1.micro  |  1  |  1Gi
u1.nano  |  1  |  512Mi
u1.small  |  1  |  2Gi
u1.xlarge  |  4  |  16Gi

The following preference resources are provided by Cozystack:

Name | Guest OS
-----|---------
alpine | Alpine
centos.stream10 | CentOS Stream 10
centos.stream10.desktop | CentOS Stream 10
centos.stream9 | CentOS Stream 9
centos.stream9.desktop | CentOS Stream 9
centos.stream9.dpdk | CentOS Stream 9
cirros | Cirros
debian | Debian
fedora | Fedora (amd64)
fedora.arm64 | Fedora (arm64)
fedora.s390x | Fedora (s390x)
legacy | Legacy Guest
linux | Linux Guest
linux.efi | Linux EFI Guest
linux.virtiotransitional | Linux Virtio Transitional Guest
opensuse.leap | OpenSUSE Leap
opensuse.tumbleweed | OpenSUSE Tumbleweed
oraclelinux | Oracle Linux
rhel.10 | Red Hat Enterprise Linux 10 (amd64)
rhel.10.arm64 | Red Hat Enterprise Linux 10 (arm64)
rhel.10.s390x | Red Hat Enterprise Linux 10 (s390x)
rhel.7 | Red Hat Enterprise Linux 7
rhel.7.desktop | Red Hat Enterprise Linux 7
rhel.8 | Red Hat Enterprise Linux 8
rhel.8.desktop | Red Hat Enterprise Linux 8
rhel.8.dpdk | Red Hat Enterprise Linux 8
rhel.9 | Red Hat Enterprise Linux 9 (amd64)
rhel.9.arm64 | Red Hat Enterprise Linux 9 (arm64)
rhel.9.desktop | Red Hat Enterprise Linux 9 Desktop (amd64)
rhel.9.dpdk | Red Hat Enterprise Linux 9 DPDK (amd64)
rhel.9.realtime | Red Hat Enterprise Linux 9 Realtime (amd64)
rhel.9.s390x | Red Hat Enterprise Linux 9 (s390x)
sles | SUSE Linux Enterprise Server
ubuntu | Ubuntu
windows.10 | Microsoft Windows 10
windows.10.virtio | Microsoft Windows 10 (virtio)
windows.11 | Microsoft Windows 11
windows.11.virtio | Microsoft Windows 11 (virtio)
windows.2k12 | Microsoft Windows Server 2012/2012 R2
windows.2k12.virtio | Microsoft Windows Server 2012/2012 R2 (virtio)
windows.2k16 | Microsoft Windows Server 2016
windows.2k16.virtio | Microsoft Windows Server 2016 (virtio)
windows.2k19 | Microsoft Windows Server 2019
windows.2k19.virtio | Microsoft Windows Server 2019 (virtio)
windows.2k22 | Microsoft Windows Server 2022
windows.2k22.virtio | Microsoft Windows Server 2022 (virtio)
windows.2k25 | Microsoft Windows Server 2025
windows.2k25.virtio | Microsoft Windows Server 2025 (virtio)
windows.2k3 | Microsoft Windows Server 2003
windows.2k8 | Microsoft Windows Server 2008/2008 R2
windows.2k8.virtio | Microsoft Windows Server 2008/2008 R2 (virtio)
windows.7 | Microsoft Windows 7
windows.7.virtio | Microsoft Windows 7 (virtio)
windows.xp | Microsoft Windows XP
