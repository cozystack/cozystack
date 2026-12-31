import { describe, it, expect, vi, afterEach } from "vitest"
import { screen, waitFor, cleanup } from "@testing-library/react"
import { K8sApiError, K8sClient } from "@cozystack/k8s-client"
import type { ApplicationDefinition, ApplicationInstance } from "@cozystack/types"
import { renderWithK8sProvider } from "../../test-utils/render.tsx"
import { VMGuestInfo } from "./VMGuestInfo.tsx"
import { OverviewTab } from "./OverviewTab.tsx"

function makeAd(kind = "VMInstance"): ApplicationDefinition {
  return {
    apiVersion: "cozystack.io/v1alpha1",
    kind: "ApplicationDefinition",
    metadata: { name: "vm-instance" },
    spec: {
      application: {
        kind,
        plural: kind === "VMInstance" ? "vminstances" : "postgreses",
        singular: kind === "VMInstance" ? "vm-instance" : "postgres",
        openAPISchema: "{}",
      },
    },
  }
}

const instance: ApplicationInstance = {
  apiVersion: "apps.cozystack.io/v1alpha1",
  kind: "VMInstance",
  metadata: { name: "demo-vm", namespace: "tenant-root" },
}

const runningStatus = {
  conditions: [
    { type: "Ready", status: "True" },
    { type: "AgentConnected", status: "True", lastProbeTime: "2026-12-01T10:00:00Z" },
  ],
  guestOSInfo: {
    name: "Ubuntu",
    prettyName: "Ubuntu 24.04.1 LTS",
    version: "24.04.1 LTS (Noble Numbat)",
    kernelRelease: "6.8.0-49-generic",
    machine: "x86_64",
  },
  interfaces: [
    {
      name: "default",
      interfaceName: "enp1s0",
      ipAddresses: ["10.244.1.15", "fe80::1"],
      mac: "02:00:00:aa:bb:cc",
      infoSource: "domain, guest-agent",
    },
    {
      interfaceName: "docker0",
      ipAddresses: ["172.17.0.1"],
      infoSource: "guest-agent",
    },
  ],
}

function makeClient(
  items: { status?: unknown }[],
  opts: { listError?: Error; guestInfo?: unknown } = {},
) {
  const client = new K8sClient()
  if (opts.listError) {
    vi.spyOn(client, "list").mockRejectedValue(opts.listError)
  } else {
    vi.spyOn(client, "list").mockResolvedValue({
      apiVersion: "kubevirt.io/v1",
      kind: "VirtualMachineInstanceList",
      metadata: {},
      items: items.map((i) => ({
        apiVersion: "kubevirt.io/v1",
        kind: "VirtualMachineInstance",
        metadata: { name: "vm-instance-demo-vm" },
        ...i,
      })),
    })
  }
  vi.spyOn(client, "watch").mockReturnValue(() => {})
  vi.spyOn(client, "subresource").mockResolvedValue(
    opts.guestInfo ?? { hostname: "demo-vm.example", guestAgentVersion: "8.2.2" },
  )
  return client
}

afterEach(() => {
  cleanup()
  vi.restoreAllMocks()
})

describe("VMGuestInfo", () => {
  it("field-selects the VirtualMachineInstance named after the release prefix", async () => {
    const client = makeClient([])
    renderWithK8sProvider(<VMGuestInfo ad={makeAd()} instance={instance} />, { client })

    await waitFor(() =>
      expect(client.list).toHaveBeenCalledWith(
        "kubevirt.io",
        "v1",
        "virtualmachineinstances",
        "tenant-root",
        expect.objectContaining({ fieldSelector: "metadata.name=vm-instance-demo-vm" }),
      ),
    )
  })

  it("says the VM is not running when there is no VirtualMachineInstance", async () => {
    const client = makeClient([])
    renderWithK8sProvider(<VMGuestInfo ad={makeAd()} instance={instance} />, { client })

    expect(await screen.findByText(/The VM is not running/)).toBeInTheDocument()
    expect(screen.queryByText("Connected")).not.toBeInTheDocument()
    expect(client.subresource).not.toHaveBeenCalled()
  })

  it("shows an empty state and skips guestosinfo when the agent is not connected", async () => {
    const client = makeClient([
      {
        status: {
          conditions: [{ type: "Ready", status: "True" }],
          interfaces: [{ name: "default", ipAddresses: ["10.244.1.15"], infoSource: "domain" }],
        },
      },
    ])
    renderWithK8sProvider(<VMGuestInfo ad={makeAd()} instance={instance} />, { client })

    expect(await screen.findByText("Not connected")).toBeInTheDocument()
    expect(screen.getByText("qemu-guest-agent")).toBeInTheDocument()
    expect(screen.queryByText("Operating system")).not.toBeInTheDocument()
    // Addresses the hypervisor knows are still worth showing.
    expect(screen.getByText("10.244.1.15")).toBeInTheDocument()
    expect(screen.queryByText("not seen by the agent")).not.toBeInTheDocument()
    expect(client.subresource).not.toHaveBeenCalled()
  })

  it("shows the guest OS, kernel and addresses from the VMI status when connected", async () => {
    const client = makeClient([{ status: runningStatus }])
    renderWithK8sProvider(<VMGuestInfo ad={makeAd()} instance={instance} />, { client })

    expect(await screen.findByText("Connected")).toBeInTheDocument()
    expect(screen.getByText("Ubuntu 24.04.1 LTS")).toBeInTheDocument()
    expect(screen.getByText("6.8.0-49-generic")).toBeInTheDocument()
    expect(screen.getByText("x86_64")).toBeInTheDocument()
    expect(screen.getByText("enp1s0")).toBeInTheDocument()
    expect(screen.getByText("network default")).toBeInTheDocument()
    expect(screen.getByText("10.244.1.15")).toBeInTheDocument()
    expect(screen.getByText("fe80::1")).toBeInTheDocument()
    expect(screen.getByText("docker0")).toBeInTheDocument()
    expect(screen.getByText("172.17.0.1")).toBeInTheDocument()
  })

  it("reads the hostname and agent version from the guestosinfo subresource", async () => {
    const client = makeClient([{ status: runningStatus }])
    renderWithK8sProvider(<VMGuestInfo ad={makeAd()} instance={instance} />, { client })

    expect(await screen.findByText("demo-vm.example")).toBeInTheDocument()
    expect(screen.getByText("8.2.2")).toBeInTheDocument()
    expect(client.subresource).toHaveBeenCalledTimes(1)
    expect(client.subresource).toHaveBeenCalledWith(
      "subresources.kubevirt.io",
      "v1",
      "virtualmachineinstances",
      "vm-instance-demo-vm",
      "guestosinfo",
      "tenant-root",
      undefined,
      "GET",
    )
  })

  it("keeps the rest of the panel when guestosinfo fails", async () => {
    const client = makeClient([{ status: runningStatus }])
    vi.mocked(client.subresource).mockRejectedValue(new K8sApiError(403, "forbidden"))
    renderWithK8sProvider(<VMGuestInfo ad={makeAd()} instance={instance} />, { client })

    expect(await screen.findByText("Ubuntu 24.04.1 LTS")).toBeInTheDocument()
    await waitFor(() => expect(client.subresource).toHaveBeenCalled())
    expect(screen.queryByText("demo-vm.example")).not.toBeInTheDocument()
  })

  it("warns when the guest agent version is not supported", async () => {
    const client = makeClient([
      {
        status: {
          ...runningStatus,
          conditions: [
            ...runningStatus.conditions,
            {
              type: "AgentVersionNotSupported",
              status: "True",
              message: "This guest agent is not supported",
            },
          ],
        },
      },
    ])
    renderWithK8sProvider(<VMGuestInfo ad={makeAd()} instance={instance} />, { client })

    expect(await screen.findByText("This guest agent is not supported")).toBeInTheDocument()
  })

  it("explains a 403 on the VirtualMachineInstance list", async () => {
    const client = makeClient([], { listError: new K8sApiError(403, "forbidden") })
    renderWithK8sProvider(<VMGuestInfo ad={makeAd()} instance={instance} />, { client })

    expect(
      await screen.findByText("You do not have access to this VM's guest details."),
    ).toBeInTheDocument()
  })
})

describe("OverviewTab guest panel", () => {
  it("renders the guest panel for a VMInstance", async () => {
    const client = makeClient([])
    renderWithK8sProvider(<OverviewTab ad={makeAd()} instance={instance} />, { client })

    expect(await screen.findByText("Guest")).toBeInTheDocument()
  })

  it("does not render the guest panel or read VMIs for other kinds", () => {
    const client = makeClient([])
    renderWithK8sProvider(
      <OverviewTab ad={makeAd("Postgres")} instance={{ ...instance, kind: "Postgres" }} />,
      { client },
    )

    expect(screen.queryByText("Guest")).not.toBeInTheDocument()
    expect(client.list).not.toHaveBeenCalled()
  })
})
