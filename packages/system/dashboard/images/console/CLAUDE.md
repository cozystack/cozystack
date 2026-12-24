# cozystack-ui

Cozystack Marketplace + Console — a **pure SPA that talks directly to the
Kubernetes API**. No BFF, no backend, no codegen. UI entities are discovered
at runtime from `ApplicationDefinition` CRDs in the cluster.

## Development model

This UI is **developed entirely by Claude**. There is no human author writing
features in parallel. Every file in this repo was produced through a Claude
session and every change should be reviewable as a small, self-contained PR.
Implications:

- Keep modules small and obvious. The next Claude session has no tribal
  knowledge — only what's in code, tests, and this file.
- Prefer convention over abstraction. Three similar widgets are better than a
  premature factory.
- If you're tempted to write a comment explaining *what* the code does, rename
  things instead. Only comment the non-obvious *why* (constraints, k8s quirks,
  workarounds) — and keep it to one short line.
- Don't leave half-finished scaffolding behind. If you start a refactor and
  bail, revert it.

## Stack

- **pnpm workspace** — `apps/console` is the SPA; `packages/{k8s-client,ui,types}` are workspace deps.
- **React 19 + Vite 8 + TypeScript ~6.0** with `module: esnext`,
  `moduleResolution: bundler`, `verbatimModuleSyntax`, `allowImportingTsExtensions`,
  `erasableSyntaxOnly`, `noUnusedLocals`, `noUnusedParameters`.
- **Tailwind 4** via `@tailwindcss/vite` + **Base UI** (`@base-ui/react`) for primitives.
- **React Query** for caching; custom watch layer streams chunked JSON events.
- **RJSF** (`@rjsf/core` + `validator-ajv8`) for application config forms.
- **Vitest + jsdom + @testing-library/react** for tests.
- **Monaco** for YAML view, **noVNC** for the VM console tab.
- **uPlot** for the Metrics tab charts, lazy-loaded with that tab.
- Metrics and logs come from the observability proxy, not kube-apiserver: `lib/observability/proxy.ts` reads its native Prometheus JSON and VictoriaLogs NDJSON through `K8sClient.raw`, under the paths nginx routes to it ahead of `/apis`.

## Dev loop

```sh
pnpm install
kubectl proxy --port 8001          # required — terminates TLS, proxies /api + /apis
pnpm dev                            # http://localhost:3001
pnpm typecheck                      # tsc --noEmit across the workspace
pnpm test                           # vitest run
pnpm lint                           # eslint
pnpm build                          # tsc check + vite build into apps/console/dist
```

The Vite dev server proxies `/api`, `/apis`, and `/k8s` (VNC WebSocket prefix)
to `kubectl proxy`. In production, nginx (see `Containerfile`) proxies the
same paths to `kubernetes.default.svc` without touching any credential header,
so the request carries the user's own `Authorization` from the gatekeeper and
the apiserver checks that user's RBAC.

## Code style

- **No semicolons.** Match the surrounding code — every file in the tree
  follows this. Don't reformat existing files.
- **Always import with explicit `.ts` / `.tsx` extensions** — required by
  `allowImportingTsExtensions` and the way packages re-export.
- **`import type { ... }` for type-only imports** — required by `verbatimModuleSyntax`.
- **Path aliases**: `@/` → `apps/console/src/`, plus the workspace deps
  `@cozystack/{k8s-client,ui,types}`. Don't reach into `../../packages/...`.
- **No `any`.** Use `unknown` and narrow, or a precise local interface.
  `as any` casts in older files are debt to pay down, not a pattern to extend.
- **No new top-level deps without a reason in the PR description.** This is a
  static SPA that ships to every Cozystack cluster — bundle size matters.

## Architecture rules

1. **Talk to the Kubernetes API directly.** Use `@cozystack/k8s-client`
   (`useK8sList`, `useK8sGet`, `useK8sCreate`, `useK8sUpdate`, `useK8sDelete`).
   Don't add a backend, server route, or proxy of your own.
2. **Discover, don't hardcode.** The marketplace, sidebar, detail pages, and
   forms are all driven from `ApplicationDefinition` resources
   (`cozystack.io/v1alpha1`). Adding a new application kind to Cozystack
   should require zero UI changes — if it doesn't, fix the generic path
   instead of adding a special case.
3. **`useK8sList` already does watches.** It seeds with a LIST then upgrades
   to a chunked-encoding WATCH against the same `resourceVersion`. Don't
   poll. Don't add `refetchInterval`. If you need a one-shot, pass
   `{ watch: false }`.
   The one exception is the metrics panels in `components/observability`: the observability proxy serves the Prometheus query API, which has no watch, so they refresh on a fixed interval instead. Log lines stream through the tail endpoint and are not polled.
   The Credentials tab is the other one: the `core.cozystack.io` Credential API serves no watch, so `use-app-credentials.ts` polls its list. Mint and revoke call `K8sClient.subresource` directly rather than through a mutation hook, because React Query keeps a mutation's result in its cache and a minted password must live only in the dialog's state.
   A bucket's Objects tab reads the `objects` subresource of a Credential through `K8sClient.raw` (`bucket-objects-api.ts`): it is not a Kubernetes object to list or watch, and it refetches after each upload and delete. Download and upload go to the storage over the signed links it returns, never through the API server.
4. **Tenant scoping.** Most resources live in `tenant-<name>` namespaces.
   Pull the active tenant from `useTenantContext()` — never read the
   namespace from a URL param or guess it.
5. **Auth.** In production the SPA sits behind oauth2-proxy. The client
   relies on cookies forwarded by nginx, and `/oauth2/userinfo` returns the
   logged-in user. There is no token handling in the SPA itself.

## Forms (RJSF) pipeline

Every application's configure form is built from
`ApplicationDefinition.spec.application.openAPISchema` (a JSON-encoded OpenAPI
schema). The pipeline in `apps/console/src/components/SchemaForm.tsx`:

1. `sanitizeSchema` strips Kubernetes-specific extensions
   (`x-kubernetes-int-or-string`, `x-kubernetes-preserve-unknown-fields`) and
   renames `"Chart Values"` → `"Parameters"`.
2. `keysOrderToUiSchema` reads `spec.dashboard.keysOrder` and emits per-level
   `ui:order` arrays.
3. A chain of `addXxxWidgets(schema, uiSchema)` walks the schema and binds
   widgets:
   - any field carrying the `x-cozystack-options` schema keyword → `DynamicOptionsWidget`, a runtime dropdown populated from the cluster's `Option` resource (`core.cozystack.io`) keyed by the keyword's `source`; `addDynamicOptionWidgets` (`lib/dynamic-options.ts`) recurses into `properties`, array `items` and `additionalProperties`, and replaces the former field-name-bound `StorageClassWidget` / `BackupClassWidget` / `VMDiskWidget`.
   - object carrying `x-cozystack-no-enable-switch: true` → rendered by `CustomObjectFieldTemplate` as a fieldset saying it has no enable switch and that an `enabled` field in YAML does nothing. Declared in `values.yaml` as `## @x-cozystack-no-enable-switch true` on the `@field` line it belongs to, and generated through to `values.schema.json` and the ApplicationDefinition. Must be declared rather than inferred from the object's fields: an unrelated `valuesOverride`-only object would otherwise inherit the copy, and adding a second field would silently drop it.
   - object with `additionalProperties: <schema>` → `AdditionalPropertiesField`
   - credential-shaped fields (`password`, `*token`, `*accessKey`, …) →
     `SensitiveStringWidget` — see `lib/sensitive-fields.ts` and its tests for
     the exact matching rules.
4. Application forms use server-prepared values: the order page asks `dryRunCreate` once when it opens and starts the form from the returned spec (no previews on edits), and editing starts with the saved API response. In `defaulting="server"` mode, schema defaults are stripped at every depth and RJSF cannot populate defaults, a field with a schema default is not required inside an object because the server fills it (array rows and dictionary values keep their requirements), while a dynamic option list still selects its server-marked default when the field is empty, except after a failed preview (`autoSelectDefaults` off), where the empty field stays empty and the API applies the platform's default. A cleared plain text input leaves its key out, so on create the API fills it again from the defaults, unless that empties a nested object: the form then sends `{}` for it, which stops installation defaults for that object. A dropdown's None and a sensitive field are written as `""`. Other resource forms retain their existing schema-default mode.

When you add a new widget binding:

- Add it to the chain in `SchemaForm.tsx` in a deterministic order.
- Walk `properties` *and* `items` for arrays. Do **not** walk
  `oneOf`/`anyOf`/`allOf` unless a real chart needs it — there's a
  "pin broken behaviour" test that documents this gap intentionally.
- Don't mutate the input `uiSchema`. Return a new object. There are tests
  asserting this.

## Project layout

```
apps/console/
  src/
    App.tsx, main.tsx              # entry + routing
    routes/                         # one file per top-level page
      detail/                       # ApplicationDetailPage + tabs (Overview, Workloads, …)
    components/                     # page-level components, form widgets, command palette
    lib/                            # app-definitions, tenant-context, sensitive-fields, …
    hooks/
  test/setup.ts                     # vitest + jest-dom + manual RTL cleanup
packages/
  k8s-client/   # K8sClient (list/get/create/update/patch/delete/watch) + React Query hooks
  ui/           # AppShell, Sidebar, Header, Button, StatusBadge, Spinner, Dropdown, Section
  types/        # ApplicationDefinition, ApplicationInstance, Tenant, TenantNamespace, group/version constants
Containerfile                       # multi-stage build → nginx-unprivileged on :8080
.github/workflows/                  # test.yaml (typecheck + vitest), build.yaml (multi-arch image to ghcr)
```

## Keyboard and clipboard input

Both VM console tabs take keyboard input and a paste, and that surface has a
history of defects that every local oracle missed. If you touch it, read this
first.

- **A synthetic event is not an oracle.** `new KeyboardEvent(...)` dispatched
  from a script does not reach xterm at all, and a `ClipboardEvent` dispatched
  straight at the paste sink skips the real keyboard entirely. Drive the real
  thing (`Input.dispatchKeyEvent` over CDP, `press_key` in the chrome-devtools
  MCP) and confirm the probe can see anything at all by sending a plain letter
  first. A probe that reports "no defect" without that control has reported
  nothing.
- **Say what the lower layer already received.** noVNC sends a modifier down to
  the guest the moment it is pressed and releases it only on keyup, so a paste
  that starts while the chord is held types chords rather than characters —
  under Ctrl an `m` is Return. `typeKeystrokes` releases the host's modifiers
  before the first character for exactly this reason.
- **Work the matrix, not one case:** platform × chord × modifiers held before
  the action. Ctrl+V does not paste on macOS, and xterm turns Ctrl with a
  letter into a control byte, so "works on my machine" covers one cell of six.
- **Never type part of a paste.** A character the keymap cannot produce changes
  what the rest means, and the newline after it still submits:
  `rm -rf /srv/данные` becomes `rm -rf /srv`. Refuse the whole paste and say so
  before anything is sent.
- **A fake with no keyboard state cannot show any of this.** `FakeRFB` in
  `VncTab.clipboard.test.tsx` tracks which modifiers the guest believes are
  down and records what it received, chords marked. Assert on that, not on a
  list of `sendKey` calls.

## Testing

- Tests live next to the code they cover (`SensitiveStringWidget.test.tsx`,
  `sensitive-fields.test.ts`). Co-locate; don't centralise.
- `apps/console/test/setup.ts` wires `@testing-library/jest-dom` and registers
  `afterEach(cleanup)` manually — vitest is **not** run with `globals: true`,
  so `expect`, `describe`, etc. must be imported explicitly.
- When you fix a subtle widget bug, write the test first. The
  `addSensitiveStringWidgets` suite is the model: small focused cases, one
  invariant per `it`, and a "pin broken behaviour" group for known gaps.

## CI

`test.yaml` runs `pnpm typecheck` + `pnpm test` on every push and PR.
`build.yaml` builds and pushes a multi-arch image to
`ghcr.io/<repo>` on `main` and `v*` tags. Don't add other workflows without a
clear reason — keep CI fast.

## What goes in a good PR here

- One feature or one fix per branch. Small enough that a human can review it
  in a few minutes without context.
- A title that follows the conventional-commit style already in use
  (`feat(console): …`, `fix(forms): …`, `fix(external-ips): …`).
- If you touched form logic, add or update tests.
- If you added a new application kind to the sidebar/marketplace, double-check
  that the generic path handles it instead of special-casing.
- Don't bundle drive-by reformatting with a behavioural change.
