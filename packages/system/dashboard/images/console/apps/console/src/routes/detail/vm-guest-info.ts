import type { K8sCondition } from "@cozystack/k8s-client"

const GUEST_AGENT_SOURCE = "guest-agent"

export interface GuestOSInfo {
  name?: string
  prettyName?: string
  version?: string
  kernelRelease?: string
  machine?: string
}

export interface VMIInterface {
  name?: string
  interfaceName?: string
  ipAddresses?: string[]
  mac?: string
  infoSource?: string
}

// KubeVirt stamps AgentConnected with lastProbeTime only.
type VMICondition = K8sCondition & { lastProbeTime?: string }

export interface VMIStatus {
  conditions?: VMICondition[]
  guestOSInfo?: GuestOSInfo
  interfaces?: VMIInterface[]
}

export interface GuestAgentInfo {
  hostname?: string
  guestAgentVersion?: string
}

export function osLabel(os: GuestOSInfo | undefined): string | undefined {
  if (!os) return undefined
  if (os.prettyName) return os.prettyName
  const parts = [os.name, os.version].filter(Boolean)
  return parts.length > 0 ? parts.join(" ") : undefined
}

// KubeVirt joins the sources of one interface's data with ", ".
export function reportedByAgent(iface: VMIInterface): boolean {
  return (iface.infoSource ?? "").split(", ").includes(GUEST_AGENT_SOURCE)
}
