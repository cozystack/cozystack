import type { K8sCondition } from "@cozystack/k8s-client"
import { Section, Spinner, StatusBadge } from "@cozystack/ui"
import type { ApplicationDefinition, ApplicationInstance } from "@cozystack/types"
import {
  useApplicationRoutes,
  type ApplicationRoute,
  type EndpointAttachment,
  type ListState,
} from "./use-app-routes.ts"
import { parentState, type ListenerSets, type ParentState } from "./route-state.ts"

function ParentStatus({ state }: { state: ParentState }) {
  switch (state.state) {
    case "serving":
      return <StatusBadge tone="ok">Serving</StatusBadge>
    case "accepted":
      return <StatusBadge tone="ok">Accepted</StatusBadge>
    case "pending":
      return <StatusBadge tone="muted">Pending</StatusBadge>
    case "loading":
      return <StatusBadge tone="muted">Loading…</StatusBadge>
    case "refused":
      return (
        <>
          <StatusBadge tone="warn">Not accepted: {state.reason}</StatusBadge>
          {state.message && <p className="basis-full text-slate-500">{state.message}</p>}
        </>
      )
  }
}

function ConditionBadge({ condition }: { condition: K8sCondition | undefined }) {
  if (!condition) return <StatusBadge tone="muted">Pending</StatusBadge>
  if (condition.status === "True") return <StatusBadge tone="ok">{condition.type}</StatusBadge>
  return <StatusBadge tone="warn">{condition.reason ?? `Not ${condition.type}`}</StatusBadge>
}

function ConditionMessage({ condition }: { condition: K8sCondition | undefined }) {
  if (!condition?.message || condition.status === "True") return null
  return <p className="basis-full text-slate-500">{condition.message}</p>
}

function ListNotice({ state, empty }: { state: ListState; empty?: string }) {
  if (state.errors.length > 0) {
    return state.errors.map((message) => (
      <p key={message} role="alert" className="px-5 py-4 text-sm text-red-600">{message}</p>
    ))
  }
  if (state.isLoading) {
    return (
      <div className="flex items-center gap-2 px-5 py-4 text-xs text-slate-500">
        <Spinner /> Loading…
      </div>
    )
  }
  return empty ? <div className="px-5 py-6 text-sm text-slate-500">{empty}</div> : null
}

function Address({ url, text }: { url?: string; text: string }) {
  if (!url) return <span className="font-medium text-slate-800">{text}</span>
  return (
    <a
      href={url}
      target="_blank"
      rel="noopener noreferrer"
      className="font-medium text-blue-700 hover:underline"
    >
      {text}
    </a>
  )
}

function RouteRow({ kind, route, listenerSets }: ApplicationRoute & { listenerSets: ListenerSets }) {
  const { name, namespace } = route.metadata
  const parents = (route.spec?.parentRefs ?? []).map((ref) => ({
    ref,
    state: parentState(route, ref, listenerSets),
  }))
  const served = parents.some(({ state }) => state.state === "serving" || state.state === "accepted")
  return (
    <li className="px-5 py-3">
      <p className="font-mono text-xs text-slate-800">
        {name} <span className="font-sans text-slate-500">{kind}</span>
      </p>
      <ul className="mt-1.5 space-y-1 text-xs text-slate-600">
        {route.spec?.hostnames?.map((host) => (
          <li key={host}>
            <Address
              url={served && kind === "HTTPRoute" && !host.startsWith("*") ? `https://${host}` : undefined}
              text={host}
            />
          </li>
        ))}
        {parents.map(({ ref, state }, idx) => {
          const parent = ref.namespace && ref.namespace !== namespace ? `${ref.namespace}/${ref.name}` : ref.name
          return (
            <li key={idx} className="flex flex-wrap items-center gap-x-2">
              <span className="text-slate-500">
                {ref.kind ?? "Gateway"} {parent}
                {ref.sectionName ? ` (${ref.sectionName})` : ""}
              </span>
              <ParentStatus state={state} />
            </li>
          )
        })}
      </ul>
    </li>
  )
}

function AttachmentRow({ attachment }: { attachment: EndpointAttachment }) {
  const { url, addresses, conditions } = attachment.status ?? {}
  const provisioned = conditions?.find((c) => c.type === "Provisioned")
  const { serviceName, portClaimRef } = attachment.spec?.endpoint ?? {}
  const target = portClaimRef ? `PortClaim ${portClaimRef.name}` : `Service ${serviceName}`
  const linked = provisioned?.status === "True" && !!url && /^https?:\/\//.test(url)
  return (
    <li className="px-5 py-3">
      <p className="font-mono text-xs text-slate-800">{attachment.metadata.name}</p>
      <div className="mt-1.5 flex flex-wrap items-center gap-x-2 gap-y-1 text-xs text-slate-600">
        {url && <Address url={linked ? url : undefined} text={url} />}
        {addresses?.map((address) => <Address key={address} text={address} />)}
        <span className="text-slate-500">→ {target}</span>
        <ConditionBadge condition={provisioned} />
        <ConditionMessage condition={provisioned} />
      </div>
    </li>
  )
}

export function RoutesTab({
  ad,
  instance,
}: {
  ad: ApplicationDefinition
  instance: ApplicationInstance
}) {
  const { routes, routesState, listenerSets, attachments, attachmentsState } = useApplicationRoutes(ad, instance)

  return (
    <div className="space-y-6 p-6">
      <Section title="Routes" bodyClassName="p-0">
        <ListNotice state={routesState} empty={routes.length === 0 ? "No routes." : undefined} />
        {routes.length > 0 && (
          <ul className="divide-y divide-slate-100">
            {routes.map((r) => (
              <RouteRow key={`${r.kind}/${r.route.metadata.name}`} {...r} listenerSets={listenerSets} />
            ))}
          </ul>
        )}
      </Section>
      {(attachments.length > 0 || attachmentsState.isLoading || attachmentsState.errors.length > 0) && (
        <Section title="Endpoint attachments" bodyClassName="p-0">
          <ListNotice state={attachmentsState} />
          <ul className="divide-y divide-slate-100">
            {attachments.map((a) => (
              <AttachmentRow key={a.metadata.name} attachment={a} />
            ))}
          </ul>
        </Section>
      )}
    </div>
  )
}
