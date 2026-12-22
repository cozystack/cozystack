import { expect, it, vi } from "vitest"
import { fireEvent, render, screen } from "@testing-library/react"
import userEvent from "@testing-library/user-event"
import { MemoryRouter } from "react-router"

const h = vi.hoisted(() => ({ create: vi.fn().mockResolvedValue({}) }))

vi.mock("../lib/tenant-context.tsx", () => ({
  useTenantContext: () => ({ tenantNamespace: "tenant-test" }),
}))
vi.mock("../lib/app-definitions.ts", () => ({
  useApplicationDefinitions: () => ({ data: { items: [] } }),
}))
vi.mock("../lib/use-crd-schema.ts", () => ({
  useCRDSchema: () => ({
    schema: JSON.stringify({
      type: "object",
      properties: {
        backupRef: { type: "object", properties: { name: { type: "string", default: "" } } },
        options: { type: "object", "x-kubernetes-preserve-unknown-fields": true },
      },
    }),
    isLoading: false,
  }),
}))
vi.mock("@cozystack/k8s-client", () => ({
  useK8sCreate: () => ({ mutateAsync: h.create, isPending: false }),
  useK8sList: () => ({ data: undefined }),
}))

const { BackupRestoreJobCreatePage } = await import("./BackupRestoreJobCreatePage.tsx")

// The drivers decode options into typed fields, and one value of the wrong type drops them all.
it("sends restore options with the types the user entered", async () => {
  const options = { recoveryTime: "2026-05-01T12:00:00Z", restoreTimeoutSeconds: 7200, keepOriginalPVC: false }
  const user = userEvent.setup()
  render(<MemoryRouter><BackupRestoreJobCreatePage /></MemoryRouter>)

  await user.type(screen.getByPlaceholderText("my-restore-job"), "my-restore")
  await user.type(screen.getByLabelText("name"), "backup-1")
  fireEvent.change(screen.getByLabelText("options"), { target: { value: JSON.stringify(options) } })
  await user.click(screen.getByRole("button", { name: /create/i }))

  expect(h.create).toHaveBeenCalledOnce()
  expect(h.create.mock.lastCall![0].spec.options).toEqual(options)
})
