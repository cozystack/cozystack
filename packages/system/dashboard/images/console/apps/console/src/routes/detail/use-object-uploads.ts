import { useCallback, useEffect, useRef, useState } from "react"
import { useK8sClient } from "@cozystack/k8s-client"
import { MAX_UPLOAD_BYTES, uploadLink, type ObjectsTarget } from "./bucket-objects-api.ts"

export type UploadFailure =
  /** Larger than one PUT carries. */
  | "tooLarge"
  /** The API refused to sign the upload; `error` says why. */
  | "refused"
  /** The storage answered the PUT with an error status. */
  | "rejected"
  /** The PUT got no answer: the storage is unreachable from this browser or does not accept uploads from this site. */
  | "unreachable"

export interface Upload {
  id: string
  key: string
  size: number
  state: "queued" | "uploading" | "done" | "failed" | "cancelled"
  loaded: number
  failure?: UploadFailure
  /** The API error behind `refused`. */
  error?: Error
  /** The HTTP status behind `rejected`. */
  status?: number
}

/**
 * PUT a body to a signed link and report progress. Rejects with
 * `{status}` when the storage answers with an error and with
 * `{status: 0}` when it does not answer. No credentials go with the
 * request: the link itself is the grant.
 */
function putWithProgress(url: string, file: Blob, signal: AbortSignal, onProgress: (loaded: number) => void): Promise<void> {
  return new Promise<void>((resolve, reject) => {
    const xhr = new XMLHttpRequest()
    xhr.open("PUT", url)
    xhr.withCredentials = false
    if (file.type) xhr.setRequestHeader("Content-Type", file.type)
    xhr.upload.onprogress = (e) => onProgress(e.loaded)
    xhr.onload = () => (xhr.status >= 200 && xhr.status < 300 ? resolve() : reject({ status: xhr.status }))
    xhr.onerror = () => reject({ status: 0 })
    xhr.onabort = () => reject(new DOMException("Aborted", "AbortError"))
    signal.addEventListener("abort", () => xhr.abort(), { once: true })
    xhr.send(file)
  })
}

/**
 * The uploads of one bucket tab: files go up one at a time, each over a
 * link signed right before its PUT, so a long queue never outlives a link.
 * `onUploaded` fires after each object lands. The queue belongs to one
 * account: mount the tab's body with a key per account.
 */
export function useObjectUploads(target: ObjectsTarget | undefined, onUploaded: () => void) {
  const client = useK8sClient()
  const [uploads, setUploads] = useState<Upload[]>([])
  const queue = useRef<{ id: string; key: string; file: File }[]>([])
  const running = useRef(false)
  const aborts = useRef(new Map<string, AbortController>())
  const seq = useRef(0)
  const onUploadedRef = useRef(onUploaded)
  useEffect(() => {
    onUploadedRef.current = onUploaded
  }, [onUploaded])

  const patch = useCallback((id: string, change: Partial<Upload>) => {
    setUploads((list) => list.map((u) => (u.id === id ? { ...u, ...change } : u)))
  }, [])

  const drain = useCallback(async () => {
    if (running.current || !target) return
    running.current = true
    try {
      for (let next = queue.current.shift(); next; next = queue.current.shift()) {
        const { id, key, file } = next
        const abort = aborts.current.get(id)
        if (!abort || abort.signal.aborted) continue
        patch(id, { state: "uploading" })
        try {
          let link
          try {
            link = await uploadLink(client, target, key, abort.signal)
          } catch (error) {
            if (abort.signal.aborted) throw new DOMException("Aborted", "AbortError")
            patch(id, { state: "failed", failure: "refused", error: error as Error })
            continue
          }
          await putWithProgress(link.url, file, abort.signal, (loaded) => patch(id, { loaded }))
          patch(id, { state: "done", loaded: file.size })
          onUploadedRef.current()
        } catch (error) {
          if (error instanceof DOMException && error.name === "AbortError") {
            patch(id, { state: "cancelled" })
          } else {
            const status = (error as { status?: number }).status ?? 0
            patch(id, { state: "failed", failure: status === 0 ? "unreachable" : "rejected", status })
          }
        } finally {
          aborts.current.delete(id)
        }
      }
    } finally {
      running.current = false
    }
  }, [client, target, patch])

  /** Queue files under a folder prefix. */
  const add = useCallback(
    (prefix: string, files: File[]) => {
      const added: Upload[] = []
      for (const file of files) {
        const id = `u${++seq.current}`
        const key = prefix + file.name
        if (file.size > MAX_UPLOAD_BYTES) {
          added.push({ id, key, size: file.size, state: "failed", loaded: 0, failure: "tooLarge" })
          continue
        }
        aborts.current.set(id, new AbortController())
        queue.current.push({ id, key, file })
        added.push({ id, key, size: file.size, state: "queued", loaded: 0 })
      }
      setUploads((list) => [...list, ...added])
      void drain()
    },
    [drain],
  )

  const cancel = useCallback(
    (id: string) => {
      aborts.current.get(id)?.abort()
      // A queued file never reaches the loop's catch: mark it here.
      if (queue.current.some((q) => q.id === id)) {
        queue.current = queue.current.filter((q) => q.id !== id)
        aborts.current.delete(id)
        patch(id, { state: "cancelled" })
      }
    },
    [patch],
  )

  /** Drop the finished rows; the ones still going stay. */
  const clear = useCallback(() => {
    setUploads((list) => list.filter((u) => u.state === "queued" || u.state === "uploading"))
  }, [])

  // Leaving the tab stops what is still going up.
  useEffect(() => {
    const controllers = aborts.current
    return () => {
      queue.current = []
      for (const c of controllers.values()) c.abort()
    }
  }, [])

  const active = uploads.some((u) => u.state === "queued" || u.state === "uploading")
  return { uploads, add, cancel, clear, active }
}
