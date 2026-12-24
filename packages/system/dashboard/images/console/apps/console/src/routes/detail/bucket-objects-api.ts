import { K8sApiError, type K8sClient } from "@cozystack/k8s-client"
import { CREDENTIALS_GROUP, CREDENTIALS_VERSION } from "./use-app-credentials.ts"

/** One object of a listing. */
export interface BucketObject {
  key: string
  size: number
  lastModified: string
  etag?: string
}

/** One page of `credentials/<account>/objects`: what sits directly under `prefix`. */
export interface BucketObjectList {
  prefix: string
  /** Common prefixes ("folders"), each a full key prefix ending in "/". */
  folders: string[]
  objects: BucketObject[]
  /** Token of the next page; absent on the last one. */
  continue?: string
  /** Whether the account may upload and delete. */
  writable: boolean
}

/** A signed link to download or upload one object straight from or to the storage. */
export interface BucketObjectURL {
  key: string
  method: string
  url: string
  expiresAt: string
}

/** Which account of which bucket a request is signed as. */
export interface ObjectsTarget {
  namespace: string
  /** The Credential's name, `<bucket>.<user>`. */
  credential: string
}

/**
 * Why the API would not reach the storage as the account, as it names it in
 * `details.causes[0].reason` of a 409.
 */
export type ObjectsRefusal = "KeysNotIssued" | "ReadOnlyAccount" | "StorageRefused"

const REFUSALS: readonly string[] = ["KeysNotIssued", "ReadOnlyAccount", "StorageRefused"]

interface StatusCauses {
  details?: { causes?: { reason?: string; message?: string }[] }
}

function firstCause(error: unknown): { reason?: string; message?: string } | undefined {
  if (!(error instanceof K8sApiError) || error.status !== 409) return undefined
  const body = error.body
  if (typeof body !== "object" || body === null) return undefined
  return (body as StatusCauses).details?.causes?.[0]
}

/** The API's reason for a 409 on the subresource, when it gave one this client knows. */
export function objectsRefusal(error: unknown): ObjectsRefusal | undefined {
  const reason = firstCause(error)?.reason
  return reason && REFUSALS.includes(reason) ? (reason as ObjectsRefusal) : undefined
}

/**
 * The S3 error code behind a StorageRefused, e.g. AccessDenied. The API puts
 * it last in the cause's message, after a colon.
 */
export function storageRefusalCode(error: unknown): string | undefined {
  if (objectsRefusal(error) !== "StorageRefused") return undefined
  const code = firstCause(error)?.message?.split(": ").pop()
  return code && /^[A-Za-z0-9]+$/.test(code) ? code : undefined
}

function objectsPath(target: ObjectsTarget, query?: Record<string, string | undefined>): string {
  const params = new URLSearchParams()
  for (const [k, v] of Object.entries(query ?? {})) {
    if (v !== undefined) params.set(k, v)
  }
  const qs = params.toString()
  return (
    `/apis/${CREDENTIALS_GROUP}/${CREDENTIALS_VERSION}/namespaces/${encodeURIComponent(target.namespace)}` +
    `/credentials/${encodeURIComponent(target.credential)}/objects${qs ? `?${qs}` : ""}`
  )
}

async function call<T>(client: K8sClient, path: string, init?: RequestInit): Promise<T> {
  const headers = new Headers(init?.headers)
  headers.set("Accept", "application/json")
  const res = await client.raw(path, { ...init, headers })
  const text = await res.text()
  let body: unknown = text
  try {
    body = text ? JSON.parse(text) : undefined
  } catch {
    // Not JSON: a proxy's own error page. Kept as text for the error below.
  }
  if (!res.ok) throw new K8sApiError(res.status, body)
  return body as T
}

/** How many entries one listing request asks for. */
export const OBJECTS_PAGE_SIZE = 200

export function listObjects(
  client: K8sClient,
  target: ObjectsTarget,
  opts: { prefix: string; continue?: string; limit?: number; signal?: AbortSignal },
): Promise<BucketObjectList> {
  return call<BucketObjectList>(
    client,
    objectsPath(target, {
      prefix: opts.prefix,
      continue: opts.continue,
      limit: String(opts.limit ?? OBJECTS_PAGE_SIZE),
    }),
    { signal: opts.signal },
  )
}

/** A link the browser downloads the object from; valid for a few minutes. */
export function downloadLink(client: K8sClient, target: ObjectsTarget, key: string): Promise<BucketObjectURL> {
  return call<BucketObjectURL>(client, objectsPath(target, { key }))
}

/** A link the browser uploads the object to with a PUT; valid for a few minutes. */
export function uploadLink(client: K8sClient, target: ObjectsTarget, key: string, signal?: AbortSignal): Promise<BucketObjectURL> {
  return call<BucketObjectURL>(client, objectsPath(target), {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ key }),
    signal,
  })
}

export async function deleteObject(client: K8sClient, target: ObjectsTarget, key: string): Promise<void> {
  await call<unknown>(client, objectsPath(target, { key }), { method: "DELETE" })
}

/** Whether an object with exactly this key exists. */
export async function objectExists(client: K8sClient, target: ObjectsTarget, key: string, signal?: AbortSignal): Promise<boolean> {
  const page = await listObjects(client, target, { prefix: key, limit: 1, signal })
  return page.objects.some((o) => o.key === key)
}

/** The last segment of a key or of a folder prefix: what a row is called. */
export function baseName(key: string): string {
  const trimmed = key.endsWith("/") ? key.slice(0, -1) : key
  return trimmed.slice(trimmed.lastIndexOf("/") + 1)
}

/** The folders a prefix walks through, outermost first: `a/b/` gives `a/`, `a/b/`. */
export function prefixTrail(prefix: string): { name: string; prefix: string }[] {
  const parts = prefix.split("/").filter(Boolean)
  return parts.map((name, i) => ({ name, prefix: `${parts.slice(0, i + 1).join("/")}/` }))
}

/**
 * What is wrong with a name typed for a new folder, or undefined. A folder is
 * one path segment: a slash would make two, and "." and ".." are how S3
 * clients on a filesystem spell "here" and "up".
 */
export function folderNameProblem(name: string): string | undefined {
  const trimmed = name.trim()
  if (!trimmed) return "Enter a name."
  if (trimmed.includes("/")) return "A folder name cannot contain a slash."
  if (trimmed === "." || trimmed === "..") return "This name is reserved."
  if (new TextEncoder().encode(trimmed).length > 255) return "The name is too long."
  return undefined
}

/** The most one PUT carries; S3 takes larger objects only in parts. */
export const MAX_UPLOAD_BYTES = 5 * 1024 ** 3

/** A size as the table shows it. */
export function objectSize(bytes: number): string {
  const units = ["B", "KiB", "MiB", "GiB", "TiB"]
  let value = bytes
  let unit = 0
  while (value >= 1024 && unit < units.length - 1) {
    value /= 1024
    unit++
  }
  return `${unit === 0 ? value : value.toFixed(1)} ${units[unit]}`
}
