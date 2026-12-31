import type { K8sCondition, K8sResource } from "@cozystack/k8s-client"

type Condition = K8sCondition & { observedGeneration?: number }

export interface ParentRef {
  group?: string
  kind?: string
  namespace?: string
  name: string
  sectionName?: string
  port?: number
}

interface RouteSpec {
  hostnames?: string[]
  parentRefs?: ParentRef[]
}

interface RouteStatus {
  parents?: { parentRef: ParentRef; conditions?: Condition[] }[]
}

export type RouteResource = K8sResource<RouteSpec, RouteStatus>

interface ListenerSetSpec {
  listeners?: { name: string; port: number }[]
}

interface ListenerSetStatus {
  conditions?: Condition[]
  listeners?: { name: string; conditions?: Condition[] }[]
}

export type ListenerSetResource = K8sResource<ListenerSetSpec, ListenerSetStatus>

export interface ListenerSets {
  /** Undefined until the list has loaded. */
  items?: ListenerSetResource[]
  unreadable: boolean
}

/**
 * "accepted" is the route's own status alone, for a parent the tenant cannot
 * read; "serving" also has the word of the ListenerSet and its listener.
 * "pending" waits for a controller, "loading" for our own request.
 */
export type ParentState =
  | { state: "serving" | "accepted" | "pending" | "loading" }
  | { state: "refused"; reason: string; message?: string }

type Refusal = Extract<ParentState, { state: "refused" }>
type Verdict = Refusal | "ok" | "pending"

function sameParent(a: ParentRef, b: ParentRef, routeNamespace: string | undefined): boolean {
  return (
    a.name === b.name &&
    (a.kind ?? "Gateway") === (b.kind ?? "Gateway") &&
    (a.namespace ?? routeNamespace) === (b.namespace ?? routeNamespace) &&
    a.sectionName === b.sectionName &&
    a.port === b.port
  )
}

// The TenantGateway controller sets no observedGeneration, so only a verdict
// that names another generation is stale.
function current(conditions: Condition[] | undefined, generation: number | undefined): Condition[] {
  return (conditions ?? []).filter(
    (c) => c.observedGeneration === undefined || generation === undefined || c.observedGeneration === generation,
  )
}

function refusal(c: Condition): Refusal {
  return { state: "refused", reason: c.reason ?? c.type, message: c.message }
}

function verdict(conditions: Condition[], required: string[]): Verdict {
  const bad = conditions.find(
    (c) =>
      (required.includes(c.type) && c.status === "False") || (c.type === "Conflicted" && c.status === "True"),
  )
  if (bad) return refusal(bad)
  return required.every((type) => conditions.some((c) => c.type === type && c.status === "True"))
    ? "ok"
    : "pending"
}

// Two controllers report on one parent, the Gateway implementation and
// Cozystack's TenantGateway controller, and a refusal by either one counts.
function routeVerdict(route: RouteResource, ref: ParentRef): Verdict {
  const { namespace, generation } = route.metadata
  const conditions = (route.status?.parents ?? [])
    .filter((p) => sameParent(p.parentRef, ref, namespace))
    .flatMap((p) => current(p.conditions, generation))
  return verdict(conditions, ["Accepted"])
}

function listenerSetVerdicts(listenerSet: ListenerSetResource, ref: ParentRef): Verdict[] {
  const { generation } = listenerSet.metadata
  const required = ["Accepted", "Programmed"]
  const listeners = (listenerSet.spec?.listeners ?? [])
    .filter((l) => (!ref.sectionName || l.name === ref.sectionName) && (!ref.port || l.port === ref.port))
    .map((l) => {
      const status = listenerSet.status?.listeners?.find((s) => s.name === l.name)
      return verdict(current(status?.conditions, generation), required)
    })
  // A route that names no listener attaches to all of them, and one is enough.
  const listener = listeners.includes("ok") ? "ok" : (listeners[0] ?? "pending")
  // The listener comes first because its reason is the specific one.
  return [listener, verdict(current(listenerSet.status?.conditions, generation), required)]
}

/**
 * Whether a parent serves the route. Cilium accepts a route even when the
 * ListenerSet it attaches to was refused, so the route's status is not enough.
 */
export function parentState(route: RouteResource, ref: ParentRef, listenerSets: ListenerSets): ParentState {
  const { namespace } = route.metadata
  const verdicts = [routeVerdict(route, ref)]
  const readable =
    ref.kind === "ListenerSet" && (ref.namespace ?? namespace) === namespace && !listenerSets.unreadable
  const loading = readable && !listenerSets.items
  if (readable && !loading) {
    const listenerSet = listenerSets.items?.find((ls) => ls.metadata.name === ref.name)
    verdicts.push(...(listenerSet ? listenerSetVerdicts(listenerSet, ref) : ["pending" as const]))
  }

  const refused = verdicts.find((v) => typeof v === "object")
  if (refused) return refused
  if (loading) return { state: "loading" }
  if (verdicts.includes("pending")) return { state: "pending" }
  return { state: readable ? "serving" : "accepted" }
}
