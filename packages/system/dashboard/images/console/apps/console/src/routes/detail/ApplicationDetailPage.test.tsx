import { describe, it, expect, vi } from "vitest"
import { render, screen } from "@testing-library/react"
import { MemoryRouter, Routes, Route } from "react-router"
import { K8sApiError } from "@cozystack/k8s-client"

// Drive useK8sGet's result per test; the page's loading/error guards are the unit under test.
const h = vi.hoisted(() => ({
  get: { data: undefined as unknown, isLoading: true, error: undefined as unknown },
  appKind: "Postgres",
  appPlural: "postgreses",
  tabLabels: [] as string[],
  configMaps: [] as unknown[],
  configMapsError: undefined as unknown,
  credentials: [] as unknown[],
  published: {} as Record<string, unknown[]>,
  mayWrite: false,
}))

vi.mock("@cozystack/k8s-client", async (importOriginal) => ({
  K8sApiError: (await importOriginal<typeof import("@cozystack/k8s-client")>()).K8sApiError,
  useK8sGet: () => h.get,
  useK8sDelete: () => ({ mutateAsync: vi.fn() }),
  useSelfSubjectAccessReview: () => ({ allowed: h.mayWrite, isLoading: false, error: null }),
  // Presence probes (use-resource-presence.ts) — report empty lists.
  useK8sList: (ref: { plural: string }) => ref.plural === "configmaps"
    ? { data: { items: h.configMaps }, error: h.configMapsError, isLoading: false }
    : ref.plural === "credentials"
      ? { data: { items: h.credentials }, isLoading: false }
      : { data: { items: h.published[ref.plural] ?? [] }, isLoading: false },
}))
vi.mock("../../lib/app-definitions.ts", () => ({
  useApplicationDefinitions: () => ({
    data: {
      items: [
        {
          metadata: { name: "app" },
          spec: { application: { plural: h.appPlural, kind: h.appKind } },
        },
      ],
    },
  }),
  appDisplayName: () => h.appKind,
  iconDataUrl: () => null,
  releasePrefix: () => "",
  isTenantModule: () => false,
}))
vi.mock("../../lib/tenant-context.tsx", () => ({
  useTenantContext: () => ({ tenantNamespace: "tenant-test" }),
}))
// Stub the tab tree — the loading/error branches return before any tab renders,
// and these modules pull heavy deps (noVNC, Monaco) we don't want in jsdom.
// The tab bar is the unit under test for ordering, so it records what it is given.
vi.mock("./tabs.tsx", () => ({
  TabBar: ({ tabs }: { tabs: { label: string }[] }) => {
    h.tabLabels = tabs.map((t) => t.label)
    return null
  },
}))
vi.mock("./OverviewTab.tsx", () => ({ OverviewTab: () => null }))
vi.mock("./WorkloadsTab.tsx", () => ({ WorkloadsTab: () => null }))
vi.mock("./ServicesTab.tsx", () => ({ ServicesTab: () => null }))
vi.mock("./IngressesTab.tsx", () => ({ IngressesTab: () => null }))
vi.mock("./RoutesTab.tsx", () => ({ RoutesTab: () => null }))
vi.mock("./SecretsTab.tsx", () => ({ SecretsTab: () => null }))
vi.mock("./EventsTab.tsx", () => ({ EventsTab: () => null }))
vi.mock("./VncTab.tsx", () => ({ VncTab: () => null }))
vi.mock("./SerialTab.tsx", () => ({ SerialTab: () => null }))
vi.mock("./VMPowerControls.tsx", () => ({ VMPowerControls: () => null }))
vi.mock("./MetricsTab.tsx", () => ({ MetricsTab: () => null }))
vi.mock("./LogsTab.tsx", () => ({ LogsTab: () => null }))
vi.mock("./CredentialsTab.tsx", () => ({ CredentialsTab: () => null }))

const { ApplicationDetailPage } = await import("./ApplicationDetailPage.tsx")

function renderPage() {
  return render(
    <MemoryRouter initialEntries={[`/console/${h.appPlural}/demo`]}>
      <Routes>
        <Route path="/console/:plural/:name" element={<ApplicationDetailPage />} />
      </Routes>
    </MemoryRouter>,
  )
}

describe("ApplicationDetailPage guards", () => {
  it("renders the not-found message on a failed GET instead of an infinite spinner", () => {
    // Regression: previously `isLoading || !instance || !ad` ran before the
    // error branch, so a failed GET (isLoading=false, instance=undefined) spun
    // forever and the error branch was unreachable.
    h.get = { data: undefined, isLoading: false, error: new Error("403 Forbidden") }
    renderPage()
    expect(screen.getByText("not found.", { exact: false })).toBeInTheDocument()
    expect(screen.queryByText("Loading…")).not.toBeInTheDocument()
  })

  it("still shows the spinner while the instance is loading", () => {
    h.get = { data: undefined, isLoading: true, error: undefined }
    renderPage()
    expect(screen.getByText("Loading…")).toBeInTheDocument()
  })
})

describe("ApplicationDetailPage tabs for a virtual machine", () => {
  it("leads with the consoles, serial first", () => {
    h.appKind = "VMInstance"
    h.appPlural = "vminstances"
    h.get = {
      data: { kind: "VMInstance", metadata: { name: "demo", namespace: "tenant-test" } },
      isLoading: false,
      error: undefined,
    }
    h.tabLabels = []

    renderPage()

    // Reaching a console is why people open a VM, and serial is the one that
    // carries text. VNC stays for the cases it cannot reach.
    expect(h.tabLabels).toEqual([
      "Overview",
      "Console",
      "VNC",
      "Workloads",
      "Services",
      "Metrics",
      "Logs",
      "Events",
    ])
  })
})

describe("ApplicationDetailPage observability tabs", () => {
  function showKind(kind: string, plural: string) {
    h.appKind = kind
    h.appPlural = plural
    h.get = {
      data: { kind, metadata: { name: "demo", namespace: "tenant-test" } },
      isLoading: false,
      error: undefined,
    }
    h.configMaps = []
    h.configMapsError = undefined
    h.tabLabels = []
    renderPage()
  }

  it("offers Metrics and Logs on any application kind, ahead of Events", () => {
    showKind("Postgres", "postgreses")
    expect(h.tabLabels.slice(-4)).toEqual(["Secrets", "Metrics", "Logs", "Events"])
  })

  it("leaves Metrics and Logs off a VM disk, which runs no containers", () => {
    showKind("VMDisk", "vmdisks")
    expect(h.tabLabels).not.toContain("Metrics")
    expect(h.tabLabels).not.toContain("Logs")
  })
})

describe("ApplicationDetailPage configuration", () => {
  it("offers ConfigMaps declared by the application's resource map", () => {
    h.appKind = "FoundationDB"
    h.appPlural = "foundationdbs"
    h.get = {
      data: { kind: "FoundationDB", metadata: { name: "demo", namespace: "tenant-test" } },
      isLoading: false,
      error: undefined,
    }
    h.configMaps = [{ metadata: { name: "demo-resourcemap" }, data: {
      resources: "- apiVersion: v1\n  kind: ConfigMap\n  name: foundationdb-demo-config",
    } }]
    h.tabLabels = []
    renderPage()
    expect(h.tabLabels).toContain("ConfigMaps")
  })

  it("drops the ConfigMaps tab when the resource map stops being readable", () => {
    h.appKind = "FoundationDB"
    h.appPlural = "foundationdbs"
    h.get = {
      data: { kind: "FoundationDB", metadata: { name: "demo", namespace: "tenant-test" } },
      isLoading: false,
      error: undefined,
    }
    h.configMaps = [{ metadata: { name: "demo-resourcemap" }, data: {
      resources: "- apiVersion: v1\n  kind: ConfigMap\n  name: foundationdb-demo-config",
    } }]
    h.configMapsError = new K8sApiError(403, "forbidden")
    h.tabLabels = []
    renderPage()
    expect(h.tabLabels).not.toContain("ConfigMaps")
  })
})

describe("ApplicationDetailPage credentials", () => {
  function showPostgres(credentials: unknown[]) {
    h.appKind = "Postgres"
    h.appPlural = "postgreses"
    h.get = {
      data: { kind: "Postgres", metadata: { name: "demo", namespace: "tenant-test" } },
      isLoading: false,
      error: undefined,
    }
    h.configMaps = []
    h.configMapsError = undefined
    h.credentials = credentials
    h.tabLabels = []
    renderPage()
  }

  it("offers Credentials ahead of Secrets once the application has an account", () => {
    showPostgres([{
      metadata: { name: "demo.app" },
      spec: { application: { apiGroup: "apps.cozystack.io", kind: "Postgres", name: "demo" }, user: "app" },
    }])
    expect(h.tabLabels.slice(-5)).toEqual(["Credentials", "Secrets", "Metrics", "Logs", "Events"])
  })

  it("leaves Credentials off while only other applications have accounts", () => {
    showPostgres([{
      metadata: { name: "other.app" },
      spec: { application: { apiGroup: "apps.cozystack.io", kind: "Postgres", name: "other" }, user: "app" },
    }])
    expect(h.tabLabels).not.toContain("Credentials")
  })
})

describe("ApplicationDetailPage routes", () => {
  function showPublished(kind: string, plural: string, published: Record<string, unknown[]>) {
    h.appKind = kind
    h.appPlural = plural
    h.get = {
      data: { kind, metadata: { name: "demo", namespace: "tenant-test" } },
      isLoading: false,
      error: undefined,
    }
    h.configMaps = []
    h.configMapsError = undefined
    h.credentials = []
    h.published = published
    h.tabLabels = []
    renderPage()
    h.published = {}
  }

  it.each(["httproutes", "tlsroutes", "tcproutes", "endpointattachments"])(
    "offers Routes next to Ingresses when the application has %s",
    (resource) => {
      showPublished("Bucket", "buckets", { ingresses: [{}], [resource]: [{ metadata: { name: "demo" } }] })
      expect(h.tabLabels.slice(0, 3)).toEqual(["Overview", "Ingresses", "Routes"])
    },
  )

  it("leaves Routes off an application nothing publishes", () => {
    showPublished("Bucket", "buckets", {})
    expect(h.tabLabels).not.toContain("Routes")
  })

  it.each([
    ["someone who may attach its Service", true, "true", true],
    ["someone who may not", false, "true", false],
    ["an application whose only Service is internal", true, "false", false],
  ])("with nothing published yet, for %s", (_case, mayWrite, tenantFacing, offered) => {
    h.mayWrite = mayWrite
    showPublished("Postgres", "postgreses", {
      services: [{ metadata: { name: "demo", labels: { "internal.cozystack.io/tenantresource": tenantFacing } } }],
    })
    h.mayWrite = false
    expect(h.tabLabels.includes("Routes")).toBe(offered)
  })

  it("offers Routes on a virtual machine that has an attachment", () => {
    showPublished("VMInstance", "vminstances", { endpointattachments: [{ metadata: { name: "demo" } }] })
    expect(h.tabLabels).toContain("Routes")
  })
})
