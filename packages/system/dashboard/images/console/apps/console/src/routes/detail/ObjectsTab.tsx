import { useCallback, useDeferredValue, useMemo, useRef, useState, type DragEvent, type ReactNode } from "react"
import { Link, useSearchParams } from "react-router"
import { useInfiniteQuery, useQueryClient } from "@tanstack/react-query"
import { ChevronRight, Download, File, Folder, FolderPlus, RefreshCw, Trash2, Upload as UploadIcon, X } from "lucide-react"
import { K8sApiError, useK8sClient, useSelfSubjectAccessReview } from "@cozystack/k8s-client"
import type { ApplicationInstance } from "@cozystack/types"
import { Button, Section, Spinner, cn } from "@cozystack/ui"
import {
  DialogBackdrop,
  DialogDescription,
  DialogPopup,
  DialogPortal,
  DialogRoot,
  DialogTitle,
} from "../../components/ui/dialog.tsx"
import { formatTime } from "./credential-origin.ts"
import { CREDENTIALS_GROUP, type Credential } from "./use-app-credentials.ts"
import {
  baseName,
  deleteObject,
  downloadLink,
  folderNameProblem,
  listObjects,
  objectExists,
  objectSize,
  objectsRefusal,
  prefixTrail,
  storageRefusalCode,
  type BucketObjectList,
  type ObjectsTarget,
} from "./bucket-objects-api.ts"
import { useObjectUploads, type Upload } from "./use-object-uploads.ts"

interface Row {
  kind: "folder" | "object"
  /** Full key, or the full prefix of a folder. */
  key: string
  name: string
  size?: number
  lastModified?: string
}

/** A page of the listing, or the reason the account cannot list yet. */
type ListedPage = BucketObjectList & { refused?: "KeysNotIssued" }

const NOTHING_LISTED: BucketObjectList = { prefix: "", folders: [], objects: [], writable: false }

function isReadOnly(instance: ApplicationInstance | undefined, user: string | undefined): boolean {
  const users = instance?.spec?.users
  if (typeof users !== "object" || users === null || !user) return false
  const entry = (users as Record<string, unknown>)[user]
  return typeof entry === "object" && entry !== null && (entry as { readonly?: unknown }).readonly === true
}

/**
 * The content of a bucket: folders (key prefixes) and objects under the
 * prefix in `?prefix=`, with download, upload and delete. Every request is
 * made as one account of the bucket, the one in `?account=`: the API server
 * lists and deletes with that account's keys and signs short-lived links,
 * and the object bodies travel between the browser and the storage directly.
 * No key reaches the page.
 */
export function ObjectsTab({
  namespace,
  instance,
  credentials,
  isLoading,
  error,
  credentialsHref,
}: {
  namespace: string
  instance: ApplicationInstance | undefined
  credentials: Credential[]
  isLoading: boolean
  error: Error | null
  credentialsHref: string
}) {
  const [params, setParams] = useSearchParams()
  // Accounts that can write come first, so the default one can upload.
  const accounts = useMemo(
    () =>
      [...credentials].sort(
        (a, b) => Number(isReadOnly(instance, a.spec?.user)) - Number(isReadOnly(instance, b.spec?.user)),
      ),
    [credentials, instance],
  )
  const selected = accounts.find((c) => c.spec?.user === params.get("account")) ?? accounts[0]
  const target = useMemo<ObjectsTarget | undefined>(
    () => (selected ? { namespace, credential: selected.metadata.name } : undefined),
    [namespace, selected],
  )

  const selectAccount = (user: string) => {
    setParams((p) => {
      const out = new URLSearchParams(p)
      out.set("account", user)
      return out
    })
  }

  return (
    <div className="space-y-4 p-6">
      {error ? (
        <p role="alert" className="text-sm text-red-600">{error.message}</p>
      ) : isLoading ? (
        <div className="flex items-center gap-2 text-sm text-slate-500"><Spinner /> Loading…</div>
      ) : !selected || !target ? (
        <Notice title="This bucket has no users yet">
          Objects are browsed as one of the bucket's users. Add a user to the bucket, then come back here.
        </Notice>
      ) : (
        <>
          {accounts.length > 1 && (
            <label className="flex items-center gap-2 text-sm text-slate-600">
              Browse as
              <select
                value={selected.spec?.user ?? ""}
                onChange={(e) => selectAccount(e.target.value)}
                className="h-8 rounded-lg border border-slate-300 bg-white px-2 text-sm text-slate-900"
              >
                {accounts.map((c) => (
                  <option key={c.metadata.name} value={c.spec?.user ?? ""}>
                    {c.spec?.user}{isReadOnly(instance, c.spec?.user) ? " (read-only)" : ""}
                  </option>
                ))}
              </select>
            </label>
          )}
          <Browser
            key={target.credential}
            target={target}
            user={selected.spec?.user ?? selected.metadata.name}
            credentialsHref={credentialsHref}
          />
        </>
      )}
    </div>
  )
}

// Fail closed: while the review loads or errors the action stays hidden.
function useAllowed(namespace: string, verb: "create" | "delete"): boolean {
  const review = useSelfSubjectAccessReview({
    resourceAttributes: { namespace, group: CREDENTIALS_GROUP, resource: "credentials", subresource: "objects", verb },
  })
  return !review.isLoading && !review.error && review.allowed
}

function Browser({ target, user, credentialsHref }: { target: ObjectsTarget; user: string; credentialsHref: string }) {
  const client = useK8sClient()
  const queryClient = useQueryClient()
  const [params, setParams] = useSearchParams()
  const prefix = params.get("prefix") ?? ""
  const [filter, setFilter] = useState("")
  const deferredFilter = useDeferredValue(filter)
  const fileInput = useRef<HTMLInputElement>(null)
  const [deleting, setDeleting] = useState<Row | null>(null)
  const [deleteBusy, setDeleteBusy] = useState(false)
  const [replacing, setReplacing] = useState<{ files: File[]; existing: string[] } | null>(null)
  const [newFolder, setNewFolder] = useState(false)
  const [dragOver, setDragOver] = useState(false)
  const [actionError, setActionError] = useState<Error | null>(null)

  const mayUpload = useAllowed(target.namespace, "create")
  const mayDelete = useAllowed(target.namespace, "delete")

  const baseKey = useMemo(() => ["bucket-objects", target.namespace, target.credential], [target])
  const list = useInfiniteQuery<ListedPage, Error>({
    queryKey: [...baseKey, prefix, deferredFilter],
    queryFn: async ({ pageParam, signal }) => {
      try {
        return await listObjects(client, target, {
          prefix: prefix + deferredFilter,
          continue: pageParam as string | undefined,
          signal,
        })
      } catch (err) {
        // An account without keys is an answer, not a failed request.
        if (objectsRefusal(err) === "KeysNotIssued") return { ...NOTHING_LISTED, refused: "KeysNotIssued" }
        throw err
      }
    },
    initialPageParam: undefined as string | undefined,
    getNextPageParam: (last) => last.continue || undefined,
    // While the filter changes inside one folder, keep that folder's rows on
    // screen: a loading placeholder would unmount the field being typed in.
    placeholderData: (previous, previousQuery) => (previousQuery?.queryKey[3] === prefix ? previous : undefined),
    retry: (count, err) => !(err instanceof K8sApiError && err.status < 500) && count < 2,
    staleTime: 0,
  })
  const refresh = useCallback(() => {
    void queryClient.invalidateQueries({ queryKey: baseKey })
  }, [queryClient, baseKey])

  const pages = list.data?.pages
  const writable = pages?.[0]?.writable ?? false
  const rows = useMemo<Row[]>(() => {
    const folders = new Map<string, Row>()
    const objects: Row[] = []
    for (const page of pages ?? []) {
      for (const f of page.folders) folders.set(f, { kind: "folder", key: f, name: baseName(f) })
      for (const o of page.objects) {
        objects.push({ kind: "object", key: o.key, name: baseName(o.key), size: o.size, lastModified: o.lastModified })
      }
    }
    return [...folders.values(), ...objects]
  }, [pages])

  const uploads = useObjectUploads(target, refresh)
  const canUpload = writable && mayUpload
  const canDelete = writable && mayDelete

  const prefixHref = (next: string) => {
    const out = new URLSearchParams(params)
    if (next) out.set("prefix", next)
    else out.delete("prefix")
    return `?${out.toString()}`
  }
  const openPrefix = (next: string) => {
    setFilter("")
    setParams((p) => {
      const out = new URLSearchParams(p)
      if (next) out.set("prefix", next)
      else out.delete("prefix")
      return out
    })
  }

  // An upload replaces an object of the same key without a word from the
  // storage, so the keys are looked up first and the user asked.
  const startUpload = async (files: File[]) => {
    if (files.length === 0) return
    setActionError(null)
    try {
      const existing: string[] = []
      for (const file of files) {
        if (await objectExists(client, target, prefix + file.name)) existing.push(file.name)
      }
      if (existing.length > 0) setReplacing({ files, existing })
      else uploads.add(prefix, files)
    } catch (err) {
      setActionError(err as Error)
    }
  }

  const download = async (row: Row) => {
    setActionError(null)
    try {
      // The link answers with Content-Disposition: attachment, so following
      // it saves the file and leaves the page where it is.
      followDownload((await downloadLink(client, target, row.key)).url)
    } catch (err) {
      setActionError(err as Error)
    }
  }

  const remove = async (row: Row) => {
    setActionError(null)
    setDeleteBusy(true)
    try {
      await deleteObject(client, target, row.key)
      refresh()
    } catch (err) {
      setActionError(err as Error)
    } finally {
      setDeleteBusy(false)
      setDeleting(null)
    }
  }

  const onDrop = (e: DragEvent) => {
    e.preventDefault()
    setDragOver(false)
    if (!canUpload) return
    // A dropped directory comes as an entry with no bytes to read; only
    // files are taken.
    void startUpload(Array.from(e.dataTransfer.files).filter((f) => f.size > 0 || f.type !== ""))
  }

  const trail = prefixTrail(prefix)
  const refused = pages?.[0]?.refused

  if (refused === "KeysNotIssued") {
    return (
      <Notice title={`No keys are issued for ${user}`}>
        The bucket is browsed with the keys of this user, and it has none yet. Generate them on the{" "}
        <Link to={credentialsHref} className="font-medium text-blue-600 hover:underline">Credentials tab</Link>, then come back here.
      </Notice>
    )
  }

  return (
    <>
      {actionError && (
        <p role="alert" className="rounded-md bg-red-50 p-3 text-sm text-red-700">{failureText(actionError)}</p>
      )}
      {uploads.uploads.length > 0 && (
        <UploadList uploads={uploads.uploads} active={uploads.active} onCancel={uploads.cancel} onClear={uploads.clear} />
      )}
      <Section
        title={
          <nav aria-label="Path" className="flex flex-wrap items-center gap-1 text-sm font-normal">
            {trail.length === 0 ? (
              <span className="font-semibold text-slate-900">All objects</span>
            ) : (
              <Link to={prefixHref("")} onClick={() => setFilter("")} className="text-blue-600 hover:underline">All objects</Link>
            )}
            {trail.map((step, i) => (
              <span key={step.prefix} className="inline-flex min-w-0 items-center gap-1">
                <ChevronRight className="size-3.5 text-slate-400" />
                {i === trail.length - 1 ? (
                  <span aria-current="page" className="break-all font-semibold text-slate-900">{step.name}</span>
                ) : (
                  <Link to={prefixHref(step.prefix)} onClick={() => setFilter("")} className="break-all text-blue-600 hover:underline">
                    {step.name}
                  </Link>
                )}
              </span>
            ))}
          </nav>
        }
        actions={
          <div className="flex items-center gap-2">
            <Button size="sm" variant="outline" onClick={refresh} aria-label="Refresh">
              <RefreshCw className={cn("size-3.5", list.isFetching && "animate-spin")} />
            </Button>
            {canUpload && (
              <>
                <Button size="sm" variant="outline" onClick={() => setNewFolder(true)}>
                  <FolderPlus className="size-3.5" /> New folder
                </Button>
                <Button size="sm" variant="primary" onClick={() => fileInput.current?.click()}>
                  <UploadIcon className="size-3.5" /> Upload
                </Button>
                <input
                  ref={fileInput}
                  type="file"
                  multiple
                  className="hidden"
                  aria-label="Upload files"
                  onChange={(e) => {
                    // Copy the list before clearing the input: clearing empties the live FileList.
                    const picked = Array.from(e.target.files ?? [])
                    e.target.value = ""
                    void startUpload(picked)
                  }}
                />
              </>
            )}
          </div>
        }
        bodyClassName="p-0"
      >
        {list.isPending ? (
          <div className="flex items-center gap-2 px-5 py-4 text-xs text-slate-500"><Spinner /> Loading…</div>
        ) : list.error ? (
          <div className="space-y-3 px-5 py-4">
            <p role="alert" className="text-sm text-red-600">{failureText(list.error)}</p>
            <Button size="sm" variant="outline" onClick={() => void list.refetch()}>Try again</Button>
          </div>
        ) : (
          <div
            onDragOver={(e) => {
              if (!canUpload) return
              e.preventDefault()
              setDragOver(true)
            }}
            onDragLeave={() => setDragOver(false)}
            onDrop={onDrop}
            className={cn(dragOver && "outline-2 outline-dashed -outline-offset-2 outline-blue-400")}
          >
            <div className="border-b border-slate-100 px-4 py-2">
              <input
                type="search"
                value={filter}
                onChange={(e) => setFilter(e.target.value)}
                placeholder="Filter by name prefix"
                aria-label="Filter by name prefix"
                className="h-8 w-full rounded-lg border border-slate-300 px-2 text-sm sm:max-w-xs"
              />
            </div>
            {rows.length === 0 ? (
              <div className="px-5 py-6 text-sm text-slate-500">
                {filter
                  ? "Nothing here starts with that."
                  : `${prefix ? "This folder is empty." : "This bucket is empty."}${canUpload ? " Upload a file, or drop files here." : ""}`}
              </div>
            ) : (
              <table className="w-full text-sm">
                <thead>
                  <tr className="border-b border-slate-200 bg-slate-50 text-left text-xs font-medium uppercase tracking-wider text-slate-500">
                    <th className="px-4 py-3">Name</th>
                    <th className="px-4 py-3">Size</th>
                    <th className="px-4 py-3">Modified</th>
                    <th className="px-4 py-3" />
                  </tr>
                </thead>
                <tbody className="divide-y divide-slate-100">
                  {rows.map((row) => (
                    <tr key={row.key} className="hover:bg-slate-50">
                      <td className="px-4 py-2.5">
                        {row.kind === "folder" ? (
                          <Link
                            to={prefixHref(row.key)}
                            onClick={() => setFilter("")}
                            className="inline-flex items-center gap-2 font-medium text-blue-600 hover:underline"
                          >
                            <Folder className="size-4 shrink-0 text-slate-400" />
                            <span className="break-all">{row.name}/</span>
                          </Link>
                        ) : (
                          <span className="inline-flex items-center gap-2 text-slate-800">
                            <File className="size-4 shrink-0 text-slate-400" />
                            <span className="break-all">{row.name}</span>
                          </span>
                        )}
                      </td>
                      <td className="whitespace-nowrap px-4 py-2.5 tabular-nums text-slate-600">
                        {row.size === undefined ? "—" : objectSize(row.size)}
                      </td>
                      <td className="whitespace-nowrap px-4 py-2.5 text-slate-600">
                        {row.lastModified ? formatTime(row.lastModified) : "—"}
                      </td>
                      <td className="px-4 py-2.5">
                        {row.kind === "object" && (
                          <div className="flex justify-end gap-1">
                            <Button size="sm" variant="ghost" aria-label={`Download ${row.name}`} onClick={() => void download(row)}>
                              <Download className="size-3.5" />
                            </Button>
                            {canDelete && (
                              <Button size="sm" variant="ghost" aria-label={`Delete ${row.name}`} onClick={() => setDeleting(row)}>
                                <Trash2 className="size-3.5 text-red-600" />
                              </Button>
                            )}
                          </div>
                        )}
                      </td>
                    </tr>
                  ))}
                </tbody>
              </table>
            )}
            {list.hasNextPage && (
              <div className="border-t border-slate-100 px-4 py-3">
                <Button size="sm" variant="outline" onClick={() => void list.fetchNextPage()} disabled={list.isFetchingNextPage}>
                  {list.isFetchingNextPage ? "Loading…" : "Load more"}
                </Button>
              </div>
            )}
          </div>
        )}
      </Section>
      <p className="text-xs text-slate-500">
        {!writable && !list.isPending && !list.error ? `${user} is a read-only user: it can list and download. ` : ""}
        Files travel between your browser and the storage directly, over links that expire in a few minutes.
      </p>

      {deleting && (
        <Confirm
          title="Delete this object?"
          confirmLabel="Delete"
          busy={deleteBusy}
          onCancel={() => setDeleting(null)}
          onConfirm={() => void remove(deleting)}
        >
          <span className="break-all font-mono text-slate-900">{deleting.key}</span>
          <span className="mt-2 block">It cannot be restored unless the bucket keeps versions.</span>
        </Confirm>
      )}
      {replacing && (
        <Confirm
          title={replacing.existing.length === 1 ? "Replace the existing object?" : "Replace the existing objects?"}
          confirmLabel="Replace"
          onCancel={() => setReplacing(null)}
          onConfirm={() => {
            uploads.add(prefix, replacing.files)
            setReplacing(null)
          }}
        >
          <span className="block">This folder already has objects with these names. Uploading overwrites them.</span>
          <span className="mt-2 block break-all font-mono text-slate-900">{replacing.existing.join(", ")}</span>
        </Confirm>
      )}
      {newFolder && (
        <NewFolderDialog
          onCancel={() => setNewFolder(false)}
          onCreate={(folder) => {
            setNewFolder(false)
            openPrefix(`${prefix}${folder}/`)
          }}
        />
      )}
    </>
  )
}

/** Follow a signed download link without leaving the page. */
function followDownload(url: string) {
  const a = document.createElement("a")
  a.href = url
  a.rel = "noopener"
  document.body.appendChild(a)
  a.click()
  a.remove()
}

/** What a failed request means to the reader. */
function failureText(error: Error): string {
  switch (objectsRefusal(error)) {
    case "KeysNotIssued":
      return "No keys are issued for this user. Generate them on the Credentials tab."
    case "ReadOnlyAccount":
      return "This user is read-only: it can list and download, not upload or delete."
    case "StorageRefused": {
      const code = storageRefusalCode(error)
      return code === "AccessDenied"
        ? "The storage denied access to this user's keys."
        : `The storage refused the request${code ? ` (${code})` : ""}.`
    }
  }
  if (error instanceof K8sApiError) {
    if (error.status === 403) return "Your role does not allow browsing the objects of this bucket."
    if (error.status === 404) return "This cluster does not serve the object browser yet."
    if (error.status === 503) return "The storage is not reachable right now."
  }
  return error.message
}

function Notice({ title, children }: { title: string; children: ReactNode }) {
  return (
    <div className="rounded-lg border border-slate-200 bg-white px-5 py-4 text-sm">
      <p className="font-medium text-slate-900">{title}</p>
      <p className="mt-1 text-slate-600">{children}</p>
    </div>
  )
}

function Confirm({
  title,
  confirmLabel,
  busy = false,
  onCancel,
  onConfirm,
  children,
}: {
  title: string
  confirmLabel: string
  busy?: boolean
  onCancel: () => void
  onConfirm: () => void
  children: ReactNode
}) {
  return (
    <DialogRoot open modal onOpenChange={(open) => { if (!open && !busy) onCancel() }}>
      <DialogPortal>
        <DialogBackdrop />
        <DialogPopup className="w-[min(32rem,calc(100vw-2rem))] space-y-4 p-5">
          <DialogTitle>{title}</DialogTitle>
          <DialogDescription>{children}</DialogDescription>
          <div className="flex justify-end gap-2">
            <Button size="sm" variant="outline" disabled={busy} onClick={onCancel}>Cancel</Button>
            <Button size="sm" variant="destructive" disabled={busy} onClick={onConfirm}>
              {busy && <Spinner />} {confirmLabel}
            </Button>
          </div>
        </DialogPopup>
      </DialogPortal>
    </DialogRoot>
  )
}

function NewFolderDialog({ onCancel, onCreate }: { onCancel: () => void; onCreate: (name: string) => void }) {
  const [value, setValue] = useState("")
  const [touched, setTouched] = useState(false)
  const problem = folderNameProblem(value)
  return (
    <DialogRoot open modal onOpenChange={(open) => { if (!open) onCancel() }}>
      <DialogPortal>
        <DialogBackdrop />
        <DialogPopup className="w-[min(28rem,calc(100vw-2rem))] p-5">
          <form
            className="space-y-4"
            onSubmit={(e) => {
              e.preventDefault()
              setTouched(true)
              if (!problem) onCreate(value.trim())
            }}
          >
            <DialogTitle>New folder</DialogTitle>
            <DialogDescription>
              A folder is a shared beginning of object names. It appears in the bucket once you upload something into it.
            </DialogDescription>
            <input
              autoFocus
              value={value}
              onChange={(e) => setValue(e.target.value)}
              aria-label="Folder name"
              aria-invalid={touched && !!problem}
              placeholder="Folder name"
              className="h-8 w-full rounded-lg border border-slate-300 px-2 text-sm"
            />
            {touched && problem && <p role="alert" className="text-xs text-red-600">{problem}</p>}
            <div className="flex justify-end gap-2">
              <Button type="button" size="sm" variant="outline" onClick={onCancel}>Cancel</Button>
              <Button type="submit" size="sm">Open folder</Button>
            </div>
          </form>
        </DialogPopup>
      </DialogPortal>
    </DialogRoot>
  )
}

function percent(u: Upload): number {
  return u.size > 0 ? Math.min(100, Math.round((u.loaded / u.size) * 100)) : 0
}

function uploadStatus(u: Upload): string {
  switch (u.state) {
    case "queued":
      return "Waiting"
    case "uploading":
      return `${percent(u)}% of ${objectSize(u.size)}`
    case "done":
      return `Uploaded, ${objectSize(u.size)}`
    case "cancelled":
      return "Cancelled"
    case "failed":
      return "Failed"
  }
}

function uploadFailure(u: Upload): string {
  switch (u.failure) {
    case "tooLarge":
      return "Larger than 5 GiB. Upload it with an S3 client, which sends large files in parts."
    case "refused":
      return u.error ? failureText(u.error) : "The upload was refused."
    case "rejected":
      return `The storage answered with status ${u.status}.`
    default:
      return "The storage did not answer. It may be unreachable from this browser, or it does not accept uploads from this site."
  }
}

function UploadList({
  uploads,
  active,
  onCancel,
  onClear,
}: {
  uploads: Upload[]
  active: boolean
  onCancel: (id: string) => void
  onClear: () => void
}) {
  return (
    <Section
      title="Uploads"
      actions={!active && <Button size="sm" variant="ghost" onClick={onClear}>Clear</Button>}
      bodyClassName="p-0"
    >
      <ul className="divide-y divide-slate-100">
        {uploads.map((u) => (
          <li key={u.id} className="space-y-1 px-5 py-2 text-sm">
            <div className="flex items-center justify-between gap-3">
              <span className="break-all text-slate-800">{u.key}</span>
              <span className="flex shrink-0 items-center gap-2 whitespace-nowrap text-xs text-slate-500">
                {uploadStatus(u)}
                {(u.state === "queued" || u.state === "uploading") && (
                  <button
                    type="button"
                    aria-label={`Cancel upload of ${baseName(u.key)}`}
                    onClick={() => onCancel(u.id)}
                    className="rounded p-0.5 text-slate-400 hover:bg-slate-100 hover:text-slate-700"
                  >
                    <X className="size-3.5" />
                  </button>
                )}
              </span>
            </div>
            {u.state === "uploading" && (
              <div
                role="progressbar"
                aria-valuemin={0}
                aria-valuemax={100}
                aria-valuenow={percent(u)}
                aria-label={baseName(u.key)}
                className="h-1 overflow-hidden rounded-full bg-slate-100"
              >
                <div className="h-full bg-blue-500 transition-[width]" style={{ width: `${percent(u)}%` }} />
              </div>
            )}
            {u.state === "failed" && <p role="alert" className="text-xs text-red-600">{uploadFailure(u)}</p>}
          </li>
        ))}
      </ul>
    </Section>
  )
}
