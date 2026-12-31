import { K8sApiError, useK8sList, type K8sCondition, type K8sResource } from "@cozystack/k8s-client"
import type { ApplicationDefinition, ApplicationInstance } from "@cozystack/types"
import { appInstanceLabel } from "../../lib/labels.ts"
import { ATTACHMENT_GROUP, ATTACHMENT_VERSION } from "./attachment-form.ts"
import type { ListenerSetResource, RouteResource } from "./route-state.ts"

export interface ApplicationRoute {
  kind: "HTTPRoute" | "TLSRoute" | "TCPRoute"
  route: RouteResource
}

interface AttachmentSpec {
  endpoint?: { serviceName?: string; portClaimRef?: { name: string } }
}

interface AttachmentStatus {
  url?: string
  addresses?: string[]
  conditions?: K8sCondition[]
}

export type EndpointAttachment = K8sResource<AttachmentSpec, AttachmentStatus>

export interface ListState {
  isLoading: boolean
  errors: string[]
}

type ListQuery = ReturnType<typeof useK8sList>

// isPending, not isLoading: React Query pauses the retries of a failed request
// while the tab is hidden, and a paused query is neither loading nor in error.
function listState(...queries: Pick<ListQuery, "data" | "isPending" | "error">[]): ListState {
  return {
    isLoading: queries.some((q) => q.isPending),
    errors: queries.flatMap(({ data, error }) => {
      // The cluster does not serve the kind, so there is nothing to miss.
      const unserved = error instanceof K8sApiError && error.status === 404
      return error && !data && !unserved ? [error.message] : []
    }),
  }
}

/**
 * What publishes an application besides Services and Ingresses: its Gateway API
 * routes and its EndpointAttachments. The tab and its presence probe both read
 * through here, so they share one watch per list.
 */
export function useApplicationRoutes(
  ad: ApplicationDefinition | undefined,
  instance: ApplicationInstance | undefined,
) {
  const namespace = instance?.metadata.namespace ?? ""
  const labelSelector = ad && instance ? appInstanceLabel(ad, instance) : ""
  const opts = { labelSelector, enabled: !!namespace && !!labelSelector }
  const gateway = { apiGroup: "gateway.networking.k8s.io", apiVersion: "v1", namespace }

  const http = useK8sList<RouteResource>({ ...gateway, plural: "httproutes" }, opts)
  const tls = useK8sList<RouteResource>({ ...gateway, plural: "tlsroutes" }, opts)
  const tcp = useK8sList<RouteResource>({ ...gateway, plural: "tcproutes" }, opts)
  const attachments = useK8sList<EndpointAttachment>(
    { apiGroup: ATTACHMENT_GROUP, apiVersion: ATTACHMENT_VERSION, plural: "endpointattachments", namespace },
    opts,
  )

  // Not narrowed to the application: a ListenerSet written before the lineage
  // webhook covered the kind carries no labels.
  const hasListenerSetParent = [http, tls, tcp].some((q) =>
    q.data?.items.some((route) => route.spec?.parentRefs?.some((ref) => ref.kind === "ListenerSet")),
  )
  const listenerSets = useK8sList<ListenerSetResource>(
    { ...gateway, plural: "listenersets" },
    { enabled: opts.enabled && hasListenerSetParent },
  )

  const routes: ApplicationRoute[] = [
    ...(http.data?.items ?? []).map((route) => ({ kind: "HTTPRoute" as const, route })),
    ...(tls.data?.items ?? []).map((route) => ({ kind: "TLSRoute" as const, route })),
    ...(tcp.data?.items ?? []).map((route) => ({ kind: "TCPRoute" as const, route })),
  ]

  return {
    routes,
    listenerSets: { items: listenerSets.data?.items, unreadable: listenerSets.isError },
    attachments: attachments.data?.items ?? [],
    routesState: listState(http, tls, tcp),
    attachmentsState: listState(attachments),
  }
}
