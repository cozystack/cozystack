{{- /*
  Runtime Service addresses stay out of the template hash: hashing them
  would replace workers on a Service re-address. The two addresses are the
  only placeholders the Job fills in, under a reserved marker no tenant value
  may carry; every other value, the release and namespace included, is
  rendered here. Tenant inputs are YAML data, not shell expressions.

  The worker joins https://<release>.<ns>.svc:6443 by name. kubeadm also
  reads the server name from the cluster-info ConfigMap the control plane
  publishes, so the name has to resolve during the join itself. On the first
  boot the files below are written after systemd-resolved has started, and a
  resolved drop-in takes effect only from the next boot; /etc/hosts is read
  on every lookup, so the apiserver entry there is what makes the first join
  work.
*/}}
{{- define "kubernetes.kairosConfigTemplateSpec" -}}
{{- $root := .root }}
{{- $isProxmox := eq ($root.Values.substrate | default "kubevirt") "proxmox" }}
{{- $group := .group }}
{{- $kubeletVersion := include "kubernetes-nodes.kubernetesVersion" (dict "root" $root "class" .class) }}
{{- $dnsDomain := include "kubernetes.tenantClusterDomain" $root }}
{{- $apiserver := printf "%s.%s.svc" (include "kubernetes-nodes.clusterName" $root) $root.Release.Namespace }}
{{- $mgmtClusterDomain := (index ($root.Values._cluster | default dict) "cluster-domain") | default "cozy.local" }}
{{- $searchDomains := list (printf "svc.%s" $mgmtClusterDomain) $mgmtClusterDomain }}
{{- if ne $mgmtClusterDomain "cluster.local" }}
{{-   $searchDomains = concat $searchDomains (list "svc.cluster.local" "cluster.local") }}
{{- end }}
{{- $r := include "kubernetes-nodes.kubeletReservations" (dict "root" $root "group" $group) | fromYaml -}}
spec:
  template:
    spec:
      role: worker
      distribution: kubeadm
      kubernetesVersion: "{{ $kubeletVersion }}"
      serverAddress: "https://{{ $apiserver }}:6443"
      userName: kairos
      userGroups:
        - admin
      {{- /* The provider refuses a worker without a credential. "*" goes
             into /etc/shadow as is and matches no password, so there is no
             password login; unlike "!", sshd does not treat it as a locked
             account, so sshPublicKey still works. */}}
      userPassword: "*"
      {{- with $root.Values.sshKeys }}
      sshPublicKey: {{ first . | quote }}
      {{- end }}
      files:
        - path: /etc/hosts
          permissions: "0644"
          owner: root:root
          content: |
            127.0.0.1 localhost
            ::1 localhost ip6-localhost ip6-loopback
            __COZY_RUNTIME_SVC_IP__ {{ $apiserver }} {{ $apiserver }}.{{ $dnsDomain }}
        - path: /etc/systemd/resolved.conf.d/cozystack.conf
          permissions: "0644"
          owner: root:root
          content: |
            [Resolve]
            {{- /* An off-cluster Proxmox VM cannot reach the management
                   CoreDNS ClusterIP, so it resolves through the pool's
                   dnsServers. */}}
            {{- if $isProxmox }}
            DNS={{ join " " $root.Values.proxmox.dnsServers }}
            {{- else }}
            DNS=__COZY_RUNTIME_COREDNS_IP__
            {{- end }}
            Domains={{ join " " $searchDomains }}
        {{- /* With cloud-provider=external the kubelet reports no address of
               its own and the CCM takes the node's addresses from the
               provided-node-ip annotation, which only --node-ip sets; the
               Kairos image has no guest agent the CCM could ask instead. The
               address comes from DHCP and is unknown at render time, so it is
               read from the default route before every kubelet start. */}}
        {{- if $isProxmox }}
        - path: /etc/kubernetes/kairos-node-ip.sh
          permissions: "0755"
          owner: root:root
          content: |
            #!/bin/sh
            ip=$(ip -4 route get 1.1.1.1 | sed -n 's/.* src \([0-9.]*\).*/\1/p')
            [ -n "$ip" ] || { echo "kairos-node-ip: no IPv4 source address on the default route" >&2; exit 1; }
            echo "KUBELET_EXTRA_ARGS=--node-ip=$ip" > /etc/sysconfig/kubelet
        - path: /etc/systemd/system/kubelet.service.d/20-node-ip.conf
          permissions: "0644"
          owner: root:root
          content: |
            [Service]
            ExecStartPre=/etc/kubernetes/kairos-node-ip.sh
        {{- end }}
        - path: /etc/kubernetes/kairos-patches/kubeletconfiguration1+merge.yaml
          permissions: "0600"
          owner: root:root
          content: |
            systemReserved:
              cpu: "{{ $r.systemReservedCpu }}"
              memory: "{{ $r.systemReservedMemory }}"
            kubeReserved:
              cpu: "{{ $r.kubeReservedCpu }}"
              memory: "{{ $r.kubeReservedMemory }}"
            evictionHard:
              memory.available: "{{ $r.evictionHardMemory }}"
              nodefs.available: "10%"
              imagefs.available: "15%"
              nodefs.inodesFree: "5%"
            evictionSoft:
              memory.available: "{{ $r.evictionSoftMemory }}"
              nodefs.available: "15%"
              imagefs.available: "20%"
            evictionSoftGracePeriod:
              memory.available: "1m30s"
              nodefs.available: "1m30s"
              imagefs.available: "1m30s"
            evictionMinimumReclaim:
              memory.available: "256Mi"
      kubeadm:
        joinConfiguration:
          {{- /* capmox knows the proxmox:// providerID only after it has
                 written the bootstrap ISO, so the provider cannot render it;
                 the tenant CCM sets it, as for Talos workers on Proxmox. */}}
          {{- if $isProxmox }}
          nodeRegistration:
            kubeletExtraArgs:
              - name: cloud-provider
                value: external
          {{- end }}
          patches:
            directory: /etc/kubernetes/kairos-patches
{{- end }}

{{- define "kubernetes.kairosConfigTemplateHash" -}}
{{- include "kubernetes.kairosConfigTemplateSpec" . | sha256sum | trunc 6 -}}
{{- end }}

{{- /* The class is the only source of a Kairos pool's disk; workerContext has
       refused a class without one. */ -}}
{{- define "kubernetes-nodes.kairosImage" -}}
{{- required (printf "WorkerClass %q has no image" .class.name) (dig "image" "reference" "" .class) -}}
{{- end }}
