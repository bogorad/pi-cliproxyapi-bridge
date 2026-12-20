# Proposal

## Why

Antigravity's existing usage groups show rolling five-hour limits but not the weekly allowance, so clients cannot distinguish a short-window limit from a depleted weekly bucket. PR #12 supplies weekly data, but its original integration can change v1 bytes, starve unrelated quota reads, and forecast from mixed buckets.

## What Changes

- Integrate `abix5/pi-cliproxyapi-bridge#12` with its original commit(s) intact, followed by separate maintainer fixes. Review the combined result before updating `main`; handle #11 and then #10 as separate changes afterward.
- Add an optional Antigravity `seven-day` (`7d Weekly`) group to usage contract v2 only. Preserve the individual weekly buckets and report the remaining fraction and reset of the limiting bucket. Keep the existing five-hour model read and project fallback authoritative.
- Keep successful default and explicit v1 bodies byte-identical to current `origin/main` for identical inputs, including the legacy groups and account error. Cache v2 weekly data only with the base refresh that produced it.
- Run weekly enrichment after all base quota reads with a short, separate budget. Optional failures omit weekly data, and a deadline-truncated base refresh is never cached as fresh.
- Base the weekly pace forecast only on the bucket supplying the displayed weekly fraction and reset. Validate reset timestamps before interpreting omitted usage as exhaustion.

## Capabilities

### New Capabilities

None.

### Modified Capabilities

- `quota-pace`: specify optional Antigravity weekly quota on v2, cache and deadline isolation, and per-bucket weekly history and pace.

## Impact

- Bridge usage builder, shared usage cache metadata and v2 rendering, pace history, Antigravity summary configuration, Go tests, and `README.md`.
- One extra best-effort management passthrough call per attempted Antigravity account per usage refresh; no new dependencies, routes, ABI changes, or client changes.
- No changes to alias behavior, session or routing rules, other providers' quota calculations, or the scope of PRs #11/#10. This proposal does not authorize implementation, publishing, or deployment.
