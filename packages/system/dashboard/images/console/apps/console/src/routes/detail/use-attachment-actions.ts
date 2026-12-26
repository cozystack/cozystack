import { useK8sList, useSelfSubjectAccessReview, type K8sResource } from "@cozystack/k8s-client"
import type { ApplicationDefinition, ApplicationInstance } from "@cozystack/types"
import { appInstanceLabel } from "../../lib/labels.ts"
import { ATTACHMENT_GROUP } from "./attachment-form.ts"

const TENANT_FACING_LABEL = "internal.cozystack.io/tenantresource"
// On Services a tenant cluster's cloud-controller-manager created.
const TENANT_CLUSTER_SERVICE_LABEL = "cluster.x-k8s.io/tenant-service-name"

// The controller refuses every other Service of the application.
function attachable(service: K8sResource): boolean {
  const { labels, ownerReferences } = service.metadata
  return (
    labels?.[TENANT_FACING_LABEL] === "true" &&
    !(TENANT_CLUSTER_SERVICE_LABEL in labels) &&
    !ownerReferences?.some((ref) => ref.kind === "EndpointAttachment")
  )
}

// Fail closed: while the review loads or errors the action stays hidden.
function useAllowed(namespace: string, verb: "create" | "delete"): boolean {
  const review = useSelfSubjectAccessReview({
    resourceAttributes: { namespace, group: ATTACHMENT_GROUP, resource: "endpointattachments", verb },
  })
  return !review.isLoading && !review.error && review.allowed
}

export function useAttachmentActions(
  ad: ApplicationDefinition | undefined,
  instance: ApplicationInstance | undefined,
) {
  const namespace = instance?.metadata.namespace ?? ""
  const labelSelector = ad && instance ? appInstanceLabel(ad, instance) : ""
  const { data } = useK8sList<K8sResource>(
    { apiGroup: "", apiVersion: "v1", plural: "services", namespace },
    { labelSelector, enabled: !!namespace && !!labelSelector },
  )
  const services = (data?.items ?? []).filter(attachable).map((s) => s.metadata.name)
  const mayCreate = useAllowed(namespace, "create")
  const canDelete = useAllowed(namespace, "delete")
  return { services, canAttach: mayCreate && services.length > 0, canDelete }
}
