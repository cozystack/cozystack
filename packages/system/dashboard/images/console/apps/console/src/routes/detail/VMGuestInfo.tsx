import { useQuery } from "@tanstack/react-query"
import {
  K8sApiError,
  useK8sClient,
  useK8sList,
  type K8sResource,
} from "@cozystack/k8s-client"
import { Section, Spinner, StatusBadge } from "@cozystack/ui"
import type { ApplicationDefinition, ApplicationInstance } from "@cozystack/types"
import { releasePrefix } from "../../lib/app-definitions.ts"
import {
  osLabel,
  reportedByAgent,
  type GuestAgentInfo,
  type VMIStatus,
  type VMIInterface,
} from "./vm-guest-info.ts"

const KUBEVIRT_GROUP = "kubevirt.io"
const KUBEVIRT_SUBRESOURCE_GROUP = "subresources.kubevirt.io"
const KUBEVIRT_VERSION = "v1"

export function VMGuestInfo({
  ad,
  instance,
}: {
  ad: ApplicationDefinition
  instance: ApplicationInstance
}) {
  const ns = instance.metadata.namespace ?? ""
  // The VirtualMachineInstance carries the VirtualMachine's name, which is the
  // release prefix plus the app name, as in VMPowerControls and VncTab.
  const vmName = `${releasePrefix(ad)}${instance.metadata.name}`
  const client = useK8sClient()

  const { data, isLoading, error } = useK8sList<K8sResource<unknown, VMIStatus>>(
    {
      apiGroup: KUBEVIRT_GROUP,
      apiVersion: KUBEVIRT_VERSION,
      plural: "virtualmachineinstances",
      namespace: ns,
    },
    { enabled: !!ns, fieldSelector: `metadata.name=${vmName}` },
  )
  const vmi = data?.items[0]
  const status = vmi?.status
  const agent = status?.conditions?.find((c) => c.type === "AgentConnected")
  const connected = agent?.status === "True"
  const unsupported = status?.conditions?.find(
    (c) => c.type === "AgentVersionNotSupported" && c.status === "True",
  )

  // The hostname is served only by the guestosinfo subresource, which has no
  // watch. Fetched once per agent connection rather than polled; the kernel in
  // the key refetches it when the agent's first report lands after connecting.
  const guestInfo = useQuery<GuestAgentInfo>({
    queryKey: [
      "kubevirt-guestosinfo",
      ns,
      vmName,
      agent?.lastProbeTime ?? "",
      status?.guestOSInfo?.kernelRelease ?? "",
    ],
    queryFn: () =>
      client.subresource<GuestAgentInfo>(
        KUBEVIRT_SUBRESOURCE_GROUP,
        KUBEVIRT_VERSION,
        "virtualmachineinstances",
        vmName,
        "guestosinfo",
        ns,
        undefined,
        "GET",
      ),
    enabled: connected,
    staleTime: Infinity,
    retry: false,
  })

  const badge = !vmi ? null : connected ? (
    <StatusBadge tone="ok">Connected</StatusBadge>
  ) : (
    <StatusBadge tone="muted">Not connected</StatusBadge>
  )

  return (
    <Section
      title="Guest"
      description="Reported by the QEMU guest agent inside the VM"
      actions={badge}
      className="md:col-span-2"
      bodyClassName="p-0"
    >
      {isLoading ? (
        <div className="flex items-center gap-2 px-5 py-4 text-xs text-slate-500">
          <Spinner /> Loading…
        </div>
      ) : error ? (
        <p className="px-5 py-4 text-sm text-slate-500">
          {error instanceof K8sApiError && error.status === 403
            ? "You do not have access to this VM's guest details."
            : `Could not load guest details: ${error.message}`}
        </p>
      ) : !vmi ? (
        <p className="px-5 py-4 text-sm text-slate-500">
          The VM is not running. Guest details appear once it starts.
        </p>
      ) : (
        <>
          {unsupported && (
            <p className="border-b border-slate-100 px-5 py-3 text-xs text-amber-700">
              {unsupported.message ?? "The guest agent version is not supported."}
            </p>
          )}
          {connected ? (
            <dl className="space-y-2.5 px-5 py-4 text-sm">
              <GuestRow label="Operating system" value={osLabel(status?.guestOSInfo)} />
              <GuestRow label="Kernel" value={status?.guestOSInfo?.kernelRelease} mono />
              <GuestRow label="Architecture" value={status?.guestOSInfo?.machine} mono />
              <GuestRow label="Hostname" value={guestInfo.data?.hostname} mono />
              <GuestRow label="Agent version" value={guestInfo.data?.guestAgentVersion} mono />
            </dl>
          ) : (
            <p className="px-5 py-4 text-sm text-slate-500">
              The guest agent is not connected, so the guest OS, hostname and
              addresses are unknown. Install and start{" "}
              <code className="font-mono text-xs">qemu-guest-agent</code> in the VM
              to see them here.
            </p>
          )}
          <InterfaceTable interfaces={status?.interfaces ?? []} connected={connected} />
        </>
      )}
    </Section>
  )
}

function GuestRow({
  label,
  value,
  mono,
}: {
  label: string
  value: string | undefined
  mono?: boolean
}) {
  return (
    <div className="flex items-center justify-between gap-4">
      <dt className="text-slate-500">{label}</dt>
      <dd className={mono ? "font-mono text-xs text-slate-700" : "text-slate-700"}>
        {value || "—"}
      </dd>
    </div>
  )
}

function InterfaceTable({
  interfaces,
  connected,
}: {
  interfaces: VMIInterface[]
  connected: boolean
}) {
  if (interfaces.length === 0) return null
  return (
    <table className="w-full border-t border-slate-200 text-sm">
      <thead>
        <tr className="border-b border-slate-200 bg-slate-50 text-left text-xs font-medium uppercase tracking-wider text-slate-500">
          <th className="px-4 py-2">Interface</th>
          <th className="px-4 py-2">IP addresses</th>
          <th className="px-4 py-2">MAC</th>
        </tr>
      </thead>
      <tbody className="divide-y divide-slate-100">
        {interfaces.map((iface, i) => (
          <tr key={`${iface.name ?? ""}/${iface.interfaceName ?? ""}/${i}`}>
            <td className="px-4 py-2 font-mono text-xs text-slate-800">
              <div>{iface.interfaceName ?? iface.name ?? "—"}</div>
              {iface.name && iface.interfaceName && iface.name !== iface.interfaceName && (
                <div className="text-slate-500">network {iface.name}</div>
              )}
              {connected && !reportedByAgent(iface) && (
                <div className="text-slate-400">not seen by the agent</div>
              )}
            </td>
            <td className="px-4 py-2 font-mono text-xs text-slate-700">
              {iface.ipAddresses && iface.ipAddresses.length > 0
                ? iface.ipAddresses.map((ip) => <div key={ip}>{ip}</div>)
                : "—"}
            </td>
            <td className="px-4 py-2 font-mono text-xs text-slate-600">{iface.mac ?? "—"}</td>
          </tr>
        ))}
      </tbody>
    </table>
  )
}
