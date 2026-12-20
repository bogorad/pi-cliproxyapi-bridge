# quota-pace Specification

## Purpose
Publish, per account quota window, how fast it is being spent (pace multiplier, burn per hour, exhaustion forecast), which account a client session is bound to, and the routing priority, weight and active tier, so clients can tell whether quota will last until reset.

## Requirements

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

### Requirement: Usage reports the session-bound account
When the `usage` request carries `session=<id>` and `model=<model>` query parameters, the bridge SHALL ask the host affinity lookup for that session and SHALL add `session: {status, authIndex}` to the contract v2 document, where `status` is the host's outcome (`bound`, `unbound`, `ambiguous`, `unsupported`). The binding SHALL only be reported to a client key that the host's usage records show was successfully served under that exact session identity within the last 24 hours, counted from that key's own latest request; another key's traffic SHALL NOT extend it. A session id carrying a host identity prefix (for example `codex:`) SHALL match only that identity; a bare id SHALL select the caller's one unexpired identity that reduces to it, and none when there are several. The host SHALL be asked about the selected exact identity. A selected identity without a known host prefix SHALL read as `unbound` without a host lookup, because the host expands a bare id across every prefix. For any other caller the status SHALL be `unbound` without a host lookup. An alias SHALL be resolved to its routed model whether or not `provider` is given, and every candidate provider SHALL be asked. Any explicit `ambiguous` answer, or bound answers naming different accounts, SHALL make the status `ambiguous`; the status SHALL be `bound` only when at least one candidate names an account and every other candidate is unbound or names the same account; a bound answer alongside a failed, unsupported or unrecognised answer SHALL be `unsupported` without an `authIndex`; with no bound answer `ambiguous` SHALL take precedence over `unbound`, and `unbound` over `unsupported`.

#### Scenario: Session bound to an account
- **WHEN** a client requests usage with a session id that the host has bound to auth index `abc`
- **THEN** the document contains `session.status = "bound"` and `session.authIndex = "abc"`

#### Scenario: Another key knows the session id
- **WHEN** a client key that never sent a request in a session asks for that session's binding
- **THEN** the document contains `session.status = "unbound"` and no `authIndex`

#### Scenario: Same suffix in another namespace
- **WHEN** key A was served under `codex:X`, key B under `claude:X`, and key B asks for `codex:X`
- **THEN** key B's document contains `session.status = "unbound"` and the host is not asked

#### Scenario: Observed identity without a prefix
- **WHEN** the key was served under a session id that carries no host identity prefix and asks for that session
- **THEN** the document contains `session.status = "unbound"` and the host is not asked

#### Scenario: Ownership expires per key
- **WHEN** key A's last request in a session is older than 24 hours while key B still uses the session
- **THEN** key A's document contains `session.status = "unbound"`

#### Scenario: Different accounts on two providers
- **WHEN** a concrete model is served by two providers and the session is bound to a different account on each
- **THEN** the document contains `session.status = "ambiguous"`

#### Scenario: One provider bound, another ambiguous
- **WHEN** the host answers `bound` to account `c-1` for one candidate provider and `ambiguous` for another
- **THEN** the document contains `session.status = "ambiguous"` and no `authIndex`

#### Scenario: One provider bound, another lookup failed
- **WHEN** the host answers `bound` for one candidate provider and the lookup for another fails
- **THEN** the document contains `session.status = "unsupported"` and no `authIndex`

#### Scenario: Shared cache stays shared
- **WHEN** two clients with different session ids request usage within the cache TTL
- **THEN** upstream quota is fetched once and only the `session` field differs between the two responses

### Requirement: Usage reports routing priority, weight and the active routing tier
For contract v2 every account SHALL carry `priority` (integer, 0 when unset), `weight` (integer, 1 when unset) and `routing: {active, share}`. Per provider, the active tier SHALL be the available accounts with the highest priority. An account SHALL be unavailable when disabled, or when the host reports it unavailable without a cooldown deadline; an account the host reports unavailable with a deadline SHALL be unavailable only until that deadline, compared with the time the document is served. When the request names a `model`, alias resolved and thinking suffix ignored, a provider with at least one credential registering that model SHALL consider only the credentials registering it, from the host's registrations read with the same refresh, a credential registering that model only when one of its registered ids equals the routed model case-insensitively (a `<provider>/` prefixed id is a different model); otherwise the tier SHALL be a provider-level estimate. Reading the registrations SHALL NOT delay or fail a v1 or v2 quota refresh beyond a short bound: when the host does not answer in time the document SHALL be built and cached without them, a late answer SHALL NOT change it, and at most one registration read SHALL be outstanding at a time. `active` SHALL be true exactly for the accounts of the active tier, and `share` SHALL be each active account's expected fraction of new requests: `weight / sum(weights)` under `weighted-round-robin`, `1/n` under `round-robin`, and 1 for the first account under `fill-first`. The document SHALL carry `routing: {strategy}` read from the host configuration (default `round-robin`). Priorities, weights, cooldowns and the strategy SHALL come from the same refresh as the cached quota document they are attached to; a refresh under an older configuration SHALL NOT change what a newer configuration serves.

#### Scenario: Higher priority wins
- **WHEN** codex accounts A (priority 100) and B (priority 50) are both available
- **THEN** A has `routing.active = true, share = 1` and B has `routing.active = false, share = 0`

#### Scenario: Top account unavailable
- **WHEN** account A (priority 100) is in cooldown and B (priority 50) is available
- **THEN** B is the active tier with `share = 1`

#### Scenario: Old configuration finishes last
- **WHEN** a refresh started under the previous configuration completes after the current configuration's refresh with different priorities
- **THEN** documents served under the current configuration keep the current refresh's priorities and active tier

#### Scenario: Cooldown deadline passes
- **WHEN** account A (priority 100) was reported unavailable with a cooldown deadline and the cached document is served after that deadline
- **THEN** A is the active tier again

#### Scenario: Registrations stall
- **WHEN** the host's registration read does not return while v1 and v2 quota are requested from cold caches
- **THEN** both are served within the bound, v2 with the provider-level estimate, and no further registration read is started until the stalled one returns

#### Scenario: Prefixed-only registration is a different model
- **WHEN** codex account A (priority 100) registers only `codex/gpt-6.2-terra`, account B (priority 10) registers `gpt-6.2-terra`, and the request names `model=gpt-6.2-terra`
- **THEN** B is the only active codex account, and for `model=codex/gpt-6.2-terra` A is

#### Scenario: Top account does not register the model
- **WHEN** codex account A (priority 100) does not register `gpt-6.2-terra`, account B (priority 50) does, and the request names `model=gpt-6.2-terra`
- **THEN** B has `routing.active = true, share = 1` and A has `routing.active = false`

#### Scenario: Weighted tie
- **WHEN** strategy is `weighted-round-robin` and two priority-100 accounts have weights 3 and 1
- **THEN** their shares are 0.75 and 0.25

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
