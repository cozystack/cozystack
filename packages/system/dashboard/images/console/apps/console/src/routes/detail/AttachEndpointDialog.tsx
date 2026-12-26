import { useState, type FormEvent, type ReactNode } from "react"
import { useK8sCreate } from "@cozystack/k8s-client"
import { Button, Spinner } from "@cozystack/ui"
import {
  DialogBackdrop,
  DialogDescription,
  DialogPopup,
  DialogPortal,
  DialogRoot,
  DialogTitle,
} from "../../components/ui/dialog.tsx"
import {
  ATTACHMENT_GROUP,
  ATTACHMENT_VERSION,
  attachmentProblem,
  buildAttachment,
  type AddressSource,
  type AttachmentForm,
  type GatewayProtocol,
  type Mechanism,
} from "./attachment-form.ts"

const inputClass =
  "w-full rounded-lg border border-slate-300 bg-white px-3 py-2 text-sm text-slate-900 outline-none focus:border-blue-400 focus:ring-1 focus:ring-blue-400"

const protocolHelp: Record<GatewayProtocol, string> = {
  TLSPassthrough:
    "The connection must start with a TLS ClientHello, and the application's own certificate must carry the hostname.",
  TCP: "Takes the Service's port for the whole Gateway: nothing else can be published on it.",
}

function Field({ label, help, children }: { label: string; help?: string; children: ReactNode }) {
  return (
    <div className="space-y-1">
      <label className="block space-y-1 text-sm font-medium text-slate-700">
        <span>{label}</span>
        {children}
      </label>
      {help && <p className="text-xs text-slate-500">{help}</p>}
    </div>
  )
}

export function AttachEndpointDialog({
  namespace,
  application,
  services,
  tenantHost,
  onClose,
}: {
  namespace: string
  application: { kind: string; name: string }
  services: string[]
  tenantHost: string | undefined
  onClose: () => void
}) {
  const create = useK8sCreate({
    apiGroup: ATTACHMENT_GROUP,
    apiVersion: ATTACHMENT_VERSION,
    plural: "endpointattachments",
    namespace,
  })
  const [draft, setDraft] = useState<Omit<AttachmentForm, "hostname">>({
    name: "",
    serviceName: services[0] ?? "",
    mechanism: "gateway",
    protocol: "TLSPassthrough",
    addressSource: "class",
    addressName: "",
    family: "",
    method: "",
    ports: "",
    allowICMP: false,
  })
  // Undefined until edited, so that the suggestion follows the name.
  const [typedHostname, setTypedHostname] = useState<string>()
  const [error, setError] = useState<string>()

  const name = draft.name.trim()
  const form: AttachmentForm = {
    ...draft,
    hostname: typedHostname ?? (name && tenantHost ? `${name}.${tenantHost}` : ""),
  }
  const set = (change: Partial<typeof draft>) => setDraft((old) => ({ ...old, ...change }))

  const submit = async (e: FormEvent) => {
    e.preventDefault()
    const problem = attachmentProblem(form)
    setError(problem)
    if (problem) return
    try {
      await create.mutateAsync(buildAttachment(form, namespace, application))
      onClose()
    } catch (err) {
      setError((err as Error).message)
    }
  }

  return (
    <DialogRoot
      open
      modal
      disablePointerDismissal
      onOpenChange={(open) => { if (!open && !create.isPending) onClose() }}
    >
      <DialogPortal>
        <DialogBackdrop />
        <DialogPopup className="max-h-[80vh] w-[min(32rem,calc(100vw-2rem))] overflow-y-auto p-5">
          <form noValidate onSubmit={submit} className="space-y-4">
            <DialogTitle>Attach endpoint</DialogTitle>
            <DialogDescription>
              Publishes one Service of {application.name} outside the cluster.
            </DialogDescription>
            <Field label="Name">
              <input className={inputClass} value={draft.name} onChange={(e) => set({ name: e.target.value })} />
            </Field>
            <Field label="Service">
              <select className={inputClass} value={draft.serviceName} onChange={(e) => set({ serviceName: e.target.value })}>
                {services.map((s) => <option key={s} value={s}>{s}</option>)}
              </select>
            </Field>
            <Field label="Publish through">
              <select
                className={inputClass}
                value={draft.mechanism}
                onChange={(e) => set({ mechanism: e.target.value as Mechanism })}
              >
                <option value="gateway">Gateway, under a hostname</option>
                <option value="loadBalancer">Load balancer, on its own address</option>
              </select>
            </Field>
            {draft.mechanism === "gateway" ? (
              <>
                <Field label="Hostname" help="Cannot be changed later.">
                  <input className={inputClass} value={form.hostname} onChange={(e) => setTypedHostname(e.target.value)} />
                </Field>
                <Field label="Protocol" help={protocolHelp[draft.protocol]}>
                  <select
                    className={inputClass}
                    value={draft.protocol}
                    onChange={(e) => set({ protocol: e.target.value as GatewayProtocol })}
                  >
                    <option value="TLSPassthrough">TLSPassthrough</option>
                    <option value="TCP">TCP</option>
                  </select>
                </Field>
              </>
            ) : (
              <>
                <Field label="Address">
                  <select
                    className={inputClass}
                    value={draft.addressSource}
                    onChange={(e) => set({ addressSource: e.target.value as AddressSource, addressName: "" })}
                  >
                    <option value="class">New, from an IPAddressClass</option>
                    <option value="claim">Reserved, from an IPAddressClaim</option>
                  </select>
                </Field>
                <Field
                  label={draft.addressSource === "claim" ? "IPAddressClaim" : "IPAddressClass"}
                  help={draft.addressSource === "claim" ? "The claim outlives the attachment." : "Empty means the default class."}
                >
                  <input className={inputClass} value={draft.addressName} onChange={(e) => set({ addressName: e.target.value })} />
                </Field>
                <Field label="Address family">
                  <select className={inputClass} value={draft.family} onChange={(e) => set({ family: e.target.value })}>
                    <option value="">Not set</option>
                    <option value="IPv4">IPv4</option>
                    <option value="IPv6">IPv6</option>
                    <option value="Dual">Dual</option>
                  </select>
                </Field>
                <Field label="Method" help="For virtual machines: WholeIP passes every port to one machine, PortList only the listed ones.">
                  <select className={inputClass} value={draft.method} onChange={(e) => set({ method: e.target.value })}>
                    <option value="">Not set</option>
                    <option value="WholeIP">WholeIP</option>
                    <option value="PortList">PortList</option>
                  </select>
                </Field>
                <Field label="Ports" help="Separated by commas. Empty publishes the ports of the Service.">
                  <input className={inputClass} value={draft.ports} onChange={(e) => set({ ports: e.target.value })} />
                </Field>
                {draft.method === "PortList" && (
                  <label className="flex items-center gap-2 text-sm text-slate-700">
                    <input type="checkbox" checked={draft.allowICMP} onChange={(e) => set({ allowICMP: e.target.checked })} />
                    Allow ICMP
                  </label>
                )}
              </>
            )}
            {error && (
              <p role="alert" className="break-words rounded-md bg-red-50 p-3 text-sm text-red-700">{error}</p>
            )}
            <div className="flex justify-end gap-2">
              <Button type="button" size="sm" variant="outline" disabled={create.isPending} onClick={onClose}>
                Cancel
              </Button>
              <Button type="submit" size="sm" disabled={create.isPending}>
                {create.isPending && <Spinner />} Attach
              </Button>
            </div>
          </form>
        </DialogPopup>
      </DialogPortal>
    </DialogRoot>
  )
}
