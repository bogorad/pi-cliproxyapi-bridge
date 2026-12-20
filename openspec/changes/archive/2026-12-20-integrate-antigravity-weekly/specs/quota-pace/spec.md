# Spec Delta

## ADDED Requirements

### Requirement: Antigravity weekly quota is optional and available only in contract v2
For each Antigravity account with usable weekly-summary data from the same refresh, usage contract v2 SHALL add one `seven-day` group labelled `7d Weekly` and retain the individual weekly buckets in `models[]`. A bucket is weekly when its window is `weekly`, or when its window is empty and its bucket ID ends in `-weekly` (ignoring case and surrounding whitespace). The group's remaining fraction SHALL be the least remaining fraction among usable weekly buckets. Among buckets tied for that fraction, the group SHALL use the earliest valid reset instant, preferring a valid reset to an unknown reset. The fraction and reset SHALL come from the selected bucket. Explicit fractions SHALL be clamped to `[0,1]`; an invalid reset SHALL be treated as unknown. An omitted fraction SHALL count as exhausted only when the bucket has a valid RFC 3339 reset timestamp; otherwise that bucket SHALL be ignored. Weekly data SHALL NOT replace the existing five-hour groups or suppress an account's five-hour read error. For identical completed base inputs, including the clock, successful default and explicit v1 bodies SHALL be byte-identical to the bridge without this change.

#### Scenario: Summary contains several quota windows
- **WHEN** an Antigravity account has a successful five-hour read and a summary with Gemini weekly at 0.30, third-party weekly at 0.60 and a non-weekly bucket at 0.10
- **THEN** v2 keeps the five-hour groups and adds one `seven-day` group at 0.30 with the Gemini bucket's reset and both weekly buckets in `models[]`; default and explicit v1 are unchanged

#### Scenario: Weekly is available while five-hour quota fails
- **WHEN** an Antigravity account's five-hour read and its applicable fallback fail without truncating the refresh, but its weekly summary succeeds
- **THEN** v2 shows the weekly group and retains the base account error; default and explicit v1 retain the exact pre-change error and groups with no weekly group

#### Scenario: Fractional seconds do not change reset ordering
- **WHEN** tied weekly buckets reset at `2026-12-17T11:47:45.100Z` and `2026-12-17T11:47:45Z`
- **THEN** the group uses the whole-second reset because it is earlier

#### Scenario: An omitted fraction requires valid reset evidence
- **WHEN** weekly buckets omit their fraction and one has a valid RFC 3339 reset while the others have missing or malformed resets
- **THEN** only the valid-reset bucket is represented as exhausted; if no usable buckets remain the weekly group is absent

#### Scenario: Reported fraction with an invalid reset
- **WHEN** a weekly bucket provides a fraction but its reset cannot be parsed
- **THEN** the bucket still contributes its fraction but carries no known reset and cannot supply weekly pace

### Requirement: Optional weekly reads cannot compromise base quota freshness
The bridge SHALL complete existing base quota reads for all providers before attempting optional weekly enrichment, with no deduction from the base phase's deadline. Weekly reads SHALL share a separate, bounded budget for the entire enrichment phase. For a failed, denied, throttled, malformed, empty, timed-out, or skipped summary, the bridge SHALL omit that account's weekly group without altering its base data or turning a completed base refresh into a failure. The bridge SHALL publish weekly data and its pace only with the base refresh that produced them; older data and late results SHALL NOT fill omissions or alter a published response. When the base phase is canceled or runs out of time before completing, the bridge SHALL treat the refresh as failed, not publish or cache it as fresh, and leave the next cache miss eligible to retry. Completed per-account upstream failures outside base truncation SHALL still be reported per account.

#### Scenario: A weekly summary stalls after the other providers succeed
- **WHEN** an Antigravity credential precedes a healthy Claude or Codex credential in the source list and the weekly summary stalls
- **THEN** the later credential's base quota is fetched successfully before enrichment, and both contracts serve the completed base data within the bounded enrichment delay without the stalled weekly group

#### Scenario: The project fallback works but weekly data is unavailable
- **WHEN** the Antigravity model read has no usable data, the project five-hour fallback succeeds, and the weekly summary returns 403, 429, malformed data, or no usable weekly bucket
- **THEN** both contracts keep the same five-hour fallback groups without adding an error or a weekly group

#### Scenario: Base quota refresh is truncated
- **WHEN** the base-phase deadline expires with quota reads unfinished
- **THEN** the refresh fails, no partial result is served or cached as fresh, no weekly read starts, and the next cache miss can retry the base refresh

#### Scenario: Weekly data belongs to its own refresh
- **WHEN** default v1, explicit v1 and v2 share a successful refresh, and a later refresh has no usable weekly result
- **THEN** the first v2 response has only the weekly result from the shared refresh, v1 never includes it, and v2 on the later refresh does not reuse it, even if a late response arrives

## MODIFIED Requirements

### Requirement: Quota history is sampled per account window
The bridge SHALL record a `(time, remainingFraction, resetTime)` sample for every quota group of every supported account each time it fetches quota from upstream, keyed by `(authIndex, group id)`, and SHALL keep samples no older than the configured lookback (default 60 minutes) in memory. For the Antigravity `seven-day` group, the bridge SHALL instead record each observed usable weekly bucket separately, keyed by the account and a stable bucket identity. It SHALL NOT record an aggregate sample or mix buckets when an identity is missing or ambiguous.

#### Scenario: Samples accumulate across refreshes
- **WHEN** the bridge refreshes quota three times, 2 minutes apart, for an account with a `five-hour` group
- **THEN** that group has three samples in its history

#### Scenario: Concurrent polls sample once
- **WHEN** two clients miss the usage cache at the same moment
- **THEN** upstream quota is fetched once and each group gains one sample

#### Scenario: Window reset clears history
- **WHEN** a new sample's `resetTime` differs from the previous sample's by more than 60 seconds, or its remaining fraction is higher than the previous sample's by more than 0.02
- **THEN** the history for that group is cleared and starts from the new sample

#### Scenario: Non-limiting weekly buckets are tracked independently
- **WHEN** a refresh observes two usable weekly buckets with distinct stable identities and only one supplies the displayed minimum
- **THEN** each identity gains its own sample and the aggregate `seven-day` key gains none

### Requirement: Pace is published for windows with enough history
For contract v2 the bridge SHALL add a `pace` object to every quota group whose history spans at least 15 minutes, holds at least 3 samples, and has a known reset time. The object SHALL contain `multiplier` (burn rate divided by `remaining / timeToReset`), `burnPerHour` (fraction of the window spent per hour), `exhaustAt` (RFC 3339 projection, omitted when the burn rate is not positive) and `sampleMinutes`. Burn rate SHALL be the least-squares slope of remaining fraction over time. For Antigravity `seven-day`, the bridge SHALL use only the selected bucket's own history through the refresh supplying the displayed fraction and reset. The bridge SHALL omit weekly `pace` when this bucket has no unambiguous stable identity, no valid reset, or insufficient history, even if another bucket has enough samples.

#### Scenario: Burning twice the sustainable rate
- **WHEN** a group has 0.40 remaining, resets in 4 hours, and its history shows 0.20 spent per hour
- **THEN** `pace.multiplier` is 2.0, `pace.burnPerHour` is 0.20 and `pace.exhaustAt` is 2 hours from now

#### Scenario: No consumption
- **WHEN** the remaining fraction did not change over the history
- **THEN** `pace.multiplier` is 0 and `pace.exhaustAt` is absent

#### Scenario: Too little history
- **WHEN** a group has samples spanning only 10 minutes
- **THEN** the group carries no `pace` field

#### Scenario: Contract v1 is unchanged
- **WHEN** a client requests the usage document with contract v1
- **THEN** the response contains no `pace` fields and is byte-identical to the response without this feature

#### Scenario: The limiting weekly bucket changes at the same reset
- **WHEN** Gemini stays at 0.30 and a third-party bucket with the same future reset goes from 0.90 to 0.60 to 0.20 across three observations 10 minutes apart
- **THEN** the third response still uses `seven-day` and reports the third-party fraction and reset with that bucket's burn of 2.10 per hour (exhaustion in about 6 minutes), not the mixed-group slope

#### Scenario: A newly limiting bucket has too little history
- **WHEN** a new weekly bucket becomes the limiter with only one sample and the previously limiting bucket had enough history at the same reset
- **THEN** the `seven-day` group shows the new limiter's fraction and reset without `pace`
