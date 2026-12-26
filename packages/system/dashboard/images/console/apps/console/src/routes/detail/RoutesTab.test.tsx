import { describe, it, expect, vi, afterEach } from "vitest"
import { render, screen, cleanup, waitFor } from "@testing-library/react"
import { focusManager, QueryClient } from "@tanstack/react-query"
import userEvent from "@testing-library/user-event"
import { K8sApiError, K8sClient, K8sProvider, type K8sResource } from "@cozystack/k8s-client"
import { TenantContext } from "../../lib/tenant-context.tsx"
import { renderWithK8sProvider } from "../../test-utils/render.tsx"
import { RoutesTab } from "./RoutesTab.tsx"
import type { ApplicationDefinition, ApplicationInstance } from "@cozystack/types"

const ad: ApplicationDefinition = {
  apiVersion: "cozystack.io/v1alpha1",
  kind: "ApplicationDefinition",
  metadata: { name: "bucket" },
  spec: {
    application: { kind: "Bucket", plural: "buckets", singular: "bucket", openAPISchema: "{}" },
  },
}

const instance: ApplicationInstance = {
  apiVersion: "apps.cozystack.io/v1alpha1",
  kind: "Bucket",
  metadata: { name: "demo", namespace: "tenant-demo" },
}

const gatewayRef = {
  group: "gateway.networking.k8s.io",
  kind: "Gateway",
  name: "cozystack",
  namespace: "tenant-root",
}

const tenants = {
  tenants: [
    {
      apiVersion: "core.cozystack.io/v1alpha1",
      kind: "TenantNamespace" as const,
      metadata: { name: "tenant-demo", labels: { "namespace.cozystack.io/host": "demo.example.org" } },
    },
  ],
  selectedTenant: "demo",
  selectTenant: () => {},
  tenantNamespace: "tenant-demo",
  isLoading: false,
  error: null,
}

function renderTab(lists: Record<string, unknown[]>, allowed: string[] = []) {
  const client = new K8sClient()
  const list = vi.spyOn(client, "list").mockImplementation(async (_group, _version, plural) => ({
    apiVersion: "v1",
    kind: "List",
    metadata: {},
    items: (lists[plural] ?? []) as never[],
  }))
  vi.spyOn(client, "watch").mockReturnValue(() => {})
  const attach = vi.fn(async (body: K8sResource) => body)
  vi.spyOn(client, "create").mockImplementation((async (_g: string, _v: string, plural: string, body: K8sResource) => {
    if (plural !== "selfsubjectaccessreviews") return attach(body)
    const { verb } = (body.spec as { resourceAttributes: { verb: string } }).resourceAttributes
    return { ...body, status: { allowed: allowed.includes(verb) } }
  }) as K8sClient["create"])
  const remove = vi.spyOn(client, "delete").mockResolvedValue({})
  renderWithK8sProvider(
    <TenantContext.Provider value={tenants}>
      <RoutesTab ad={ad} instance={instance} />
    </TenantContext.Provider>,
    { client },
  )
  return { list, attach, remove }
}

function service(name: string, labels: Record<string, string> = {}, extra: object = {}) {
  return { metadata: { name, labels: { "internal.cozystack.io/tenantresource": "true", ...labels }, ...extra } }
}

function route(name: string, spec: object, status?: object) {
  return { metadata: { name, namespace: "tenant-demo" }, spec, status }
}

function acceptedBy(...refs: object[]) {
  return { parents: refs.map((parentRef) => ({ parentRef, conditions: [{ type: "Accepted", status: "True" }] })) }
}

const ok = [
  { type: "Accepted", status: "True" },
  { type: "Programmed", status: "True" },
]

function listenerSet(name: string, listeners: Record<string, object[]>, conditions: object[] = ok) {
  return {
    metadata: { name, namespace: "tenant-demo", generation: 2 },
    spec: { listeners: Object.keys(listeners).map((l) => ({ name: l, port: 443 })) },
    status: {
      conditions,
      listeners: Object.entries(listeners).map(([l, c]) => ({ name: l, conditions: c })),
    },
  }
}

afterEach(() => {
  cleanup()
  vi.restoreAllMocks()
})

describe("RoutesTab routes", () => {
  it("links the hostname of an HTTPRoute and names the Gateway that accepted it", async () => {
    renderTab({
      httproutes: [
        route(
          "bucket-demo-ui",
          { hostnames: ["bucket-demo.example.org"], parentRefs: [gatewayRef] },
          { parents: [{ parentRef: gatewayRef, conditions: [{ type: "Accepted", status: "True" }] }] },
        ),
      ],
    })

    expect(await screen.findByRole("link", { name: "bucket-demo.example.org" })).toHaveAttribute(
      "href",
      "https://bucket-demo.example.org",
    )
    expect(screen.getByText("HTTPRoute")).toBeInTheDocument()
    expect(screen.getByText("Gateway tenant-root/cozystack")).toBeInTheDocument()
    expect(screen.getByText("Accepted")).toBeInTheDocument()
  })

  it("does not link a wildcard or a hostname that is not served over HTTP", async () => {
    renderTab({
      httproutes: [route("wild", { hostnames: ["*.example.org"], parentRefs: [gatewayRef] }, acceptedBy(gatewayRef))],
      tlsroutes: [route("db", { hostnames: ["db.example.org"], parentRefs: [gatewayRef] }, acceptedBy(gatewayRef))],
    })

    expect(await screen.findByText("*.example.org")).toBeInTheDocument()
    expect(screen.getByText("db.example.org")).toBeInTheDocument()
    expect(screen.getAllByText("Accepted")).toHaveLength(2)
    expect(screen.queryByRole("link")).not.toBeInTheDocument()
  })

  it("reports each parent by its own status, with the reason of a refusal", async () => {
    const first = { kind: "ListenerSet", name: "demo", sectionName: "port-5432" }
    const second = { kind: "ListenerSet", name: "demo", sectionName: "port-5433" }
    renderTab({
      listenersets: [listenerSet("demo", { "port-5432": ok, "port-5433": ok })],
      tcproutes: [
        route(
          "demo",
          { parentRefs: [first, second, { ...first, name: "unreported" }] },
          {
            parents: [
              {
                parentRef: { ...second, namespace: "tenant-demo" },
                conditions: [
                  { type: "Accepted", status: "False", reason: "NotAllowedByListeners", message: "refused here" },
                ],
              },
              { parentRef: first, conditions: [{ type: "Accepted", status: "True" }] },
            ],
          },
        ),
      ],
    })

    expect((await screen.findByText("Serving")).parentElement).toHaveTextContent("ListenerSet demo (port-5432)")
    const refused = screen.getByText("ListenerSet demo (port-5433)").parentElement
    expect(refused).toHaveTextContent("Not accepted: NotAllowedByListeners")
    expect(refused).toHaveTextContent("refused here")
    expect(screen.getByText("ListenerSet unreported (port-5432)").parentElement).toHaveTextContent("Pending")
  })

  it("shows a refusal by one controller when another accepted the same parent", async () => {
    renderTab({
      httproutes: [
        route(
          "bucket-demo-ui",
          { hostnames: ["bucket-demo.example.org"], parentRefs: [gatewayRef] },
          {
            parents: [
              { parentRef: gatewayRef, conditions: [{ type: "Accepted", status: "True" }] },
              { parentRef: gatewayRef, conditions: [{ type: "Accepted", status: "False", reason: "HostnameConflict" }] },
            ],
          },
        ),
      ],
    })

    expect(await screen.findByText("Not accepted: HostnameConflict")).toBeInTheDocument()
    expect(screen.queryByText("Accepted")).not.toBeInTheDocument()
    expect(screen.getByText("bucket-demo.example.org")).toBeInTheDocument()
    expect(screen.queryByRole("link")).not.toBeInTheDocument()
  })

  it("asks only for the objects of this application in its namespace", async () => {
    const { list } = renderTab({})

    expect(await screen.findByText("No routes.")).toBeInTheDocument()
    expect(list.mock.calls.map((call) => call[2]).sort()).toEqual([
      "endpointattachments",
      "httproutes",
      "services",
      "tcproutes",
      "tlsroutes",
    ])
    for (const [, , , namespace, options] of list.mock.calls) {
      expect(namespace).toBe("tenant-demo")
      expect(options?.labelSelector).toBe(
        "apps.cozystack.io/application.kind=Bucket,apps.cozystack.io/application.name=demo",
      )
    }
  })
})

describe("RoutesTab routes on a ListenerSet", () => {
  const parent = { group: "gateway.networking.k8s.io", kind: "ListenerSet", name: "demo", sectionName: "https" }
  const demo = route("demo", { hostnames: ["demo.example.org"], parentRefs: [parent] }, acceptedBy(parent))

  it("links the hostname once the ListenerSet and the listener serve it", async () => {
    renderTab({ httproutes: [demo], listenersets: [listenerSet("demo", { https: ok })] })

    expect(await screen.findByText("Serving")).toBeInTheDocument()
    expect(screen.getByRole("link", { name: "demo.example.org" })).toBeInTheDocument()
  })

  it("claims no more than the route's own status for a ListenerSet of another namespace", async () => {
    const foreign = { ...parent, namespace: "tenant-root" }
    renderTab({
      httproutes: [route("demo", { hostnames: ["demo.example.org"], parentRefs: [foreign] }, acceptedBy(foreign))],
    })

    expect(await screen.findByText("Accepted")).toBeInTheDocument()
    expect(screen.queryByText("Serving")).not.toBeInTheDocument()
  })

  it("agrees with the attachment when the port of an accepted route conflicts", async () => {
    const section = { ...parent, sectionName: "port-5432" }
    renderTab({
      tcproutes: [route("demo", { parentRefs: [section] }, acceptedBy(section))],
      listenersets: [
        listenerSet(
          "demo",
          {
            "port-5432": [
              { type: "Accepted", status: "False", reason: "ProtocolConflict", message: "Listener has a conflict" },
            ],
          },
          [{ type: "Accepted", status: "False", reason: "ListenersNotValid", message: "No valid listeners" }],
        ),
      ],
      endpointattachments: [
        route("demo", {}, { conditions: [{ type: "Provisioned", status: "False", reason: "ListenerNotAccepted" }] }),
      ],
    })

    expect(await screen.findByText("Not accepted: ProtocolConflict")).toBeInTheDocument()
    expect(screen.getByText("Listener has a conflict")).toBeInTheDocument()
    expect(screen.getByText("ListenerNotAccepted")).toBeInTheDocument()
    expect(screen.queryByText("Accepted")).not.toBeInTheDocument()
    expect(screen.queryByText("Serving")).not.toBeInTheDocument()
  })

  it.each([
    [
      "the ListenerSet is not programmed",
      listenerSet("demo", { https: ok }, [ok[0], { type: "Programmed", status: "False", reason: "Invalid" }]),
      "Not accepted: Invalid",
    ],
    [
      "its own listener conflicts while another one works",
      listenerSet("demo", { http: ok, https: [...ok, { type: "Conflicted", status: "True", reason: "HostnameConflict" }] }),
      "Not accepted: HostnameConflict",
    ],
    [
      "the verdict is about an earlier spec",
      listenerSet("demo", { https: ok }, ok.map((c) => ({ ...c, observedGeneration: 1 }))),
      "Pending",
    ],
    ["the ListenerSet is missing", listenerSet("other", { https: ok }), "Pending"],
  ])("shows plain text for the hostname when %s", async (_case, parentSet, badge) => {
    renderTab({ httproutes: [demo], listenersets: [parentSet] })

    expect(await screen.findByText("ListenerSet demo (https)")).toBeInTheDocument()
    expect(await screen.findByText(badge)).toBeInTheDocument()
    expect(screen.getByText("demo.example.org")).toBeInTheDocument()
    expect(screen.queryByRole("link")).not.toBeInTheDocument()
  })
})

describe("RoutesTab lists that do not load at once", () => {
  // As served for Postgres "pg" by a live cluster.
  const ref = {
    group: "gateway.networking.k8s.io",
    kind: "ListenerSet",
    name: "pg-san-f8tkn",
    sectionName: "port-5432",
  }
  const at = (type: string) => ({ type, status: "True", reason: type, observedGeneration: 1 })
  const lists = {
    tlsroutes: [
      {
        metadata: { name: "pg-san-djmsz", namespace: "tenant-demo", generation: 1 },
        spec: { hostnames: ["postgres-pg.example.org"], parentRefs: [ref] },
        status: {
          parents: [
            {
              controllerName: "io.cilium/gateway-controller",
              parentRef: ref,
              conditions: [at("Accepted"), at("ResolvedRefs")],
            },
          ],
        },
      },
    ],
    listenersets: [
      {
        metadata: { name: "pg-san-f8tkn", namespace: "tenant-demo", generation: 1 },
        spec: { listeners: [{ name: "port-5432", port: 5432, protocol: "TLS" }] },
        status: {
          conditions: [at("Accepted"), at("Programmed")],
          listeners: [
            { name: "port-5432", conditions: [at("ResolvedRefs"), at("Accepted"), at("Programmed")] },
          ],
        },
      },
    ],
    endpointattachments: [
      { metadata: { name: "pg-san" }, spec: { endpoint: { serviceName: "postgres-pg-rw" } } },
    ],
  }

  // Each kind fails once. Without a queryClient it runs on the retry policy of the app.
  function renderFailing(failures: Record<string, K8sApiError>, queryClient?: QueryClient) {
    const client = new K8sClient()
    vi.spyOn(client, "list").mockImplementation(async (_group, _version, plural) => {
      const failure = failures[plural]
      delete failures[plural]
      if (failure) throw failure
      const items = (lists[plural as keyof typeof lists] ?? []) as never[]
      return { apiVersion: "v1", kind: "List", metadata: {}, items }
    })
    vi.spyOn(client, "watch").mockReturnValue(() => {})
    vi.spyOn(client, "create").mockResolvedValue({ status: { allowed: false } } as never)
    render(
      <K8sProvider client={client} queryClient={queryClient}>
        <TenantContext.Provider value={tenants}>
          <RoutesTab ad={ad} instance={instance} />
        </TenantContext.Provider>
      </K8sProvider>,
    )
  }

  afterEach(() => focusManager.setFocused(undefined))

  it("says so while a retry waits for the hidden tab, and recovers when it is shown", async () => {
    // An API server answers 429 to the first list of a kind after it starts.
    const busy = new K8sApiError(429, { message: "storage is (re)initializing" })
    focusManager.setFocused(false)
    renderFailing({ endpointattachments: busy, listenersets: busy })

    const parent = (await screen.findByText("ListenerSet pg-san-f8tkn (port-5432)")).parentElement
    await new Promise((resolve) => setTimeout(resolve, 1200))
    expect(parent).toHaveTextContent("Loading…")
    const section = screen.getByRole("heading", { name: "Endpoint attachments" }).closest("section")
    expect(section).toHaveTextContent("Loading…")

    focusManager.setFocused(true)
    expect(await screen.findByText("Serving")).toBeInTheDocument()
    expect(await screen.findByText("pg-san")).toBeInTheDocument()
    expect(screen.queryByText("Loading…")).not.toBeInTheDocument()
  })

  it("shows why a list failed next to what did load", async () => {
    renderFailing(
      {
        endpointattachments: new K8sApiError(500, { message: "attachments are down" }),
        httproutes: new K8sApiError(403, { message: "httproutes is forbidden" }),
        tcproutes: new K8sApiError(404, { message: "the server could not find the requested resource" }),
      },
      new QueryClient({ defaultOptions: { queries: { retry: false } } }),
    )

    expect(await screen.findByText("Serving")).toBeInTheDocument()
    await waitFor(() =>
      expect(screen.getAllByRole("alert").map((e) => e.textContent)).toEqual([
        "httproutes is forbidden",
        "attachments are down",
      ]),
    )
  })
})

describe("RoutesTab endpoint attachments", () => {
  it("shows the URL of a gateway attachment and the addresses of a load balancer one", async () => {
    renderTab({
      endpointattachments: [
        route(
          "public",
          { endpoint: { serviceName: "postgres-demo-rw" } },
          { url: "tls://db.example.org:5432", conditions: [{ type: "Provisioned", status: "True" }] },
        ),
        route(
          "dedicated",
          { endpoint: { serviceName: "postgres-demo-ro" } },
          {
            addresses: ["192.0.2.50"],
            conditions: [{ type: "Provisioned", status: "False", reason: "ClaimPending", message: "no address yet" }],
          },
        ),
      ],
    })

    expect(await screen.findByText("tls://db.example.org:5432")).toBeInTheDocument()
    expect(screen.queryByRole("link")).not.toBeInTheDocument()
    expect(screen.getByText("→ Service postgres-demo-rw")).toBeInTheDocument()
    expect(screen.getByText("Provisioned")).toBeInTheDocument()
    expect(screen.getByText("192.0.2.50")).toBeInTheDocument()
    expect(screen.getByText("ClaimPending")).toBeInTheDocument()
    expect(screen.getByText("no address yet")).toBeInTheDocument()
  })

  it("names a PortClaim endpoint as one, not as a Service", async () => {
    renderTab({
      endpointattachments: [
        route("whole-ip", { endpoint: { portClaimRef: { name: "vm-instance-demo-net0" } } }, { addresses: ["192.0.2.51"] }),
      ],
    })

    expect(await screen.findByText("→ PortClaim vm-instance-demo-net0")).toBeInTheDocument()
  })

  it("shows no attachment section when there are none", async () => {
    renderTab({})
    expect(await screen.findByText("No routes.")).toBeInTheDocument()
    expect(screen.queryByText("Endpoint attachments")).not.toBeInTheDocument()
  })
})

describe("RoutesTab attaching an endpoint", () => {
  async function openForm(services: unknown[] = [service("demo-rw")]) {
    const user = userEvent.setup()
    const calls = renderTab({ services }, ["create"])
    await user.click(await screen.findByRole("button", { name: "Attach endpoint" }))
    return { user, ...calls }
  }

  const submit = () => screen.getByRole("button", { name: "Attach" })

  it("publishes a Service through the Gateway under the suggested hostname", async () => {
    const { user, attach } = await openForm()
    await user.type(screen.getByLabelText("Name"), "public")
    expect(screen.getByLabelText("Hostname")).toHaveValue("public.demo.example.org")
    await user.click(submit())

    // Labels are left to the controller, which stamps them from applicationRef.
    expect(attach).toHaveBeenCalledExactlyOnceWith({
      apiVersion: "local.sdn.cozystack.io/v1alpha1",
      kind: "EndpointAttachment",
      metadata: { name: "public", namespace: "tenant-demo" },
      spec: {
        applicationRef: { group: "apps.cozystack.io", kind: "Bucket", name: "demo" },
        endpoint: { serviceName: "demo-rw" },
        gateway: { hostname: "public.demo.example.org", protocol: "TLSPassthrough" },
      },
    })
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument())
  })

  it("keeps a hostname the user typed when the name changes, and explains TCP", async () => {
    const { user, attach } = await openForm()
    await user.type(screen.getByLabelText("Hostname"), "db.demo.example.org")
    await user.type(screen.getByLabelText("Name"), "public")
    await user.selectOptions(screen.getByLabelText("Protocol"), "TCP")
    expect(screen.getByText(/for the whole Gateway/)).toBeInTheDocument()
    await user.click(submit())

    expect(attach.mock.calls[0][0].spec).toMatchObject({
      gateway: { hostname: "db.demo.example.org", protocol: "TCP" },
    })
  })

  it("requests a load balancer with only the fields that were filled in", async () => {
    const { user, attach } = await openForm()
    await user.type(screen.getByLabelText("Name"), "dedicated")
    await user.selectOptions(screen.getByLabelText("Publish through"), "loadBalancer")
    await user.click(submit())

    expect(attach.mock.calls[0][0].spec).toEqual({
      applicationRef: { group: "apps.cozystack.io", kind: "Bucket", name: "demo" },
      endpoint: { serviceName: "demo-rw" },
      loadBalancer: {},
    })
  })

  it("asks for ports with method PortList before it calls the server", async () => {
    const { user, attach } = await openForm()
    await user.type(screen.getByLabelText("Name"), "dedicated")
    await user.selectOptions(screen.getByLabelText("Publish through"), "loadBalancer")
    await user.selectOptions(screen.getByLabelText("Method"), "PortList")
    await user.click(submit())
    expect(screen.getByRole("alert")).toHaveTextContent("Method PortList requires ports")
    expect(attach).not.toHaveBeenCalled()

    await user.type(screen.getByLabelText("Ports"), "22, 443")
    await user.click(screen.getByLabelText("Allow ICMP"))
    await user.selectOptions(screen.getByLabelText("Address"), "claim")
    await user.type(screen.getByLabelText("IPAddressClaim"), "reserved")
    await user.click(submit())
    expect(attach.mock.calls[0][0].spec).toMatchObject({
      loadBalancer: { claimName: "reserved", method: "PortList", ports: [22, 443], allowICMP: true },
    })
  })

  it("shows the server's refusal word for word and keeps the form", async () => {
    const { user, attach } = await openForm()
    const message = 'admission webhook "x" denied the request: hostname is outside the domain'
    attach.mockRejectedValueOnce(new K8sApiError(403, { message }))
    await user.type(screen.getByLabelText("Name"), "public")
    await user.click(submit())

    expect((await screen.findByRole("alert")).textContent).toBe(message)
    expect(screen.getByLabelText("Name")).toHaveValue("public")
  })

  it("offers only the Services the controller accepts", async () => {
    await openForm([
      service("demo-rw"),
      service("internal", { "internal.cozystack.io/tenantresource": "false" }),
      service("inside-the-tenant-cluster", { "cluster.x-k8s.io/tenant-service-name": "web" }),
      service("rendered", {}, { ownerReferences: [{ kind: "EndpointAttachment", name: "other" }] }),
    ])
    const options = [...(screen.getByLabelText("Service") as HTMLSelectElement).options].map((o) => o.value)
    expect(options).toEqual(["demo-rw"])
  })
})

describe("RoutesTab deleting an attachment", () => {
  const lists = { services: [service("demo-rw")], endpointattachments: [route("public", {})] }

  it("deletes only after a confirmation", async () => {
    const user = userEvent.setup()
    const confirm = vi.spyOn(window, "confirm").mockReturnValue(false)
    const { remove } = renderTab(lists, ["delete"])
    const button = await screen.findByRole("button", { name: "Delete public" })
    await user.click(button)
    expect(remove).not.toHaveBeenCalled()

    confirm.mockReturnValue(true)
    await user.click(button)
    expect(remove).toHaveBeenCalledExactlyOnceWith(
      "local.sdn.cozystack.io", "v1alpha1", "endpointattachments", "public", "tenant-demo",
    )
  })

  it("offers no action to someone who may only read", async () => {
    renderTab(lists)
    expect(await screen.findByText("public")).toBeInTheDocument()
    expect(screen.queryByRole("button")).not.toBeInTheDocument()
  })
})
