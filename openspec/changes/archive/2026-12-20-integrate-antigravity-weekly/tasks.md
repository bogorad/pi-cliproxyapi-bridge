# Tasks

## 1. Baseline and contributor integration

- [x] 1.1 Before importing #12, capture byte-for-byte successful usage v1 response fixtures from freshly confirmed `origin/main` (reviewed at `aa51d92` with #9) using fixed time and mocked upstream. Cover direct five-hour data including #9's omitted zero, project fallback, and an Antigravity base account error. Verify default and explicit v1 at the route return the same bytes from that baseline; record the base SHA. Do not generate the expected bytes from the feature branch.
- [x] 1.2 Integrate the reviewed #12 head (`c5e939c85c7e2cec63f941847f78b48a956884d6`) on the dedicated integration branch, without modifying its original commit. Use `git merge-base --is-ancestor` for both the recorded baseline and original PR head and `git log --graph --oneline` to verify ancestry; stop on unexpected conflicts or a moved input that invalidates the plan. No `main` update in apply; keep the maintainer fixes in separate named commits after the import.

## 2. Base safety and v2-only cache publication

- [x] 2.1 Restore the base-only Antigravity quota path and move weekly calls into the bounded pass after all base quota reads. Add a mixed-provider test with a stalled summary and a healthy later Claude or Codex account, including more than one eligible weekly account to prove the 2-second budget is total (use short test deadlines or a clock seam, with request ordering and cancellation synchronized by the mock). Assert both contracts serve the completed base, no further weekly request starts after the budget, and a late answer cannot mutate the published document.
- [x] 2.2 Reject a deadline-truncated base refresh before weekly reads, pace updates or fresh cache publication. With an early successful account and a later base call blocked until cancellation, assert 502, no weekly read, no partial cache entry or samples, and a successful subsequent retry. In a separate ordinary provider error case verify existing per-account handling remains intact.
- [x] 2.3 Carry weekly data with the base bytes and routing snapshot in the same usage cache entry; attach it to v2 only and keep the base account error visible. Compare no-header and explicit v1 HTTP bodies byte-for-byte against the fixed-clock baseline from 1.1 for all three base cases, with weekly success. Assert v2 on the same entry adds `seven-day` with the expected bucket rows and keeps the base groups/error; concurrent mixed-contract cold misses share calls and one set of samples. Refresh with no successful weekly summary and assert the former group cannot leak into the new v2 response. Document v2-only and optional weekly reporting, unchanged five-hour/fallback data and the meaning of absent weekly data in the README's contract/provider sections.

## 3. Weekly parsing and passthrough regressions

- [x] 3.1 Validate weekly timestamps with `time.RFC3339Nano` and use instant ordering among tied buckets. Table-test whole/fractional seconds, equivalent offsets, known versus unknown resets, omitted fraction with valid versus missing/malformed reset, explicit fraction with invalid reset, fraction clamping, and non-weekly exclusion. Assert the displayed fraction/reset pair is from one limiting bucket and README explains the aggregation and valid-reset rule.
- [x] 3.2 Add table-driven management passthrough tests for 403, 429, malformed JSON and weekly-empty summaries against both the direct five-hour path and the project fallback. Assert base groups stay identical and no optional error or weekly group is emitted. Verify the management `/api-call` path, matching auth index, fixed upstream POST URL, JSON content type, literal `Bearer $TOKEN$`, and both project/no-project bodies. Verify summary-only User-Agent default, blank fallback and trimmed override; align the README config table and summary troubleshooting with the tests. Replace fatal assertions in #12's affected HTTP handlers with request capture plus test-thread assertions, or `t.Errorf` followed by an explicit HTTP error and return; confirm failing handler assertions cannot appear solely as a transport error.

## 4. Stable weekly pace

- [x] 4.1 Track each unambiguous weekly bucket by stable upstream ID and attach the selected bucket's pace snapshot to the cached v2 weekly group. Test the same-reset Gemini/third-party switch (0.30 flat versus 0.90 → 0.60 → 0.20, 10 minutes apart): the group remains `seven-day` / `7d Weekly` and reports a 2.10/hour burn and about six minutes to exhaustion. Verify one sample per bucket per refresh, no aggregate series, no forecast for a newly limiting bucket with too little history or with invalid reset/missing/duplicate identity, and no borrowing from a later refresh. Verify legacy pace/reset cases still pass and document the limiting-bucket forecast in the README.

## 5. Combined integration gate

- [x] 5.1 On the combined tip, run `go vet ./...`, `go test -count=1 ./...`, `go test -race -count=1 ./...`, `./build.sh`, `git diff --check <baseline>...HEAD`, and `openspec validate integrate-antigravity-weekly --strict`. Record results with the imported and maintainer commit IDs, verify the diff is scoped, and obtain an independent review confirming all six findings from the #12 review are addressed. Stop for owner review after apply; publish neither the raw PR head nor any change to `main`. Delivery after archive must preserve ancestry; #11 and then #10 remain separate.

### Verification record

- Baseline `aa51d92`; v1 fixtures `37ccf2f`; original `c5e939c` preserved via `90f96d1`. Maintainer changes: `bd372a3`, `c68c2a6`, `708f80a`, `0229848`, `288df3b`, `7045c39`, `3c2e510`, `55c1025`.
- Independent GPT-6.2 Sol review: PASS on `55c1025`, all six findings resolved. The malformed-reset regression failed on `7045c39` and passed on `55c1025`.
- Post-review PASS: all commands in 5.1, including the plugin build. Diff scoped to weekly quota, associated cache and pace handling, tests, fixtures, and documentation. No live Google API or deployed plugin verification.
