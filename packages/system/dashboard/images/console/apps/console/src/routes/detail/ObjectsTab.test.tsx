import { afterEach, describe, expect, it, vi } from "vitest"
import { fireEvent, screen, waitFor, within } from "@testing-library/react"
import { K8sApiError, K8sClient } from "@cozystack/k8s-client"
import type { ApplicationInstance } from "@cozystack/types"
import { renderWithK8sProvider } from "../../test-utils/render.tsx"
import { ObjectsTab } from "./ObjectsTab.tsx"
import { folderNameProblem, objectSize, objectsRefusal, prefixTrail, storageRefusalCode } from "./bucket-objects-api.ts"
import type { Credential } from "./use-app-credentials.ts"

const namespace = "tenant-test"
const instance: ApplicationInstance = {
  apiVersion: "apps.cozystack.io/v1alpha1", kind: "Bucket",
  metadata: { name: "media", namespace },
  spec: { users: { auditor: { readonly: true }, app: {} } },
}

function account(user: string): Credential {
  return {
    apiVersion: "core.cozystack.io/v1alpha1", kind: "Credential",
    metadata: { name: `media.${user}`, namespace },
    spec: { application: { apiGroup: "apps.cozystack.io", kind: "Bucket", name: "media" }, user },
  }
}

interface Call { method: string; path: string; query: URLSearchParams; body?: string }

function refusal(reason: string, message = reason) {
  return { status: 409, body: { kind: "Status", message, details: { causes: [{ reason, message }] } } }
}

/**
 * A client whose raw() answers the objects subresource from `answer`, and
 * whose access reviews say what `allowed` says.
 */
function makeClient(
  answer: (call: Call) => { status?: number; body: unknown },
  allowed: (verb: string) => boolean = () => true,
) {
  const client = new K8sClient()
  const calls: Call[] = []
  vi.spyOn(client, "raw").mockImplementation(async (path, init) => {
    const url = new URL(path, "http://console.test")
    const call: Call = { method: init?.method ?? "GET", path: url.pathname, query: url.searchParams, body: init?.body as string | undefined }
    calls.push(call)
    const { status = 200, body } = answer(call)
    return new Response(JSON.stringify(body), { status })
  })
  vi.spyOn(client, "create").mockImplementation(async (_group, _version, _plural, body) => {
    const attrs = (body as { spec: { resourceAttributes: { verb: string; subresource: string; resource: string } } }).spec.resourceAttributes
    expect([attrs.resource, attrs.subresource]).toEqual(["credentials", "objects"])
    return { ...(body as object), status: { allowed: allowed(attrs.verb) } } as never
  })
  return { client, calls }
}

const page = (over: Partial<{ folders: string[]; objects: object[]; writable: boolean; continue: string }> = {}) => ({
  body: { kind: "BucketObjectList", prefix: "", folders: [], objects: [], writable: true, ...over },
})

const rootPage = page({
  folders: ["photos/"],
  objects: [{ key: "readme.txt", size: 1536, lastModified: "2026-12-01T10:00:00Z" }],
})

function show(client: K8sClient, credentials: Credential[] = [account("app"), account("auditor")], initialRoute = "/") {
  return renderWithK8sProvider(
    <ObjectsTab namespace={namespace} instance={instance} credentials={credentials} isLoading={false} error={null}
      credentialsHref="/console/buckets/media/credentials" />,
    { client, initialRoute },
  )
}

afterEach(() => {
  vi.restoreAllMocks()
  vi.unstubAllGlobals()
})

describe("ObjectsTab", () => {
  it("lists the folders and objects as the account that can write", async () => {
    // The read-only account sorts first by name; the default must still be the one that can upload.
    const { client, calls } = makeClient(() => rootPage)
    show(client, [account("auditor"), account("app")])

    expect(await screen.findByText("photos/")).toBeTruthy()
    expect(screen.getByText("readme.txt")).toBeTruthy()
    expect(screen.getByText("1.5 KiB")).toBeTruthy()
    expect(calls[0].path).toBe(`/apis/core.cozystack.io/v1alpha1/namespaces/${namespace}/credentials/media.app/objects`)
    expect(calls[0].query.get("prefix")).toBe("")
    expect((screen.getByLabelText("Browse as") as HTMLSelectElement).value).toBe("app")
    expect(await screen.findByRole("button", { name: /Upload/ })).toBeTruthy()
  })

  it("signs as the account picked in the selector", async () => {
    const { client, calls } = makeClient((call) => (call.path.endsWith("media.auditor/objects") ? page({ writable: false }) : rootPage))
    show(client)
    await screen.findByText("readme.txt")

    fireEvent.change(screen.getByLabelText("Browse as"), { target: { value: "auditor" } })

    expect(await screen.findByText(/auditor is a read-only user/)).toBeTruthy()
    expect(calls.at(-1)?.path).toContain("/credentials/media.auditor/objects")
    expect(screen.queryByRole("button", { name: /Upload/ })).toBeNull()
  })

  it("opens a folder by its prefix and filters inside it", async () => {
    const { client, calls } = makeClient((call) =>
      call.query.get("prefix")?.startsWith("photos/")
        ? page({ objects: [{ key: "photos/cat.jpg", size: 10, lastModified: "2026-12-01T10:00:00Z" }] })
        : rootPage,
    )
    show(client)

    fireEvent.click(await screen.findByText("photos/"))
    expect(await screen.findByText("cat.jpg")).toBeTruthy()
    expect(within(screen.getByRole("navigation", { name: "Path" })).getByText("photos")).toBeTruthy()

    fireEvent.change(screen.getByLabelText("Filter by name prefix"), { target: { value: "ca" } })
    await waitFor(() => expect(calls.at(-1)?.query.get("prefix")).toBe("photos/ca"))
    // The field stays mounted while the filtered page loads.
    expect((screen.getByLabelText("Filter by name prefix") as HTMLInputElement).value).toBe("ca")
  })

  it("loads the next page with the token of the last one", async () => {
    const { client, calls } = makeClient((call) =>
      call.query.get("continue") === "t1"
        ? page({ objects: [{ key: "b.txt", size: 1, lastModified: "2026-12-01T10:00:00Z" }] })
        : page({ objects: [{ key: "a.txt", size: 1, lastModified: "2026-12-01T10:00:00Z" }], continue: "t1" }),
    )
    show(client)

    fireEvent.click(await screen.findByRole("button", { name: "Load more" }))

    expect(await screen.findByText("b.txt")).toBeTruthy()
    expect(screen.getByText("a.txt")).toBeTruthy()
    expect(calls.at(-1)?.query.get("continue")).toBe("t1")
    expect(screen.queryByRole("button", { name: "Load more" })).toBeNull()
  })

  it("says so when the bucket has no users", () => {
    const { client, calls } = makeClient(() => rootPage)
    show(client, [])

    expect(screen.getByText("This bucket has no users yet")).toBeTruthy()
    expect(calls).toHaveLength(0)
  })

  it("points at the Credentials tab when the account has no keys", async () => {
    const { client } = makeClient(() => refusal("KeysNotIssued"))
    show(client, [account("app")])

    expect(await screen.findByText("No keys are issued for app")).toBeTruthy()
    expect(screen.getByRole("link", { name: "Credentials tab" }).getAttribute("href")).toBe("/console/buckets/media/credentials")
  })

  it("hides upload and delete from a role that may only read", async () => {
    const { client } = makeClient(() => rootPage, (verb) => verb === "get")
    show(client, [account("app")])

    expect(await screen.findByRole("button", { name: "Download readme.txt" })).toBeTruthy()
    // The reviews have answered by the time the row is on screen; give them a turn anyway.
    await waitFor(() => expect(client.create).toHaveBeenCalledTimes(2))
    expect(screen.queryByRole("button", { name: /Upload/ })).toBeNull()
    expect(screen.queryByRole("button", { name: "Delete readme.txt" })).toBeNull()
  })

  it("explains a refused listing and a storage outage", async () => {
    let answer: { status?: number; body: unknown } = { status: 403, body: { kind: "Status", message: "forbidden" } }
    const { client } = makeClient(() => answer)
    show(client, [account("app")])
    expect(await screen.findByText("Your role does not allow browsing the objects of this bucket.")).toBeTruthy()

    answer = refusal("StorageRefused", "the storage refused the request: AccessDenied")
    fireEvent.click(screen.getByRole("button", { name: "Try again" }))
    expect(await screen.findByText("The storage denied access to this user's keys.")).toBeTruthy()

    answer = rootPage
    fireEvent.click(screen.getByRole("button", { name: "Try again" }))
    expect(await screen.findByText("readme.txt")).toBeTruthy()
  })

  it("downloads over a signed link", async () => {
    const { client, calls } = makeClient((call) =>
      call.query.has("key")
        ? { body: { kind: "BucketObjectURL", key: "readme.txt", method: "GET", url: "https://s3.test/media/readme.txt?sig=1", expiresAt: "" } }
        : rootPage,
    )
    const followed: string[] = []
    vi.spyOn(HTMLAnchorElement.prototype, "click").mockImplementation(function (this: HTMLAnchorElement) {
      followed.push(this.href)
    })
    show(client, [account("app")])

    fireEvent.click(await screen.findByRole("button", { name: "Download readme.txt" }))

    await waitFor(() => expect(followed).toEqual(["https://s3.test/media/readme.txt?sig=1"]))
    expect(calls.at(-1)?.query.get("key")).toBe("readme.txt")
  })

  it("deletes only after a confirmation", async () => {
    const { client, calls } = makeClient((call) => (call.method === "DELETE" ? { body: { kind: "Status", status: "Success" } } : rootPage))
    show(client, [account("app")])

    fireEvent.click(await screen.findByRole("button", { name: "Delete readme.txt" }))
    expect(calls.some((c) => c.method === "DELETE")).toBe(false)
    fireEvent.click(await screen.findByRole("button", { name: "Delete" }))

    await waitFor(() => expect(calls.some((c) => c.method === "DELETE" && c.query.get("key") === "readme.txt")).toBe(true))
    await waitFor(() => expect(screen.queryByText("Delete this object?")).toBeNull())
  })

  it("uploads through a link signed for the key, asking before it replaces", async () => {
    const puts: { url: string; body: unknown }[] = []
    class FakeXHR {
      upload: { onprogress?: (e: { loaded: number }) => void } = {}
      status = 200
      withCredentials = true
      onload?: () => void
      onerror?: () => void
      onabort?: () => void
      private url = ""
      open(_method: string, url: string) { this.url = url }
      setRequestHeader() {}
      abort() {}
      send(body: unknown) {
        puts.push({ url: this.url, body })
        expect(this.withCredentials).toBe(false)
        queueMicrotask(() => this.onload?.())
      }
    }
    vi.stubGlobal("XMLHttpRequest", FakeXHR)
    const { client, calls } = makeClient((call) => {
      if (call.method === "POST") {
        const key = (JSON.parse(call.body ?? "{}") as { key: string }).key
        return { status: 201, body: { kind: "BucketObjectURL", key, method: "PUT", url: `https://s3.test/media/${key}?sig=2`, expiresAt: "" } }
      }
      return rootPage
    })
    show(client, [account("app")])
    const input = await screen.findByLabelText("Upload files")

    const fresh = new File(["hello"], "new.txt", { type: "text/plain" })
    fireEvent.change(input, { target: { files: [fresh] } })
    await waitFor(() => expect(puts).toHaveLength(1))
    expect(puts[0]).toEqual({ url: "https://s3.test/media/new.txt?sig=2", body: fresh })
    expect(await screen.findByText(/Uploaded, 5 B/)).toBeTruthy()

    // readme.txt is already in the listing the existence check gets.
    const clash = new File(["again"], "readme.txt", { type: "text/plain" })
    fireEvent.change(input, { target: { files: [clash] } })
    expect(await screen.findByText("Replace the existing object?")).toBeTruthy()
    expect(puts).toHaveLength(1)
    fireEvent.click(screen.getByRole("button", { name: "Replace" }))
    await waitFor(() => expect(puts).toHaveLength(2))
    expect(calls.filter((c) => c.method === "POST")).toHaveLength(2)
  })

  it("opens a new folder as a prefix without writing anything", async () => {
    const { client, calls } = makeClient((call) => (call.query.get("prefix") === "docs/" ? page() : rootPage))
    show(client, [account("app")])

    fireEvent.click(await screen.findByRole("button", { name: /New folder/ }))
    const name = await screen.findByLabelText("Folder name")
    fireEvent.change(name, { target: { value: "a/b" } })
    fireEvent.click(screen.getByRole("button", { name: "Open folder" }))
    expect(await screen.findByText("A folder name cannot contain a slash.")).toBeTruthy()

    fireEvent.change(name, { target: { value: "docs" } })
    fireEvent.click(screen.getByRole("button", { name: "Open folder" }))

    expect(await screen.findByText(/This folder is empty\. Upload a file/)).toBeTruthy()
    expect(calls.every((c) => c.method === "GET")).toBe(true)
  })
})

describe("bucket objects helpers", () => {
  it("reads the refusal reason only from a 409 it knows", () => {
    const { status, body } = refusal("StorageRefused", "the storage refused the request: NoSuchBucket")
    expect(objectsRefusal(new K8sApiError(status, body))).toBe("StorageRefused")
    expect(storageRefusalCode(new K8sApiError(status, body))).toBe("NoSuchBucket")
    expect(objectsRefusal(new K8sApiError(409, { details: { causes: [{ reason: "Other" }] } }))).toBeUndefined()
    expect(objectsRefusal(new K8sApiError(500, body))).toBeUndefined()
    expect(objectsRefusal(new Error("x"))).toBeUndefined()
  })

  it("walks a prefix, formats sizes and checks folder names", () => {
    expect(prefixTrail("a/b/")).toEqual([{ name: "a", prefix: "a/" }, { name: "b", prefix: "a/b/" }])
    expect(prefixTrail("")).toEqual([])
    expect([objectSize(0), objectSize(1023), objectSize(1024), objectSize(5 * 1024 ** 3)]).toEqual(["0 B", "1023 B", "1.0 KiB", "5.0 GiB"])
    expect(folderNameProblem(" ")).toBeTruthy()
    expect(folderNameProblem("..")).toBeTruthy()
    expect(folderNameProblem("docs")).toBeUndefined()
  })
})
