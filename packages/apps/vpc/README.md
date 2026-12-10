# VPC

VPC offers a subset of dedicated subnets with networking services related to it.
As the service evolves, it will provide more ways to isolate your workloads.

## Service details

To function, the service requires kube-ovn and multus CNI to be present, so by default it will only work on `paas-full` bundle.
Kube-ovn provides VPC and Subnet resources and performs isolation and networking maintenance such as DHCP. Under the hood it uses ovn virtual routers and virtual switches.
Multus enables a multi-nic capability, so a pod or a VM could have two or more network interfaces.

Currently every workload will have a connection to a default management network which will also have a default gateway, and the majority of traffic will go through it.
VPC subnets are for now an additional dedicated networking spaces.

## Deployment notes

VPC name must be unique within a tenant.
Subnet name and ip address range must be unique within a VPC.
Subnet ip address space must not overlap with the default management network ip address range, subsets of 172.16.0.0/12 are recommended.
Currently there are no fail-safe checks, however they are planned for the future.

Different VPCs may have subnets with overlapping ip address ranges.

A VM or a pod may be connected to multiple secondary Subnets at once. Each secondary connection will be represented as an additional network interface.

## Parameters

### Common parameters

| Name                         | Description                                                                                                                                                                                                                                                                                                                                     | Type       | Value   |
| ---------------------------- | ----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- | ---------- | ------- |
| `subnets`                    | Subnets of a VPC                                                                                                                                                                                                                                                                                                                                | `[]object` | `[]`    |
| `subnets[i].name`            | Subnet name                                                                                                                                                                                                                                                                                                                                     | `string`   | `""`    |
| `subnets[i].cidr`            | IP address range                                                                                                                                                                                                                                                                                                                                | `string`   | `""`    |
| `subnets[i].allowSubnets`    | Additional source CIDRs admitted into this private subnet, such as remote networks routed in through a gateway VM. Overlay subnets only: a Proxmox-backed subnet is not private and refuses it.                                                                                                                                                 | `[]string` | `[]`    |
| `subnets[i].proxmox`         | Back this subnet with a Proxmox VLAN so Proxmox VMs, including Proxmox-backed Kubernetes workers, can attach to it. IPv4 only, prefix /8 to /28.                                                                                                                                                                                                | `*object`  | `null`  |
| `subnets[i].proxmox.zone`    | ProxmoxNetworkZone the VLAN comes from. Empty selects the only zone and fails when there are several.                                                                                                                                                                                                                                           | `string`   | `""`    |
| `subnets[i].proxmox.vmRange` | Address range Proxmox VMs take addresses from, as first-last, inside the CIDR and after the gateway. Kube-OVN never hands these addresses to pods. Defaults to the middle half of the subnet.                                                                                                                                                   | `string`   | `""`    |
| `peers`                      | VPC peering connections (bidirectional declaration required)                                                                                                                                                                                                                                                                                    | `[]object` | `[]`    |
| `peers[i].vpcName`           | Logical name of the remote VPC (without "virtualprivatecloud-" prefix)                                                                                                                                                                                                                                                                          | `string`   | `""`    |
| `peers[i].tenantNamespace`   | Namespace of the remote tenant                                                                                                                                                                                                                                                                                                                  | `string`   | `""`    |
| `egress`                     | Outbound access for Proxmox-backed subnets.                                                                                                                                                                                                                                                                                                     | `object`   | `{}`    |
| `egress.enabled`             | Route traffic from the Proxmox-backed subnets to destinations outside the VPC through a VPC egress gateway that SNATs it onto the zone's transit network. Needed by Proxmox-backed Kubernetes workers to reach their control plane and image registries. A route to anything narrower than 0.0.0.0/0, such as a peered VPC, keeps its next hop. | `bool`     | `false` |
| `egress.replicas`            | Egress gateway pods.                                                                                                                                                                                                                                                                                                                            | `int`      | `1`     |
| `egress.internalCidr`        | Optional CIDR (a /29 is enough) for a dedicated overlay subnet that holds the gateway pods' primary interface. By default they sit on the first Proxmox-backed subnet. Must not overlap any other subnet in the cluster.                                                                                                                        | `string`   | `""`    |
| `routes`                     | Static routes for the VPC                                                                                                                                                                                                                                                                                                                       | `[]object` | `[]`    |
| `routes[i].cidr`             | Destination CIDR                                                                                                                                                                                                                                                                                                                                | `string`   | `""`    |
| `routes[i].nextHopIP`        | Next hop IP address. Must lie inside one of this VPC's subnets, or in 169.254.0.0/16 when peers are declared.                                                                                                                                                                                                                                   | `string`   | `""`    |


## Examples
```yaml
apiVersion: apps.cozystack.io/v1alpha1
kind: VirtualPrivateCloud
metadata:
  name: vpc00
spec:
  subnets:
    - name: sub00
      cidr: 172.16.0.0/24
    - name: sub01
      cidr: 172.16.1.0/24
    - name: sub02
      cidr: 172.16.2.0/24
```
