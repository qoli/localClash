# Repository Guidelines

## Local Artifacts

Treat `.runtime/`, `generated/`, `bin/`, `subscription*.gob`, and `localclash-subscriptions.json` as local artifacts or secrets, not source.

## LuCI Project Relationship

`/Volumes/Data/Github/localclash-luci` is the sibling OpenWrt integration project. Keep ownership explicit: this repository owns subscriptions, Mihomo config rendering/testing, Mihomo runtime lifecycle, release manifests, and versioned runtime facts. The LuCI repository owns UI, package, ACL, OpenWrt takeover desired state, fw4/nft/policy-routing/DNS-hijack implementation, ownership markers, boot/hotplug reconciliation, and cross-module runtime/takeover transactions. Core must not execute `fw4`, `nft`, `uci`, or `ip rule`. Start future LuCI maintenance tasks from this core project so agents first verify the current Core facts contract and release compatibility before changing the LuCI layer.

## Mihomo Core Maintenance

The default target for localClash Mihomo maintenance is
`/Volumes/Data/Github/mihomo-smart-maintenance`
(`qoli/mihomo-smart-maintenance`).

Unless the user explicitly specifies another target, perform Mihomo source
updates, bug fixes, patch adaptation, contract testing and core distribution
maintenance in that repository. Read its `AGENTS.md` and
`Docs/MAINTENANCE.md` before starting.

Use these paths only for source inspection, historical comparison and
upstream provenance research:

- `/Volumes/Data/Github/mihomo-Meta`
- `/Volumes/Data/Github/mihomo-Alpha`

Follow these maintenance principles:

- The direct upstream is `vernesong/mihomo`, branch `Alpha`.
  MetaCubeX is transitive upstream. Verify repository URLs rather than
  trusting a remote named `upstream`.
- `Upstream.lock.json` owns the exact source pin. The patch series,
  registry, manifest and contracts own patch order, intent, integrity
  and required behavior. Keep their current values in those sources.
- For an authorized upstream update, resolve the latest direct Alpha HEAD
  to a full SHA. Compare source commits and common ancestors, including
  inherited MetaCubeX changes. A recent private patch or maintenance
  commit does not establish upstream freshness.
- Use the repository's maintenance tools and SOP for comparison, strict
  replay, affected-contract tests, shared-dependency review and essential
  builds before adopting a new pin.
- Preserve failures and establish responsibility through differential
  evidence. Proven upstream, environment or product-layer failures are
  tracked independently and do not by themselves require freezing the
  source pin. Investigate unexplained failures and demonstrated regressions.
- Preserve authorized behavior through routine compatibility adaptation.
  Prefer upstream-equivalent implementations and retire redundant patches
  while retaining independent contract tests. Present concrete choices
  before adopting changes that alter required user-visible behavior.
- Record source adoption, distribution validation, product acceptance and
  publication separately. Build or release success does not establish
  router acceptance. Use localClash's test Skill for affected integration
  acceptance and record the exact versions actually tested.
- Consume published Smart releases through localClash's existing catalog,
  checksum and provenance download flow. Perform publication, installation
  and live runtime changes within the user's authorized scope.

localClash owns subscriptions, node pools, config rendering/testing,
core selection, managed binary paths and runtime lifecycle. LuCI owns
OpenWrt takeover. Keep these responsibilities in their owning projects;
runtime selection and switching continue through localClash's product flow.

## Build, Test, and Development Commands

- `go test ./...`: run the full Go test suite.
- `go run . mcp`: start the MCP HTTP server.
- `go run . doctor` or `go run . doctor --json`: inspect local runtime prerequisites and generated config health.
- `go run . core download --dry-run`: verify Mihomo release asset selection without writing binaries.
- `go run . config render --json`: render `.runtime/mihomo/config.yaml` through the product flow using patch-registry intent, local subscriptions, and pack inputs.
- `go run . mihomo config-test --json`: run explicit `mihomo -t` validation and record the config hash attestation used by hot reload.
- `scripts/test-mcp-http.sh`: build this checkout and run its MCP doctor on an OS-assigned loopback port. Run it against an initialized test workspace (`LOCALCLASH_WORKDIR`). A passing result requires the overall doctor status to be `ok`. To inspect an already-running service, call `doctor` at that service's MCP endpoint.
- `scripts/test-mcp-cli.sh`: run the third-party MCP client compatibility smoke test.

## Coding Style & Naming Conventions

Use standard Go formatting: tabs via `gofmt`, short package names, and table-driven tests where practical. Keep command behavior explicit and deterministic; prefer typed structs and YAML parsing over ad hoc string manipulation. New MCP tools must include registry metadata, JSON input schema, safety level, server dispatch, and tests.

## Testing Guidelines

Place tests next to implementation as `*_test.go` files. Cover both success paths and safety/error boundaries, especially for config rendering, MCP inputs, filesystem writes, and secret-bearing local data. For Go code changes, run `go test ./...` before handoff. For runtime-facing changes, use `go run . doctor --json` in the relevant initialized runtime environment. Documentation-only changes do not require Go tests or runtime diagnostics.

## Commit & Pull Request Guidelines

Recent commits use short imperative subjects such as `Add MCP config plan render tool` and `Trim MCP product tool surface`. Follow that style, keep commits focused, and avoid mixing generated/runtime artifacts with source changes. PRs should describe behavior changes, list verification commands, call out safety-level changes for MCP tools, and include screenshots only for dashboard/UI-facing work.

## Agent-Specific Instructions

Use commands available directly in the current shell. For debugging, inspect relevant logs, config state, diagnostics, or MCP responses before changing code unless the root cause is already directly evident. For browser automation, prefer the existing ARC CDP endpoint at `http://localhost:9222` after a quick availability check.

For iStoreOS test planning or release acceptance, start with
[the test Skill](.codex/skills/localclash-istoreos-test/SKILL.md).
Select tests by change impact. Keep results with the evidence for the versions
actually tested.

QEMU acceptance uses one persistent iStoreOS router on the iMac 5K, reached
through the existing `imac-monterey` SSH alias. Its runtime is
`/Users/imac/localClash-test/.runtime/istoreos-qemu`, managed from this checkout
by `scripts/istoreos-test-env.sh`; the host implementation is
`scripts/istoreos-qemu-host.sh`. Reuse it and run tests sequentially;
do not create per-run VM clones, disk snapshots, LAN client VMs or WAN endpoint
VMs. Store all new acceptance reports, logs, downloads and screenshots on the
iMac under `/Users/imac/localClash-test/.runtime/istoreos-acceptance/<run-id>/`,
using the script's `evidence`, `evidence-append` or `host-exec` commands. Do not
stage acceptance files on Mac Studio. Local `.runtime/istoreos-qemu` contains
only connection metadata, including guest SSH trust and the management tunnel.
Use native iMac host processes or existing physical devices for external
oracles; mark a contract `NOT_RUN` when the single-router topology cannot
exercise it. Management SSH forwards do not provide a LAN or UDP data path.

## Durable Policy Constraints

Keep subscriptions as proxy inputs, patches as routing intent, and generated
intent/packs/YAML as derived artifacts. The local safety baseline cannot be
disabled. Preserve explicit DIRECT semantics and the default direct fallback
needed for game-accelerator coexistence. Do not rebuild the reserved custom-site
groups through patch builders; custom-site decisions are user-owned state
independent of template patches. Template reset must preserve that layer.
Validate configs through the isolated product config-test path; do not run
Mihomo validation against the live runtime directory or copy its cache.db.

Use code, schemas, templates, and workflows for implementation facts, published
releases for release facts, and run evidence for test results. Keep README
limited to user entry points and use the Skills for test and release procedures.
Do not recreate a parallel changelog or feature table.
