# pi-bridge

A native CLIProxyAPI plugin that lets the Pi `pi-cliproxyapi` extension read
cached provider quota using **the same ordinary API key it already uses for
model calls** — no second key, no extra container.

This deployment fork keeps `ModelRouter` disabled. It reports quota and
model metadata while CLIProxyAPI handles inference routing. Build from
this branch to retain OpenCode Go, Meta, Codex plan reporting and fallback
to the last good base quota.

## Why resource routes

CLIProxyAPI plugins can register two kinds of routes:

| Kind | Mounted under | Authentication |
| --- | --- | --- |
| `ManagementRoute` | `/v0/management/` | Always requires the **CPA Management Key** |
| `ResourceRoute` | `/v0/resource/plugins/<id>/` | **Not** management-authenticated |

Giving Pi the CPA Management Key would hand every model client full
administrative access. So `pi-bridge` registers **resource routes** and performs
its own authentication against an explicit allow-list of ordinary API keys.

## Endpoints

Both are served under `/v0/resource/plugins/pi-bridge/` and take the normal
CLIProxyAPI API key:

```http
GET /v0/resource/plugins/pi-bridge/capabilities
GET /v0/resource/plugins/pi-bridge/usage
GET /v0/resource/plugins/pi-bridge/usage?refresh=1
GET /v0/resource/plugins/pi-bridge/well-known
Authorization: Bearer <ordinary CLIProxyAPI API key>
```

## Caching and rate limits

The plugin is the only component that calls the providers' quota endpoints, and
those endpoints are rate limited per account. Its cache is therefore what keeps
those limits satisfied, and clients are expected to poll the plugin freely
instead of reaching further upstream.

| Layer | Default | Purpose |
| --- | --- | --- |
| plugin `usage` | 120 s | the only thing that talks to providers |
| plugin `capabilities` | 300 s | the catalogue changes rarely |
| Pi extension | 15 s | re-reads the plugin; never reaches providers |

Raise `usage_ttl_seconds` if a provider tightens its limits; lowering it below
about a minute is not advisable.

## Model metadata

`well-known` serves the model catalogue. Metadata for each model is resolved
in order:

| Source | Notes |
| --- | --- |
| `model_overrides` | hand-written, wins outright, applied field by field |
| CPA Manager Plus | operator-curated prices; needs its admin key |
| models.dev | via `model_aliases` when the proxy id differs |
| defaults | 128k/16k, reported as `metadataSource: "default"` |

Where several providers publish the same id, the model's own vendor wins; with
no vendor entry, the metadata most hosts agree on wins. Ties break on provider
name so the same model never changes limits between restarts.

Every model reports `metadataSource`, and contract v2 lists `unmatchedIds`, so
it is visible which models still need an alias or override. Each model also
reports `input` — the modalities it accepts (`["text"]`, or `["text","image"]`
for vision models) — taken from models.dev's `modalities.inputs`; the field is
omitted for models the catalogue does not know.

```yaml
      advanced: |
        {"model_aliases":   {"house-model": "gpt-5.6-sol"},
         "model_overrides": {"custom-llm": {"context_window": 262144}}}
```

The CPAM admin key is read from `/CLIProxyAPI/cpam-admin-key` or
`$CPAM_ADMIN_KEY`. It is deliberately not a config field: a plugin cannot
rewrite `config.yaml`, so anything typed into the panel would stay there in
clear text.

The same routes are also served under a `/dev/` prefix, which is how they were
addressed while the plugin was in testing. They remain for older clients and
will be dropped once none are left.

Plus the unauthenticated management UI page:

```http
GET /v0/resource/plugins/pi-bridge/panel
```

## Response contract

The response shape is negotiated with a request header, so the plugin can
replace the sidecar without touching the client first.

| Request | Response |
| --- | --- |
| no header | contract v1 |
| `X-Pi-Contract: 1` | contract v1 |
| `X-Pi-Contract: 2` | contract v2 |
| `X-Pi-Contract: 99` | contract v2 (newest available) |

**v1** is the `/api/usage` document the sidecar serves, field for field, so an
unmigrated client sees no change.

**v2** adds a `cache` section (`updatedAt`, `stale`, `ttlMs`) and a `client`
section (`keyHint`). Starting with this fork's 0.13.0, request v2 for the
Antigravity `seven-day` group. Both contracts share one refresh. The v1
response keeps the upstream base groups.

After a temporary quota failure (HTTP 408, 429, 5xx or a request timeout),
v2 can include an account's last successful base reading in `lastGood`.
The live response keeps its error and empty base groups.

```json
{
  "provider": "codex",
  "error": "provider API failed: 429",
  "groups": [],
  "lastGood": {
    "observedAt": "2026-12-20T12:00:00Z",
    "groups": [{"id": "primary-window", "remainingFraction": 0.72,
                "resetTime": "2026-12-24T00:00:00Z"}]
  }
}
```

Use `groups` for current decisions. Clients that opt into history choose
their own age limit from `observedAt` (UTC RFC 3339). Repeated failures
preserve that timestamp. Historical groups have no pace forecast. The
bridge checks age and reset times on every response, including cache hits,
and omits `lastGood` when no groups remain. Antigravity's optional weekly
summary is independent. A fresh weekly group can still appear in live
`groups` during a base failure. Weekly summaries never enter history.

History stays in memory, with one base reading per account and configuration.
The key includes the Antigravity project or Codex workspace when supplied.
The bridge stores a digest of the account field because it can contain an
API key. An auth index alone cannot establish identity. Removed, replaced,
disabled or ambiguous accounts lose their history. An Antigravity project
401 or 403 clears history even if the model request was rate limited.

An empty successful response cannot replace a confirmed reading or advance
its timestamp. Explicit zeros count. An omitted Antigravity fraction needs
a valid reset time to count as exhausted. As models reset, the bridge
removes them from history and recomputes the minimum remaining fraction
and earliest reset from the surviving models. Contract v1 is unchanged.

The 60-second base deadline covers the base providers, including OpenCode Go.
Native Codex and Claude key reads run afterward with their own 10-second budget
(see below). An individual provider timeout allows fallback. If the base
refresh times out, the bridge returns HTTP 502 and discards the partial results
before updating quota history or requesting weekly summaries.

`usage` on v2 also carries `models`: per-provider, per-model token totals
(`input`, `output`, `reasoning`, `cached`, `total`) collected from the proxy's
`usage.handle` records. The totals count up from plugin load, so a client diffs
two snapshots to get usage over a period, the same way it diffs request counters.
The field is left out until the first record arrives.

Each account on v2 also carries `tokens`: model id to cumulative `total` tokens
for that credential since plugin load, counted the same way as `models`. The
field is left out until the account has token usage.

On v2, Codex accounts can include `planType`. The bridge reads
`id_token.plan_type` from the existing management `auth-files` response.
These identifiers match the [Codex plan parser](https://github.com/openai/codex/blob/ad29dc197acc3e38c27f01969b6826214825e188/codex-rs/protocol/src/auth.rs#L74-L81)
and [subscription labels](https://github.com/openai/codex/blob/ad29dc197acc3e38c27f01969b6826214825e188/codex-rs/tui/src/subscription.rs#L16-L19).

| ChatGPT subscription | `planType` |
| --- | --- |
| Plus | `plus` |
| Pro 100 | `prolite` |
| Pro 200 | `pro` |
| Pro 500 | `promax` |

Claude `planType` is contract v2 only. The bridge downloads the account's
management auth file and reads its `organization_type` and `rate_limit_tier`
fields. CLIProxyAPI writes these fields into Claude auth files from the
Anthropic OAuth token response or profile starting with v8.1.12. Older auth
files without these fields produce no `planType`. The values `claude_pro`,
`default_claude_max_5x` and `default_claude_max_20x` map to `pro`, `max5x` and
`max20x`.

Other Codex plans, unknown Claude tiers, missing or malformed metadata and
other providers omit the field. Other token metadata stays private. The plan
does not affect routing, account weights or quota calculations.

`usage` on v2 adds a `pace` object to every quota group with enough history:

```json
{ "id": "five-hour", "remainingFraction": 0.40, "resetTime": "2026-11-30T16:00:00Z",
  "pace": { "multiplier": 2.0, "burnPerHour": 0.2,
            "exhaustAt": "2026-11-30T14:00:00Z", "sampleMinutes": 30 } }
```

- `multiplier` is the burn rate divided by the rate that would use up exactly
  the remaining quota at `resetTime`: `1.0` lasts exactly, `2.0` runs out
  halfway, below `1.0` the window outlasts its reset. `0` when nothing is being
  spent or nothing is left.
- `burnPerHour` is the fraction of the window spent per hour, the least-squares
  slope over the history (providers round to whole percents, so a two-point
  difference would jitter).
- `exhaustAt` projects when the window runs out at this rate; omitted when
  nothing is being spent.
- `sampleMinutes` is how much history the estimate rests on.

The plugin records one sample per window on every upstream refresh (so roughly
every `usage_ttl_seconds` while anyone polls) and keeps `pace_lookback_minutes`
of them in memory. A group carries `pace` once its history spans
`pace_min_minutes`, holds at least 3 samples and has a known `resetTime`. A
reset time moving by more than 60 s, or the remaining fraction rising by more
than 0.02, starts a new window. History does not survive a host restart.

`usage` on v2 also reports the account a client session is bound to when the
request carries `session=<id>` and `model=<model>` (optionally `provider=`):

```json
"session": { "status": "bound", "authIndex": "abc123" }
```

`status` is the host's affinity outcome — `bound`, `unbound`, `ambiguous` or
`unsupported` — and `authIndex` matches an account in the same document.

A binding is only shown to the client key that used the session. The host's
affinity lookup knows nothing about callers, so the plugin keeps its own record
from the usage events it receives (client key, exact session identity, provider
and model of every successfully served request; bounded). A key keeps access for
24 hours after its own last request in the session; another key's traffic does
not extend it, and failed requests grant nothing. A session the calling key has
not been served under reads as `unbound` and the host is not asked. A client
therefore sees its binding once its first request in the session has completed.

Identities are exact: `codex:X` and `claude:X` are different sessions even
though they share a suffix. A `session` value with a host prefix must match an
identity the key used; a bare value picks the key's one identity with that
suffix and reads as `unbound` when the key used several. The host is asked about
the identity picked. An identity the key was served under without a host
prefix reads as `unbound` and the host is not asked: the host looks a bare id up
under every prefix and does not say which one matched.

The host keys bindings by provider and model. A family alias is resolved to the
model it routes to, with or without `provider`. Without `provider` the plugin
asks every provider that registers the model, plus any the session was seen on,
and reports `bound` only when one account is named and every other provider is
`unbound` or names the same account. Different accounts, or an explicit
`ambiguous` from any provider, are `ambiguous`; a bound answer next to a failed
or `unsupported` lookup is `unsupported`, because the missing answer could name
another account. `provider` narrows the lookup to that provider. The lookup is made
per request outside the shared cache, so any number of sessions still share one
upstream quota fetch, and concurrent polls that miss the cache share one fetch
too.

`usage` on v2 also tells which account new requests go to. Every account carries
`priority` (0 when unset), `weight` (1 when unset) and `routing`, and the
document carries the host's strategy:

```json
"routing": { "strategy": "round-robin" },
"accounts": [
  { "authIndex": "abc123", "priority": 100, "weight": 1,
    "routing": { "active": true, "share": 1 } },
  { "authIndex": "def456", "priority": 50, "weight": 1,
    "routing": { "active": false, "share": 0 } } ]
```

Like the host's selector, per provider only the available accounts with the
highest priority are `active`. Disabled accounts never are. An unavailable
account with a cooldown deadline (`next_retry_after`) is excluded until that
deadline and counts again as soon as it passes, even from the cached document;
an unavailable account without a deadline (sign-in required, persistent error)
stays excluded until a refresh says otherwise.

When the request carries `model=` (an alias is resolved to its routed model,
and a thinking suffix such as `(high)` is ignored, like the host), the tier is
computed for that model: within a provider that has a credential registering
it, only credentials registering it are candidates, so a high-priority account
for another model no longer hides the tier that actually serves this one.
A credential registers the model when one of its registered ids equals it
(case-insensitive, as the host compares): an id registered only as
`codex/gpt-6.2-terra` does not serve `gpt-6.2-terra`, and the reverse.
Registrations come from the host's `host.auth.models`, read with the rest of
the document (concurrent refreshes share one read started less than two seconds
earlier). Without `model`, for providers that do not serve the model, or when
the registrations could not be read within two seconds, the view is a
provider-level estimate, not a promise of which account serves. Two host
inputs are not visible to plugins in v8.1.8 and are not modelled: per-model
cooldowns of a credential whose other models are still schedulable, and
transport preference (for example websockets). The view is telemetry; it
never changes the host's selection. `share` is the expected fraction of new requests: `1/n` under
`round-robin`, `weight / sum(weights)` under `weighted-round-robin` (a weight of 0
or less excludes the account there), and `1` for the first account by
credential id under `fill-first`. Priority, weight, credential id and the
cooldown deadline are read from the management `auth-files` list on every
upstream refresh, and are cached with the document they were read with; the strategy from the management
`GET /routing/strategy` on the same refresh, reading as `round-robin` when it
cannot be read. Session affinity still keeps a bound session on its account;
`session` reports that.

`well-known` on v2 adds `aliases`, every model family alias that currently
resolves (see [Model family aliases](#model-family-aliases)):

```json
"aliases": [ { "alias": "opus", "model": "claude-opus-5-5", "provider": "claude",
               "pattern": "^claude-opus-(\\d+)(?:-(\\d+))?$" } ]
```

`pattern` is the regular expression the alias resolves with, so a client can
tell which concrete models belong to the family.

Every response echoes `X-Pi-Contract` and `X-Pi-Contract-Latest`, so a client
can detect that a newer contract exists and warn without parsing the body.

`usage` returns the same `schemaVersion: 1` document shape the Pi plugin
already renders, so the client contract does not change:

```json
{
  "schemaVersion": 1,
  "client": { "id": "abix", "keyHint": "sk-6cae…57a3" },
  "cache": { "updatedAt": "...", "stale": false, "ttlMs": 120000 },
  "accounts": [
    {
      "provider": "claude",
      "account": "d***@gmail.com",
      "supported": true,
      "groups": [
        { "id": "five-hour", "label": "5h Session", "remainingFraction": 0.83 },
        { "id": "seven-day", "label": "7d Weekly", "remainingFraction": 0.82 },
        { "id": "seven-day-fable", "label": "7d Fable", "remainingFraction": 0.91 }
      ]
    }
  ]
}
```

### Anthropic quota windows

Anthropic reports quota in a structured `limits` array where each entry is
self-describing, and the older flat `seven_day_*` fields are now `null`. The
plugin reads the array, so per-model weekly windows appear automatically: Opus
and Sonnet have been joined by **Fable**, which is a sub-cap on the weekly pool
rather than a separate allowance — up to half the weekly limit may go to Fable.

A model-scoped window becomes a group id derived from its name
(`Fable` → `seven-day-fable`), so a model added later needs no code change. The
flat fields are still read when the array is absent. A window the account does
not have carries a null percent and is omitted rather than reported as full.

### Supported providers

| Provider | Windows |
| --- | --- |
| `claude` | from the `limits` array (see above) |
| `codex` | `primary-window`, `secondary-window` |
| `antigravity` | `pro-models`, `flash-models`, `thinking-models`, `other-models`; optional `seven-day` ("7d Weekly", v2 only) |
| `github-copilot` | `premium-requests` |
| `xai` | `seven-day` ("7d Weekly") |
| `meta` | `usage-window`, `seven-day` ("7d Weekly") |
| `opencode-go` | `rolling-window`, `seven-day` ("7d Weekly"), `monthly` ("Monthly") |
| `fireworks-nexus` | `rolling-window` ("5h Window"), `monthly` ("Monthly") |

Other providers are listed with `supported: false` and in
`unsupportedProviders`.

### xAI (Grok) quota

`xai` accounts are read from the Grok CLI billing endpoint
(`cli-chat-proxy.grok.com/v1/billing?format=credits`) through the management
`/api-call` passthrough with `$TOKEN$`, so the plugin never holds the xAI token;
CLIProxyAPI resolves and refreshes it. The result is one `seven-day` window:
`remainingFraction` is `1 - creditUsagePercent / 100`, and `resetTime` is the end
of the current weekly period.

- An omitted `creditUsagePercent` with a valid weekly period means nothing has
  been used yet (`1.0`).
- A non-weekly period, or a period without an RFC 3339 end, is reported as an
  error, never as full quota.
- When the billing read itself says the account is out — `403` with
  `personal-team-blocked:spending-limit` or `429` with `free-usage-exhausted` —
  the window reports `0`. `resetTime` is set only if that response carries the
  weekly period.
- Any other refusal is reported as `provider API failed: <status>`.

Grok rejects clients it considers too old; raise `xai_client_version` in the
advanced JSON if the billing read starts returning `426`.

### Claude plan metadata

The full Claude credential file is downloaded through the management API for
the plan lookup. Only `organization_type` and `rate_limit_tier` are read. No
other credential data is kept, logged or cached. The plan is cached per auth
file until its `last_refresh` changes or 6 hours pass. A failed lookup is
retried after 10 minutes and keeps the last known plan for an unchanged
`last_refresh`. Each download has a 3-second timeout.

### Meta (Muse) quota

`meta` accounts are read from `POST https://api.meta.ai/muse-code/key`, the
endpoint the CLIProxyAPI Management Center uses for the same view.

Meta is the one provider that cannot use `$TOKEN$`: CLIProxyAPI resolves it to
the minted LLM `api_key`, and `muse-code/key` rejects that key with `401`. The
endpoint accepts only the `dca:` device token. So, for each `meta` account, the
plugin:

1. downloads the account's auth file with
   `GET /v8/management/credentials/download?name=<file>` (management key),
2. reads only `dca_token`, which must start with `dca:` (nothing else is used
   as a fallback),
3. sends it as `Authorization: Bearer <dca_token>` through
   `POST /v8/management/requests/api-call` with the account's `auth_index`.

The device token lives in memory for that one request only. It is never
logged, cached, stored, put in an error, or returned. The reply also carries
`api_key`, `user_email` and `user_full_name`; the plugin decodes only
`subs_usage` and never echoes the body.

| Meta field | Group | Label |
| --- | --- | --- |
| `subs_usage.window` | `usage-window` | from `window_duration_mins` (`5h Window`) |
| `subs_usage.weekly` | `seven-day` | `7d Weekly` |

`remainingFraction` is `1 - used_percent / 100`, clamped to 0–1, and
`resetTime` is `resets_at` (Unix seconds) as RFC 3339.

- Both groups are always reported. A reply without `subs_usage`, or a window
  without `used_percent`, reports that window as `0`, with `resetTime` only
  when the reply gives it. Limitation: an account with an idle 5h window gets
  the same reply, so a window can show `0` while credits remain.
- `429` means the account is out of usage: both windows report `0`, with
  `resetTime` from the `error.resets_at` of that reply when present.
- Any other refusal is reported as `provider API failed: <status>`.
- A failure changes only the quota view. The `/api-call` carries no `$TOKEN$`,
  so CLIProxyAPI does not refresh or rewrite the credential that serves
  inference.

`muse-code/key` is Meta's key-mint endpoint, not a read-only quota API, and it
is not documented. It is not known whether a call can rotate the minted
`api_key`. The usage TTL applies to the whole document, so Meta is read as
often as the other providers (`usage_ttl_seconds`, default `120`).

### OpenCode Go quota

The bridge discovers quota-capable `opencode-go` credentials from
`GET /v8/management/credentials`. It reads each enabled credential's usage from
`GET /v8/management/plugins/<quota_plugin_id>/quota?auth_index=<auth_index>`.
The OpenCode Go plugin resolves the key and returns the remaining quota for
each window. Enabled plugin credentials take precedence over compatibility
entries for the same provider. If `opencode-go-cliproxyapi` returns HTTP 502
for an `opencode-go` credential, the bridge uses the same auth index and reads
the fixed OpenCode Go usage endpoint through the management API.

When no enabled plugin credential is available, the bridge uses
`openai-compatibility` entries targeting `https://opencode.ai/inference/go/...`
or `https://opencode.ai/zen/go/...`. It reads the auth indices from
`GET /v8/management/config/api-keys/openai-compatibility` and polls
`https://opencode.ai/inference/go/v1/usage` through
`POST /v8/management/requests/api-call`. CLIProxyAPI resolves `Bearer $TOKEN$`
and applies any per-key `proxy-url`.

- Reports `rolling-window`, `seven-day`, and `monthly` groups with
  `remainingFraction = 1 - percent/100` and RFC 3339 `resetTime`.
- Any window with status `rate-limited` reports `remainingFraction = 0`.
- `monthly` requires a whole number in the range 0..100. A missing or
  invalid value fails the account read. Compatibility entries have only
  a slot label and index, so they cannot safely reuse a previous reading.

### Fireworks Nexus quota

The bridge lists every connection in the native key groups
`GET /v8/management/config/api-keys/codex` (OpenAI Responses) and
`GET /v8/management/config/api-keys/claude` (Anthropic Messages), in
configuration order: codex groups first, then claude groups. Each key with an
auth index is its own account. A connection whose group `base-url` is
`https://api.fireworks.ai` (https, that host, no user info, no port other than
443) is a `fireworks-nexus` account, supported with its own quota read through
its own auth index. The host schema puts `base-url` on the group, not the key.
Connections that share a token or subscription are still listed separately.

Any other native connection is listed with provider `codex-api-key` or
`claude-api-key`, `supported: false`, no groups and no provider request, and its
provider name is added to `unsupportedProviders`. These provider names never use
`codex` or `claude`, so clients that derive the login fleet from those providers
are unaffected. If the credential files already list an auth index, or an
earlier native key already used it, the repeated auth index is skipped.

Account and Label are the group `name`, unchanged unless it contains `@`, in
which case it goes through `maskEmail`; `#1`, `#2` are appended when a group has
more than one key. Without a group name the provider name is used. The host has
no `disabled` field on these keys: a group or key whose `excluded-models`
contains `*` (a key value replaces the group value) is listed as a disabled
account without a request. A failure on one connection stays on that account
and the other accounts keep their groups.

Native routing inputs carry the group/key `priority` and `weight` (key before
group, defaults as for auth files) and use the `codex-api-key` or
`claude-api-key` provider, keeping the two protocols in separate pools so the
`codex` and `claude` login accounts keep their routing shares.

The native list reads and all of their quota reads run after the base deadline
with their own 10-second budget, one goroutine per connection, so a slow
Fireworks connection cannot delay or fail the other quotas. A timed-out
connection stays in the document with a fixed error and no groups; a list read
that times out leaves the document valid without native accounts. A 404 list
read means no groups. The plugin has no host log helper, so other list read
errors are treated the same way and are not logged.

For each enabled `fireworks-nexus` connection, the quota read uses three GET
requests through the management `/api-call` passthrough with `$TOKEN$`:

1. `GET /verifyApiKey` returns `x-fireworks-account-id` and
   `x-fireworks-developer-email` in the response headers.
2. `GET /v1/accounts/{account}/users?filter=email="{email}"&pageSize=2`
   must return exactly one user name.
3. `GET /v1/{user name}/nexusPlanUsage` returns `rollingWindow` and `monthly`.

Each window is decoded independently, so a missing or malformed window never
removes the other. `remainingFraction = 1 - usedPercent / 100` (more than 100
reports 0) and `resetTime` is the window's `endTime` in UTC RFC 3339. Unknown
windows, missing or invalid `usedPercent` and non-RFC 3339 `endTime` values are
omitted; a read with no usable window is reported as no quota reading. The
management reply body can contain the raw provider key for a short time, but
the plugin does not decode or keep it. The token, account id, email and user
name never enter a plugin error, the cache or the document; when a request
fails, the host can write a request URL with the account id and email to its
own debug log.

### Antigravity weekly quota

Both contracts keep the 5-hour groups from `fetchAvailableModels` or its
project fallback (`retrieveUserQuota`). A successful summary never hides a
base read error. After all providers' base reads, the plugin spends at most
two seconds total on optional summaries. If a summary fails, times out, is
skipped or has no usable weekly data, v2 omits that group for this refresh.
A missing weekly group means the weekly allowance is unknown. A fresh
weekly reading can accompany historical 5-hour groups in `lastGood`.
The bridge never replays an earlier weekly reading on summary failure.

For each attempted account the plugin calls
`POST https://daily-cloudcode-pa.googleapis.com/v1internal:retrieveUserQuotaSummary`
through `/api-call` with `$TOKEN$` and folds its `weekly` buckets (such as
`gemini-weekly` and `3p-weekly`) into a `seven-day` ("7d Weekly") group whose
`remainingFraction` is the lowest weekly bucket remaining (with individual
weekly buckets preserved in `models[]`). For equal fractions the earliest
known reset instant wins, then the stable bucket ID if available. The fraction
and reset always come from the same bucket. Explicit fractions are clamped to
`[0, 1]`; an invalid reset is unknown. An omitted `remainingFraction` means
`0` (exhausted) only with a valid RFC 3339 `resetTime`; otherwise the bucket
is ignored.

Weekly `pace` uses the history of the bucket supplying that fraction and
reset, not the history of the displayed minimum. Each distinct upstream
bucket is sampled even while another is limiting. If the limiter changes,
its own forecast appears only with sufficient history, a valid reset and a
unique bucket ID. The forecast stays with that refresh in the cache.
After a group's reset time passes, v2 marks it stale and omits the forecast.

If the weekly group is missing, check for a denied (`403`), throttled (`429`),
malformed or weekly-empty summary. Google can also gate Gemini buckets by
client version. Set `antigravity_user_agent` in the advanced JSON to a supported
`antigravity/cli/<ver>` or `antigravity/hub/<ver>` if those buckets disappear.
The override is trimmed and applies only to the summary, not the model or
project read.

### When a provider changes shape

Providers move these fields without warning — that `limits` migration silently
dropped every per-model window until the plugin was rebuilt. Rather than
hard-coding the layout, the plugin describes it, and `quota_windows` in the
advanced JSON replaces that description for one provider without a new release:

```json
{"quota_windows": {"claude": [
  {"array": "limits", "id": "five-hour", "label": "5h Session",
   "percent": "percent", "reset": "resets_at",
   "where": {"kind": ["session"]}},
  {"array": "limits", "id": "seven-day-{name}", "label": "7d {name}",
   "percent": "percent", "reset": "resets_at",
   "name_from": "scope.model.display_name", "name_fallback": "Scoped",
   "where": {"kind": ["weekly_scoped"]}}
]}}
```

| Key | Meaning |
| --- | --- |
| `field` | one window at a fixed path, e.g. `rate_limit.primary_window` |
| `array` | a list of self-describing entries, each yielding a window |
| `id` / `label` | names the window; `{name}` is filled from `name_from` |
| `percent` | path to the number, relative to the window |
| `percent_means` | `used` (default) or `remaining` |
| `reset` | path to the reset time; RFC 3339 or Unix seconds |
| `name_from` / `name_fallback` | where `{name}` comes from |
| `where` | restricts an `array` rule to matching entries |

Paths are dot-separated and may index arrays (`a.b.0.c`). Rules that match
nothing contribute nothing, so listing both the current and previous shape is
safe — whichever the provider answers with produces the windows, and the first
rule to claim an id wins. Setting `quota_windows` for a provider replaces its
built-in rules entirely.

## Model family aliases

The v2 catalogue lists family aliases such as `opus`, `haiku` and
`gpt-sol`. The usage endpoint can resolve an alias for its routing
estimate. This build leaves inference requests with CLIProxyAPI.

Each alias is an anchored pattern over the registered model ids
(`host.auth.models`); every capture group is a version component and the
highest version wins, a missing minor version counting as `0`:

| Alias | Pattern |
| --- | --- |
| `opus`, `sonnet`, `haiku`, `fable` | `^claude-<family>-(\d+)(?:-(\d+))?$` |
| `gpt-astra`, `gpt-sol`, `gpt-terra`, `gpt-luna` | `^gpt-(\d+)(?:\.(\d+))?-<family>$` |

Suffixed variants (`claude-opus-5-5-thinking`, `gpt-6.2-sol-mini`) never match.
When two providers register the same newest model, the one earlier in
`provider_preference` wins. An alias that matches nothing is omitted. A name the host registers as a model id is that model, never an
alias, even if it is also configured as one. Patterns are matched against the
id without a `<provider>/` prefix, but the catalogue always uses
the id exactly as registered (the unprefixed one when both exist).

The plugin refreshes the model list in the background after 60 seconds.
It retries failed refreshes after 10 seconds and drops entries older than
five minutes.

`aliases` in the advanced JSON adds or overrides an alias; an empty pattern
switches one off:

```json
{"aliases": {"sol-stable": "^gpt-6\\.(1)-sol$", "fable": ""},
 "provider_preference": ["claude", "codex"]}
```

An invalid pattern makes the configuration invalid, like malformed advanced
JSON, and so does an alias named after a protected model: the decision plugin's
`pplx-decider`, `pplx-decider-flash` and `lingdt-decision-fast`, plus any listed
in `protected_models`. The separate `model_aliases` setting maps a proxy model
ID to a models.dev entry for metadata.

## Configuration

The plugin works with no configuration: enable it and every CLIProxyAPI API key
can read quota. The management UI shows two everyday settings plus an optional
JSON field for deployment details that rarely change.

```yaml
plugins:
  configs:
    pi-bridge:
      enabled: true
      priority: 3
      store:
        version: 0.14.2
      allow_all_api_keys: true      # off = only ticked keys may read quota
      show_extra_analytics: false   # requires CPA Manager Plus
```

Callers are authorized against the keys CLIProxyAPI itself accepts, read from
the management API. The plugin declares one checkbox per key, named after its
masked form, so turning `allow_all_api_keys` off reveals a tickable list:

```yaml
      allow_all_api_keys: false
      key_sk_dac8_8038: true
      key_sk_213d_a9d5: false
```

The panel renders enum fields as pickers and array fields as raw JSON text, so
a checkbox per key is what makes this selectable by mouse. Only masked forms are
stored; no fingerprints, hashes, or usable key material reach the config file.

### Advanced (optional)

Leave `advanced` empty unless a URL, secret source, or cache TTL must differ:

```yaml
      advanced: '{"usage_ttl_seconds": 180}'
```

| Key | Default |
| --- | --- |
| `management_url` | `http://127.0.0.1:8317/v8/management` |
| `management_key_env` | `MANAGEMENT_PASSWORD` |
| `management_key_file` | unset (takes precedence over the env var) |
| `cpam_url` | `http://cpa-manager-plus:18317` |
| `cpam_admin_key_env` / `cpam_admin_key_file` | unset |
| `usage_ttl_seconds` | `120` |
| `capabilities_ttl_seconds` | `300` |
| `last_good_max_age_seconds` | `86400` seconds (default and maximum, zero selects the default, negative disables history) |
| `xai_client_version` | `1.0.13` (sent as `x-grok-client-version`) |
| `antigravity_user_agent` | `antigravity/cli/1.5.29` (also for blank input; summary `User-Agent` only) |
| `pace_lookback_minutes` | `60` (quota history the burn rate is fitted over) |
| `pace_min_minutes` | `15` (shortest history a `pace` is published for; capped at the lookback) |
| `aliases` | built-in family aliases; adds, overrides, or (with `""`) disables one |
| `provider_preference` | `["claude", "codex"]` (tie-break between providers for aliases) |
| `protected_models` | none beyond the decision plugin's models (names that can never be aliases) |

Use the `/v8/management` suffix for CLIProxyAPI's current management API.
The bridge retries a missing v8 route through the legacy API on older hosts.
An explicit `/v0/management` management URL selects legacy routes.

`pace_lookback_minutes`, `pace_min_minutes`, `provider_preference` and
`protected_models` are also accepted as `paceLookbackMinutes`, `paceMinMinutes`,
`providerPreference` and `protectedModels`; both spellings of one key must agree.
Pace minutes are capped at one week and the TTLs at one day.

### Management UI

The plugin adds a **Pi Bridge** menu entry serving a static page that explains
how to configure the plugin and connect the Pi extension.

Only this HTML page declares a menu. The JSON endpoints deliberately do not: the
UI opens menu entries with `window.open`, a plain navigation that cannot carry an
`Authorization` header, so a bearer-protected route listed as a menu item would
always render as `401`.

### Secret handling

- Raw API keys are **never** stored in configuration — only SHA-256 fingerprints.
- The CPA Management Key is read from `MANAGEMENT_PASSWORD`, which the
  CLIProxyAPI container already has; no new secret is introduced.
- The CPAM admin key is read from a file (Docker secret) or env var.
- No key, token, or `Authorization` header is ever logged or returned.
- Responses carry only a masked hint (`sk-6cae…57a3`) and masked account emails.

## Security model

- Callers are authenticated against the API keys CLIProxyAPI itself accepts,
  read from the management API — no key material or hashes live in the plugin's
  own config.
- An unknown key **fails closed**, and all rejection paths return an identical
  `401`, so a caller cannot probe which keys exist.
- There is **no generic management proxy**. The plugin issues only fixed,
  read-only provider quota calls; client input never selects an upstream URL.
- `?refresh=1` is rate limited per client key, using the cache TTL as the floor,
  so it cannot be used to poll the providers faster than they allow.
- Account emails are masked (`d***@gmail.com`) before they leave the plugin.

## Replacing the wellknown sidecar

This plugin supersedes the standalone `pi-cliproxyapi-wellknown` container,
which served the same two documents on its own port behind a second API key.

| | Sidecar | pi-bridge |
| --- | --- | --- |
| Catalogue | `/.well-known/pi` | `…/pi-bridge/well-known` |
| Quota | `/api/usage` | `…/pi-bridge/usage` |
| Credential | separate usage key | the same API key used for model calls |
| Deployment | extra container + reverse-proxy routes | none |

To migrate:

1. Install the plugin (above) and confirm both endpoints answer.
2. Update the Pi extension to 0.4.0 or later.
3. Remove the sidecar's routes from your reverse proxy.
4. Stop the sidecar and drop its usage-key environment variable.

Order is not critical: contract v1 is byte-compatible with the sidecar's
`/api/usage`, so a client that has not migrated yet sees no change, and a client
that has keeps working against a server that still runs the sidecar.

## Install

Build the annotated `v0.14.2-fork` tag using the [build instructions](#build). The
upstream registry points to upstream releases. Copy the versioned shared
object into the host's plugin directory for the target platform. Select the
matching version in the plugin configuration.

```yaml
plugins:
  configs:
    pi-bridge:
      enabled: true
      priority: 3
      store:
        version: 0.14.2
      allow_all_api_keys: true
```

Use an ordinary client key to check the version reported by
`GET /v0/resource/plugins/pi-bridge/capabilities`.

## Build

```bash
./build.sh
```

Produces `dist/pi-bridge-v<version>.so` for `linux/amd64`, built against SDK
`github.com/router-for-me/CLIProxyAPI/v8` `v8.1.8`. The host checks the
plugin ABI version (`1`) at `cliproxy_plugin_init` and rejects a plugin whose
registration schema is newer than its own, so build against an SDK no newer
than the running CLIProxyAPI image. The plugin pins registration schema `6`
(management JSON passed through without HTML escaping) instead of taking the
SDK's newest, so an SDK bump never changes how the host talks to it.

For an arm64 CLIProxyAPI image, build with `PLATFORM=linux/arm64 ./build.sh`.
Building for a platform other than the Docker host's needs QEMU/binfmt
emulation.

## Request body limit for builds with model routing

This branch disables the model router. Before enabling it, configure a
nonzero `server.max-request-body-bytes` in `config.yaml` (the default `0` is
unlimited). The host clones and serializes the request body and allocates a
native buffer for the plugin call before the plugin can decline the request,
and a host out-of-memory cannot be recovered by the plugin. So the host limit
is the only guard against an oversized body:

- choose the limit for legitimate requests (large prompts, images as base64),
  concurrency and memory headroom, and keep any ingress proxy limit
  consistent with it;
- do not copy the plugin's 256 MiB envelope limit into the raw body limit:
  JSON, base64, headers and metadata make the envelope larger than the body;
- verify in a disposable environment that normal large requests still succeed
  and that an over-limit request gets HTTP 413 before plugin dispatch.

This plugin does not change that setting.

## Deploy without restarting CLIProxyAPI

CLIProxyAPI watches `config.yaml` (and the auth dir) with fsnotify. A reload
loads plugins and re-registers their routes, so a container restart is not
needed — and a restart would interrupt in-flight model traffic.

Two things govern whether a new build is picked up:

- The host only hot-reloads a plugin when its file **path** changes, so
  overwriting a `.so` in place has no effect. Ship each build under its own
  versioned name.
- The reload is gated on the **content hash** of `config.yaml`, not its mtime,
  so `touch` alone does nothing. Change something — in practice, the pinned
  version.

```bash
# 1. copy the new artifact alongside the current one
scp dist/pi-bridge-v0.14.2.so root@host:/root/projects/llm-proxy/CLIProxyAPI/plugins/

# 2. point store.version at it (an actual edit, not a touch)
```

With several versions present the host selects the highest one. Pin a specific
build — or roll back — with `store.version`:

```yaml
plugins:
  configs:
    pi-bridge:
      store:
        version: 0.14.0
```

Confirm the swap in the logs:

```
pluginhost: plugin hot reloaded plugin_id=pi-bridge
```

Keep the previous `.so` in place as a rollback target. Old files are pruned only
once per process start, never during a reload.

## Test

```bash
go vet ./...
go test ./...
```
