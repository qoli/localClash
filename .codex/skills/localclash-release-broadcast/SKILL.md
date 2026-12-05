---
name: localclash-release-broadcast
description: Verify localClash Core, LuCI and Mihomo Smart releases, track announced Smart commits, and prepare X.com cards and Telegram updates from final delivered changes.
---

# localClash Release and Broadcast

Work from the Core root. Inspect both repositories' `git status --short --branch`;
preserve unrelated edits and use the current checkout. Core and LuCI have
separate release channels. Updating Core or its source lock alone does not
require publishing LuCI.
Mihomo Smart has an independent release channel in `qoli/mihomo-smart-maintenance`;
its announcements track full commits rather than the Core/LuCI version counters.

## Version Contract

Core and LuCI public versions use `x.y`, two integer components. Keep `x` and increment `y`
for each new delivery; `0.99 -> 0.100` is valid. Change size does not introduce
a third component or automatically increment the major number. Repeating,
recovering, or announcing the same delivery keeps its chosen version.

- Core migrated `v0.1.104 -> v0.105`; subsequent releases are `v0.106`,
  `v0.107`, and so on. `version.go` remains `dev` in source; release builds
  inject the exact tag into the binary and manifest.
- LuCI migrated `v0.1.0-87 -> v0.88`; subsequent releases are `v0.89`,
  `v0.90`, and so on. Set
  `PKG_VERSION` to the two-part public version and `PKG_RELEASE` to `1` for
  a new delivery. Public tags are `v<PKG_VERSION>`; IPK/APK keep their normal
  package revision suffixes. Do not publish another public release just by
  incrementing `PKG_RELEASE` under an existing public version.
- Preserve published legacy tags and their download URLs. Historical manual
  recovery, changelog parsing, cursors, and offline Core locks must still
  accept the old formats; new tag creation uses the two-part contract.
- Core and LuCI advance independently. Core-only authorization does not
  require a LuCI version bump, package publication, or offline Core lock update.

This project uses its native GitHub Actions tag workflow. There is currently
no `.new-version.env`; do not initialize or migrate the general new-version
runner as an incidental release step.

## Core Release Procedure

Review all source changes since the latest official Core release and complete
affected acceptance or evidence reuse before publication. Prepare release notes
from the [delivered changes](#announcement-content-review), tested scope, and
remaining failures. Commit the reviewed source in the current checkout, then use:

```bash
scripts/trigger-github-release.sh v0.105 --create-tag --watch
```

Use the actual chosen version in that example. The helper creates an annotated
tag at HEAD and pushes it; the Release workflow tests and builds that exact tag.
Use dispatch mode only to recover an existing unpublished tag. Never move a
public tag or replace published assets. Verify workflow success, remote tag
commit, binary versions/build provenance, the exact seven owned assets,
manifest URLs and SHA-256 values, and packaged policy/rule sources. Prepare
announcements only after verifying the release. X and Telegram publication
require their own explicit authorization below.

## Release Facts and Acceptance

Before latest-version claims, inspect `gh release list --limit 8` in the
owning repository and `gh release view <tag>` for assets/time/URL. For LuCI,
also inspect `gh run list --workflow Release --limit 5` and `gh run view <run-id>`;
a Release page alone does not prove workflow checks passed.

For affected functionality, follow the [test Skill](../localclash-istoreos-test/SKILL.md):
select by change impact, verify reusable run evidence, preserve actual tested
versions, and report failures, retests, and risk. CI, host tests, package
integrity, and archive checks do not substitute for selected QEMU external
oracles. ARM hardware is not a mandatory release gate; x86 QEMU or an ARM
build does not establish ARM runtime acceptance.

Publishing, pushing tags, and sending announcements require the user's
authorization for those actions. Carry existing authorization through its
clear scope; do not add a second approval merely for a required step.

## LuCI Release Procedure

Use sibling `../localclash-luci`. Its workflows/scripts define build details:

- `.github/workflows/ci.yml` validates PR/main candidates without publishing.
- `.github/workflows/release.yml` rebuilds and validates the exact tag before
  publication; tag is the release entrypoint.
- `scripts/build-release-assets.sh <tag>` and `scripts/verify-release-assets.sh <tag>`
  build/check the complete set. Use `SOURCE_DATE_EPOCH` from the reviewed commit.
- `scripts/generate-release-notes.py` generates user guidance from tag/Makefile;
  do not hand-copy versioned URLs into workflows.

1. Review the current version commit, `openwrt/luci-app-localclash/Makefile`
   `PKG_VERSION`/`PKG_RELEASE`, recent releases, and successful main CI.
   New tags must be `v<PKG_VERSION>` and point to the reviewed commit;
   `scripts/generate-release-notes.py --print-tag` derives the expected tag.
   Legacy three-part package versions retain `v<PKG_VERSION>-<PKG_RELEASE>`
   only for historical recovery.
2. Complete affected QEMU acceptance, evidence reuse review, defect disposition,
   and G99 risk summary before pushing a release tag. If source/assets changed,
   reassess affected evidence rather than automatically rerunning all.
3. With publication authorization, create/push the immutable tag; wait for
   the `Release` workflow. A manual rerun for an unpublished tag must still
   check out and validate that exact reviewed tag.
4. Verify workflow success, non-draft/non-prerelease Release, remote tag commit,
   exact asset set, SHA-256 sidecars, and correspondence to the acceptance candidate.
5. Inspect both offline archives with `--info`, `--list`, `--check` and
   `--noexec` without installing. These establish archive integrity/contents,
   not router runtime compatibility.

LuCI's eight owned assets are IPK + SHA-256, APK + SHA-256, and x86_64/aarch64
iStore `.run` bundles + SHA-256. There are no dnsqualify assets.
Core releases carry their own binaries/base assets/manifest/checksums.
Ordinary LuCI packages do not embed Core; offline bundles pin it explicitly.

Never bypass failed CI with `gh release create`, `gh release upload`,
`--clobber`, or locally rebuilt substitutes. Do not move/rebind public tags
or overwrite public releases. Correct a bad public package by advancing the
second public-version component and publishing a new tag through the workflow.

### Offline Bundle Contract

Only change `release/core-release.json` when an offline bundle needs another
Core. Pin an exact tag, official manifest URL, and manifest SHA-256; no
`latest`, mirrors, or unverified URL. `scripts/resolve-core-release.py`
validates tag, repository, Linux amd64/arm64 binaries, and base assets.
`release/makeself-release.json` similarly pins Makeself's version, official
URL, and SHA-256; validate an upgrade separately on both archive architectures.

The `.run` installer targets iStoreOS/opkg, not APK systems. It verifies root,
architecture, required commands, checksums, and base-file completeness.
It does not access the network, run `opkg update`, choose latest, or fall back
to downloads. Official policy/rule files update atomically per file; extra
user files remain. Installation does not configure subscriptions, routing
intent, runtime, or takeover. `dist/` and `.build/` stay untracked.

## Announcement Content Review

Announce the user-visible difference between the last announced delivery and
the selected final delivery. Commit messages, task descriptions, intermediate
test reports, existing Release prose and earlier drafts are leads for review;
they do not establish that a feature survived into the shipped product.

Resolve the owning repository's baseline and target to exact commits. Use the
platform's last announced Core/LuCI tag or Smart maintenance commit as the
announcement baseline. During release preparation, review the final candidate;
reconcile the draft with the actual published commit before announcing it.
A missing baseline remains an explicit gap in the working notes, not permission
to describe all historical additions as new.

Read the endpoint diff (`git diff <base> <target> -- <owning paths>`) and the
relevant source/configuration at the target (`git show <target>:<path>`).
Use intervening history to explain later revisions, including deletion or
replacement without a `revert` commit. For Smart, inspect the active series,
registry and distribution inputs: a tracked `Candidates/` snapshot, retired
patch or experimental test can remain in the repository without being shipped.

- Added then deleted, reverted or withdrawn before shipping, absent at both
  compared endpoints: omit it. An experiment that never shipped is not a new feature or a user-facing
  removal announcement.
- Present in the baseline and removed in the final delivery: describe the
  actual removal or migration when it affects users; never list it as an addition.
- Partially retained, replaced or narrowed: describe only the final behavior
  and its actual availability conditions. Do not combine incompatible stages
  into a larger capability that no delivered version provides.
- A patch retired because upstream now provides equivalent behavior: distinguish
  the implementation change from removal of the user-facing feature.

Each proposed bullet must be supported by the final product path/configuration
and the applicable evidence for that delivery. An older candidate's passing
test does not establish final-version acceptance. For withdrawn or disputed
items, retain the final source anchors and exclusion reason in ignored working
notes under `telegram/out/`; keep implementation facts and test scope distinct.

Write `release-notes.md` and X text only from this reviewed set of claims. Review
the final card, summary and Telegram boilerplate against the same facts. The
renderer formats approved wording; it must not infer capabilities from keywords
or restore canned descriptions from earlier announcements.

## Announcement Input and X Card

### Mihomo Smart source tracking

For Smart announcements, inspect the published releases of
`qoli/mihomo-smart-maintenance`, including Alpha prereleases. Use the selected
release's `release.json`, not the maintenance checkout's current HEAD or current
`Upstream.lock.json`. Verify its SHA-256 against the published asset digest and
`checksums.txt`, and resolve the release tag to its full maintenance commit.
The tag must match `release.json.maintenance_commit`; `upstream_commit` identifies
the direct `vernesong/mihomo` source, while `manifest_sha256` identifies the patch
inputs. The upstream SHA alone misses changes to the maintained patches.

Compare the selected full `maintenance_commit` with the last successful Smart
announcement for each platform: Telegram stores `last_announced.smart` in
`telegram/broadcast-state.json`; X stores `smart_release` in its verified post
receipts in `x/broadcast-state.json`. The identity includes tag, full maintenance
and upstream commits, patch manifest SHA-256, and the downloaded `release.json`
SHA-256. Missing/null Smart state means no recorded baseline; do not invent one
from Core/LuCI versions or mark the current release announced during migration.

Review the final maintenance tree difference from that platform's recorded
commit to the selected published commit under the content rules above. Also
compare upstream commits when they differ. Hashes have no numeric order; a new
maintenance commit can contain an announcement-worthy patch change with the same upstream SHA. Keep
published release facts, source changes and product acceptance distinct.

Add a `### Mihomo Smart <release-tag>` block with `Changes:` and the canonical
GitHub `Release:` link. Supply the same verified file via `--smart-release
telegram/out/<delivery>/release.json` to the card, X publisher and Telegram
generator. All three retain existing Core/LuCI-only inputs. Smart may be announced
on its own; `--channel smart` renders its card without requiring Core/LuCI rows.
For a cumulative input, Telegram considers only its newest Smart block; older
Smart blocks remain history, not additional pending deliveries.

The card shows short maintenance/upstream SHAs; Telegram includes the full SHAs.
X text must include the exact Smart Release URL. Previewing never advances the
tracked commits. A successful Telegram send or verified X post records the
identity; an uncertain/failed send does not. Existing X status recovery uses the
same `--smart-release` file and verifies that post before recording it.

### Core/LuCI input and shared rendering

Prepare `telegram/out/release-notes.md` for the current announcement in Traditional
Chinese, using verified GitHub releases and test evidence. The X card needs
`| localClash Core | <tag> |` and `| localclash-luci | <tag> |` rows with the
verified latest tags. For each announcement date, add a `## YYYY-MM-DD` section
(newest first), a `### localClash Core v…` or `### localclash-luci v…` heading for
each included release, a `Changes:` bullet list, and `Release:` followed on the
next line by the Markdown release link. Keep this input out of Git.

```bash
python3 -m unittest scripts/test_release_broadcast.py
scripts/x-release-card.py --changelog telegram/out/release-notes.md --channel core
# Or --channel luci; omit only when all latest-date blocks are intended.
scripts/x-release-card.py --changelog telegram/out/release-notes.md --channel smart \
  --smart-release telegram/out/<delivery>/release.json
```

Inspect `telegram/out/localclash-x-release-card.png` before drafting a post.
Use the renderer's fixed dark technical style; only changelog content belongs
on the card, without Telegram fixed top, product introduction, or filler.
Keep generated HTML/PNG under ignored `telegram/out/`. `--html-only` permits style iteration.

Rendering/publishing reuses Arc's existing persistent CDP context at
`http://localhost:9222`. Fail explicitly if dependencies/context are missing;
do not reuse a stale image or create an isolated browser context/Arc window.
Close only the temporary tab, never the connected Arc browser.

## X Publication and Uncertain Submission

Write reviewed text to ignored `telegram/out/x-post.txt`, then validate:

```bash
scripts/x-post.py \
  --account @llqoli \
  --text-file telegram/out/x-post.txt \
  --image telegram/out/localclash-x-release-card.png
# For a Smart announcement, also pass --smart-release telegram/out/<delivery>/release.json.
```

With explicit X publication authorization, run those inputs once with `--publish`.
The publisher verifies account, one image, actual composer text, CreateTweet
response, resulting status, and durable duplicate state. Do not bypass failure
with manual publishing or automatically retry an unknown submission.

If creation returned a status URL but verification failed, inspect that exact
status read-only. Only after account, text, resolved links and image match,
run the same inputs with `--verify-existing-status <status-url>` to record
the existing post without resubmitting. Failed verification leaves state unchanged.
`x/broadcast-state.json` is tracked verified publication state.

## Telegram

```bash
scripts/telegram-channel-update.py --changelog telegram/out/release-notes.md --dry-run --no-write
# For a Smart announcement, also pass --smart-release telegram/out/<delivery>/release.json.
```

The generator reads the supplied `--changelog` input, `telegram/top.md`, and tracked
`telegram/broadcast-state.json`. It selects only blocks newer than the
Core/LuCI version cursors and Smart maintenance commit; no unannounced blocks must
fail rather than repost.
`--dry-run` alone writes the ignored Markdown preview.

With explicit Telegram authorization, run the same command without
`--dry-run --no-write` for `@RonnieAppsChannel` and the default X card. With an
image, the complete post must fit the 1024-character caption limit; shorten
it, do not split image/text. Use `--no-image` or another `--chat-id` only when requested.
After successful posting, preserve the tracked cursor update with broadcast changes.

Token lookup is `TELEGRAM_BOT_TOKEN`, `telegram/.token`, then the existing
Syncnext token at `/Volumes/Data/Github/SyncnextProjects/Syncnext/telegram/.token`.
Never print tokens. Never stage `telegram/changelog.md`, `telegram/.token`,
`telegram/out/`, or `telegram/sent/`. Keep both broadcast-state JSON files tracked.

Before handoff, run `git diff --check` and verify generated files are ignored:

```bash
git check-ignore -v telegram/changelog.md telegram/.token telegram/out/release-notes.md telegram/sent/example.json
```
