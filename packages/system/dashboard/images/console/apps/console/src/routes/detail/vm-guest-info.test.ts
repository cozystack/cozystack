import { describe, it, expect } from "vitest"
import { osLabel, reportedByAgent } from "./vm-guest-info.ts"

describe("osLabel", () => {
  it("prefers the pretty name", () => {
    expect(osLabel({ name: "Ubuntu", version: "24.04", prettyName: "Ubuntu 24.04 LTS" })).toBe(
      "Ubuntu 24.04 LTS",
    )
  })

  it("falls back to name and version", () => {
    expect(osLabel({ name: "Microsoft Windows Server 2022", version: "10.0" })).toBe(
      "Microsoft Windows Server 2022 10.0",
    )
  })

  it("is undefined when the agent reported nothing", () => {
    expect(osLabel(undefined)).toBeUndefined()
    expect(osLabel({})).toBeUndefined()
  })
})

describe("reportedByAgent", () => {
  it("matches guest-agent among KubeVirt's comma-joined sources", () => {
    expect(reportedByAgent({ infoSource: "domain, guest-agent" })).toBe(true)
    expect(reportedByAgent({ infoSource: "guest-agent, multus-status" })).toBe(true)
    expect(reportedByAgent({ infoSource: "domain" })).toBe(false)
    expect(reportedByAgent({})).toBe(false)
  })
})
