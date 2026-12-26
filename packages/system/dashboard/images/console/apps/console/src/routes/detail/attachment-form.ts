import { APPS_GROUP } from "@cozystack/types"

export const ATTACHMENT_GROUP = "local.sdn.cozystack.io"
export const ATTACHMENT_VERSION = "v1alpha1"

export type Mechanism = "gateway" | "loadBalancer"
export type GatewayProtocol = "TLSPassthrough" | "TCP"
export type AddressSource = "class" | "claim"

export interface AttachmentForm {
  name: string
  serviceName: string
  mechanism: Mechanism
  hostname: string
  protocol: GatewayProtocol
  addressSource: AddressSource
  /** An IPAddressClass or an IPAddressClaim, as addressSource says. */
  addressName: string
  family: string
  method: string
  ports: string
  allowICMP: boolean
}

const HOSTNAME = /^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$/
const IPV4 = /^\d{1,3}(\.\d{1,3}){3}$/

function portList(ports: string): number[] {
  return ports.split(/[\s,]+/).filter(Boolean).map(Number)
}

/**
 * The first rule of the CRD the form breaks, or undefined. Rules that need the
 * cluster are left to the server.
 */
export function attachmentProblem(form: AttachmentForm): string | undefined {
  if (!form.name.trim()) return "Name is required"
  if (!form.serviceName) return "Service is required"
  if (form.mechanism === "gateway") {
    const hostname = form.hostname.trim()
    if (!hostname) return "Hostname is required"
    if (hostname.length > 253 || !HOSTNAME.test(hostname)) {
      return "Hostname must be a lowercase DNS name without a wildcard"
    }
    if (IPV4.test(hostname)) return "Hostname must not be an IP address"
    return undefined
  }
  if (form.addressSource === "claim" && !form.addressName.trim()) return "IPAddressClaim is required"
  const ports = portList(form.ports)
  if (ports.some((p) => !Number.isInteger(p) || p < 1 || p > 65535)) {
    return "Ports must be numbers from 1 to 65535"
  }
  if (new Set(ports).size !== ports.length) return "Ports must not repeat"
  if (ports.length > 256) return "At most 256 ports can be listed"
  if (form.method === "PortList" && ports.length === 0) return "Method PortList requires ports"
  return undefined
}

function loadBalancer(form: AttachmentForm) {
  const addressName = form.addressName.trim()
  const ports = portList(form.ports)
  return {
    ...(addressName && { [form.addressSource === "claim" ? "claimName" : "className"]: addressName }),
    ...(form.family && { family: form.family }),
    ...(form.method && { method: form.method }),
    ...(ports.length > 0 && { ports }),
    ...(form.method === "PortList" && form.allowICMP && { allowICMP: true }),
  }
}

/**
 * Carries no lineage labels: the EndpointAttachment controller stamps them from
 * applicationRef, together with the owner reference, and the tab lists by them.
 */
export function buildAttachment(form: AttachmentForm, namespace: string, application: { kind: string; name: string }) {
  return {
    apiVersion: `${ATTACHMENT_GROUP}/${ATTACHMENT_VERSION}`,
    kind: "EndpointAttachment",
    metadata: { name: form.name.trim(), namespace },
    spec: {
      applicationRef: { group: APPS_GROUP, ...application },
      endpoint: { serviceName: form.serviceName },
      ...(form.mechanism === "gateway"
        ? { gateway: { hostname: form.hostname.trim(), protocol: form.protocol } }
        : { loadBalancer: loadBalancer(form) }),
    },
  }
}
