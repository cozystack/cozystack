import { describe, it, expect } from "vitest"
import { attachmentProblem, type AttachmentForm } from "./attachment-form.ts"

const gateway: AttachmentForm = {
  name: "public",
  serviceName: "demo-rw",
  mechanism: "gateway",
  hostname: "db.example.org",
  protocol: "TLSPassthrough",
  addressSource: "class",
  addressName: "",
  family: "",
  method: "",
  ports: "",
  allowICMP: false,
}
const loadBalancer: AttachmentForm = { ...gateway, mechanism: "loadBalancer", hostname: "" }

describe("attachmentProblem", () => {
  it.each([
    ["a gateway attachment", gateway],
    ["a load balancer on the default class", loadBalancer],
    ["a port list", { ...loadBalancer, method: "PortList", ports: "22, 443" }],
  ])("accepts %s", (_case, form) => {
    expect(attachmentProblem(form)).toBeUndefined()
  })

  it.each([
    ["no name", { ...gateway, name: " " }, "Name is required"],
    ["no Service", { ...gateway, serviceName: "" }, "Service is required"],
    ["no hostname", { ...gateway, hostname: "" }, "Hostname is required"],
    ["a wildcard", { ...gateway, hostname: "*.example.org" }, "Hostname must be a lowercase DNS name without a wildcard"],
    ["an IPv4 address", { ...gateway, hostname: "192.0.2.1" }, "Hostname must not be an IP address"],
    ["a claim without a name", { ...loadBalancer, addressSource: "claim" as const }, "IPAddressClaim is required"],
    ["a port out of range", { ...loadBalancer, ports: "70000" }, "Ports must be numbers from 1 to 65535"],
    ["a port that is no number", { ...loadBalancer, ports: "https" }, "Ports must be numbers from 1 to 65535"],
    ["a repeated port", { ...loadBalancer, ports: "80 80" }, "Ports must not repeat"],
    ["PortList without ports", { ...loadBalancer, method: "PortList" }, "Method PortList requires ports"],
  ])("refuses %s", (_case, form, problem) => {
    expect(attachmentProblem(form)).toBe(problem)
  })
})
