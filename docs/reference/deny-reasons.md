# Deny reasons

Every refusal the gateway can return, what triggers it, and what to do about it.

Verified against commit
[`0344929`](https://github.com/aegis-gateway/aegis-ai-gateway/tree/0344929a98dae0377c0c974412d2ecdcf460a42a).
Strings are quoted literally from source. Where a message is a format string, the
literal template is given.

Some of these strings have additionally been observed coming out of a running gateway on
2026-08-25 and matched against the rows below: the fail-closed rate-limit 503 and both
policy denials in the client response body, and four secrets refusals as recorded in
`audit_events.metadata`. That run is also what corrected the pattern-name example on the
secrets row: the names are title-cased words, not snake_case identifiers. The capture is
in `VERIFICATION.md` §6.

## The envelope

Every refusal uses the same body: the OpenAI error shape with a top-level `"type": "error"`,
which makes it parse as an error in the Anthropic SDKs too
([`internal/httputil/errors.go`](https://github.com/aegis-gateway/aegis-ai-gateway/blob/ea72971186eb5c316966b065bf710f2d85f578b1/internal/httputil/errors.go)):

```json
{
  "type": "error",
  "error": {
    "message": "<reason>",
    "type": "<error class>",
    "code": "<stable code>",
    "aegis_request_id": "req_..."
  }
}
```

`Content-Type: application/json` and an `X-Request-ID` header accompany every response.
`aegis_request_id` is omitted when empty. **Quote `aegis_request_id` in any support
request**, it is the join key to the audit trail.

## Status codes at a glance

| Status | Type | Meaning |
|---|---|---|
| 400 | `invalid_request_error` | Malformed or out-of-limits request |
| 401 | `authentication_error` | Key missing, malformed, or unknown |
| 402 | `budget_error` | Daily spend limit reached |
| 403 | `permission_error` | Model outside the key's allowlist |
| 413 | `invalid_request_error` | Request body over `server.max_request_bytes` |
| 429 | `rate_limit_error` | Requests-per-minute limit reached |
| **451** | `content_filter_error` | **Blocked by a filter or by policy**, or image parts on an alias not cleared for them |
| 500 | `server_error` | Internal fault |
| 503 | `server_error` | Dependency unavailable, failing closed |

> **451, not 403.** Content blocks return `451 Unavailable For Legal Reasons`. Clients
> that branch on `403` will not see a block.

---

## 1. Authentication: 401

Stage: [`internal/auth/middleware.go`](https://github.com/aegis-gateway/aegis-ai-gateway/blob/ea72971186eb5c316966b065bf710f2d85f578b1/internal/auth/middleware.go).
All emit `type: authentication_error`, `code: invalid_api_key`.

| Literal string | Trigger | Operator action |
|---|---|---|
| `Missing Authorization header. Use: Authorization: Bearer <api-key>` | No `Authorization` header | Client bug. Add the header. |
| `Invalid Authorization format. Use: Authorization: Bearer <api-key>` | Header present but not `Bearer <key>` | Client bug. Check for a missing `Bearer ` prefix. |
| `Empty API key` | `Bearer` with nothing after it | Usually an unset env var interpolating to empty. |
| `Missing API key. Use x-api-key: <api-key> or Authorization: Bearer <api-key>` | `/v1/messages` with neither header | Set `ANTHROPIC_API_KEY` (or `ANTHROPIC_AUTH_TOKEN`) to the AEGIS key. |
| `x-api-key and Authorization carry different keys. Send one key` | `/v1/messages` with both headers, disagreeing | The client has both `ANTHROPIC_API_KEY` and `ANTHROPIC_AUTH_TOKEN` set to different values. Unset one. |
| `Invalid API key` | SHA-256 of the key matches no active row in `api_keys` | Key is wrong, revoked, or expired. Reissue with `mise run keygen`. **The key is never logged**; identify it by `aegis_request_id`. |
| `Internal error during authentication` | Key store lookup failed (Redis **and** Postgres unreachable) | **Not a client error**, this is a 500. Check database and Redis health. |

## 2. Rate limit and budget: 429 / 402 / 503

Stage: [`internal/ratelimit/middleware.go`](https://github.com/aegis-gateway/aegis-ai-gateway/blob/ea72971186eb5c316966b065bf710f2d85f578b1/internal/ratelimit/middleware.go).

| Literal string | Status / code | Trigger | Operator action |
|---|---|---|---|
| `Rate limit exceeded: %d requests per minute. Retry after %s` | 429 `rate_limit_exceeded` | Sliding-window RPM for the key exceeded | Expected under load. Back off until the RFC3339 time given. Raise the key's RPM if legitimate. |
| `Daily budget exceeded: spent %d of %d cents` | 402 `budget_exceeded` | Team's daily spend limit reached | Spend resets daily. Raise `daily_spend_limit_cents` on the key, or wait. |
| `Rate limiting service temporarily unavailable. Please try again in 30 seconds.` | 503 `service_unavailable` | **Redis configured but unreachable** | **This is a fail-closed refusal, not a fault in the request.** Restore Redis. Audited via `LogRedisFailure`; metric `redis_unavailable`. |
| `Budget tracking service temporarily unavailable. Please try again in 30 seconds.` | 503 `service_unavailable` | Same, on the budget path | As above. |

> **Fail-open vs fail-closed is deliberate and asymmetric.** Redis *not configured* →
> limits are skipped (fail open, for local development). Redis *configured but
> unreachable* → requests are refused (fail closed). Do not "fix" a 503 here by
> unsetting the Redis URL: that silently disables enforcement.

## 3. Validation: 400

Stage: [`internal/validation/validator.go`](https://github.com/aegis-gateway/aegis-ai-gateway/blob/ea72971186eb5c316966b065bf710f2d85f578b1/internal/validation/validator.go),
plus two direct checks in the handler. Type `invalid_request_error`, code `invalid_request`.

Validation errors are `field: message`, joined with `; ` when several fail at once.

| Literal string | Trigger |
|---|---|
| `model is required` | `model` absent or empty |
| `messages is required` | `messages` absent or empty |
| `model name too long (max %d characters)` | Model name over the configured limit |
| `messages[%d].tool_calls[%d].function.name: tool call function name too long (max %d characters)` | A tool call in message history names a tool longer than the tool-name limit: 64 on `/v1/chat/completions`, 128 on `/v1/messages` (a `tool_use` block). The name is not quoted |
| `Invalid JSON: <parser error>` | Body is not valid JSON |
| `Failed to read request body` | Body could not be read (client disconnect) |
| `request body exceeds %d bytes (server.max_request_bytes)` | **413**, code `request_too_large`. Body over the cap, default 32 MiB. Raise `server.max_request_bytes` in `configs/gateway.yaml` if clients legitimately send larger images |
| `messages[%d].content: image parts are accepted only on user messages, not role '%s'` | An image part on a system, assistant or tool message |
| `messages[%d].content: image too large (max %d bytes decoded)` | One image over 10 MiB after base64 decoding |
| `messages: too many image parts (max %d per request)` | More than 16 image parts across the whole request. Chat clients resend every earlier image on each turn, so a long conversation with images reaches this |

Fields validated with configurable limits: `model`, `messages`, `temperature`,
`max_tokens`, `top_p`, `stop`, `tools`. Each failure also increments an invalid-field
metric.

**Operator action:** all are client bugs. The message names the offending field.

### 3.1 Decode refusals: 400

Stage: [`internal/types/chat_request.go`](../../internal/types/chat_request.go), before
validation. These fire when the request body carries something the gateway will not
accept, as opposed to something out of range.

| Literal string | Code | Trigger | Operator action |
|---|---|---|---|
| `unsupported request field "<field>": <reason>` | `unsupported_field` | The body carries a field outside the accepted allowlist | Client should remove the field. The reason states what accepting and ignoring it would have cost. Full table in [request field support](request-field-support.md). |
| `content[<n>] has type "<type>": AEGIS accepts only text and image_url content parts, …` | `unsupported_content_part` | A content array carries an audio, file or other non-text, non-image part | AEGIS cannot scan it and will not forward it. Send text. See [known limitations §2.7](../evidence/known-limitations.md). |
| `content[<n>] is an image_url part AEGIS will not carry: <reason>` | `unsupported_image_part` | The image is a remote URL, not base64, not PNG/JPEG/GIF/WebP, has bytes that do not match its declared type, or has an unknown `detail` | Send the image inline as `data:image/<type>;base64,…`. The reason never quotes the URL. |

Both are **behaviour changes**. Requests carrying an unsupported field previously
returned 200 with the field discarded. Metric: `aegis_unsupported_field_total`, labelled
by field name, with anything unrecognised collapsed to `other` so a caller cannot grow
the label set.

### 3.2 Provider capability refusal: 400

Stage: [`internal/gateway/handler.go`](../../internal/gateway/handler.go), after routing.

| Literal string | Code | Trigger | Operator action |
|---|---|---|---|
| `model <alias> routes to provider <name>, whose adapter (<type>) does not carry tool definitions, tool calls or tool results. AEGIS refuses the request rather than forwarding it without its tools. …` | `tools_unsupported_by_provider` | A tool-bearing request resolved to an adapter whose `SupportsTools()` is false, currently the Anthropic adapter | Route the alias to an OpenAI-compatible provider, or drop the tool fields. Metric: `aegis_tool_requests_refused_total`. See [known limitations §2.8](../evidence/known-limitations.md). |

### 3.3 `/v1/messages` refusals: 400

Stage: `internal/gateway/messages_handler.go`, before dispatch. Type `invalid_request_error`.
Decode refusals (`unsupported_field`, `unsupported_image_part`) are as in 3.1, raised by
`types.DecodeMessages`. See [the reference](anthropic-messages.md).

| Literal string | Code | Trigger | Operator action |
|---|---|---|---|
| `an anthropic-beta value is not a well-formed flag name …` | `unsupported_beta` | A value that is not a lowercase name followed by a date | Client bug, or a value that is not a beta flag at all. **Audited** as `feature_denied`, `reason = anthropic_beta_malformed`. |
| `anthropic-beta <flag> matches anthropic_messages.denied_betas. …` | `unsupported_beta` | The flag is in a denied family (files, provider-side MCP, code execution, web search or fetch, skills) | Intended. Remove the entry from `denied_betas` only after reviewing what the feature sends to the provider. **Audited**, `reason = anthropic_beta_denied`. |
| `anthropic-beta <flag> is not in anthropic_messages.allowed_betas, and unlisted_betas is set to refuse` | `unsupported_beta` | `unlisted_betas: refuse` and the flag is on neither list | Add the flag to `allowed_betas`, or set `unlisted_betas: forward`. **Audited**, `reason = anthropic_beta_not_allowed`. |

The three `unsupported_beta` rows are the only rows in this table that are audited. The
flag itself is never recorded.
| `anthropic-version <v> is not supported; AEGIS forwards 2023-06-01` | `unsupported_anthropic_version` | Any version but `2023-06-01` | Client bug or a future API version. |
| `query parameter <k> is not supported on this endpoint` | `unsupported_query_parameter` | Anything but `?beta=true` | Client bug. |
| `model <alias> routes to no Anthropic provider. …` | `model_not_anthropic` | No route of the alias, primary or fallback, is an Anthropic-type provider. The type is read from `type` in `configs/providers.yaml`, not from which providers are registered, so a route to an Anthropic provider with no API key is the routing 503, not this refusal (`TestMessages_UnregisteredAnthropicRouteIsOutageNotRefusal`) | Use `/v1/chat/completions` for the alias, or route it to an Anthropic provider. A provider error status on this endpoint is relayed as the provider sent it, not rewritten. |

### 3.4 Unscanned content parts: 451

Stage: `enforceUnscannedGate` in `internal/gateway/gates.go`, called from
`internal/gateway/handler.go` and `internal/gateway/messages_handler.go`, after the model
allowlist and before routing. Type `content_filter_error`.

| Literal string | Code | Trigger | Operator action |
|---|---|---|---|
| `model <alias> is not cleared to carry image content parts. AEGIS cannot scan an image …` | `unscanned_parts_not_cleared` | The request carries an image part and no route of the alias, primary or fallback, lists `image` in `unscanned_parts` | Use an alias cleared for images. To clear one, add `unscanned_parts: [image]` to that route in `configs/models.yaml`, and only for a provider you are willing to let see content AEGIS did not inspect. See [known limitations §2.7](../evidence/known-limitations.md). |

This refusal is **sealed** as a filter block, `filter_type = unscanned_parts`, with the
fixed reason `unscanned_parts_not_cleared: alias has no route listing the part kind in
unscanned_parts`, and the sealed `status_code` is 451, the status the client receives.
It is 451 rather than 503 because it is permanent: retrying cannot
succeed until the configuration changes. If the alias *does* have a cleared route and
that route is down, the request is a 503 from routing instead (section 6), and it never
fails over to a route that is not cleared. An alias that is not configured at all is
not this refusal: an image request to it gets the same unknown-model 503 from routing a
text request gets, and no filter block is sealed
(`TestChatCompletions_ImageOnUnknownAliasIs503NotSealed`).

On `/v1/messages` a route clears the alias only if it both lists the kind in
`unscanned_parts` and is served by an Anthropic-type provider, the only routes that
endpoint can use. An alias whose only cleared route is OpenAI-type gets this same sealed
451 there, not a 503 from routing (`TestMessages_ImageClearedOnlyOnNonNativeRouteIsSealed451`).
Whether a route is Anthropic-type is read from `type` in `configs/providers.yaml`
(`router.ProviderIsAnthropicNative`), not from the live registry: clearance is a
configuration fact. A cleared Anthropic route whose provider is unregistered, for
example because its API key is unset, still clears the alias, and the request gets the
retryable 503 from routing with nothing sealed
(`TestMessages_UnregisteredAnthropicRouteIsOutageNotRefusal`). An unknown or unserved
type counts as not Anthropic. With `AEGIS_MOCK_PROVIDER=true` every provider is the mock,
which counts as Anthropic. `/v1/chat/completions` counts every route, as above.

## 4. Content filters: 451

Stage: the filter chain, [`internal/filter`](https://github.com/aegis-gateway/aegis-ai-gateway/blob/ea72971186eb5c316966b065bf710f2d85f578b1/internal/filter/filter.go).
Order is **secrets → injection → PII**, stopping at the first block.
All emit `type: content_filter_error`, `code: content_blocked`.

| Literal string | Filter | Trigger | Operator action |
|---|---|---|---|
| `Request blocked: detected %d secret(s) of type: %s` | secrets | One or more credential patterns matched | **The `%s` is the pattern *name*** (one of `AWS Access Key`, `GCP Service Account Key`, `GitHub Token`, `Stripe Secret Key`, `Private Key`, `Connection String`, `JWT Token`), never the matched value. Rotate the leaked credential, then fix the caller. |
| `Request blocked: prompt injection detected (score %.2f)` | injection | Heuristic score ≥ `block_threshold` | Tune `block_threshold` / `flag_threshold` if legitimate traffic scores high. Scores between flag and block are flagged, not blocked. |
| `PII detected: %d entities found` | pii | Presidio found entities, and the request's classification makes the action a block | Count only, never the entities. Raise the key's classification or redact upstream. |
| `PII service not connected` | pii | gRPC channel to the filter service was never established | **Fail-closed refusal.** Start the service (`mise run services:up`) or disable the PII filter in config. |
| `PII service unavailable` | pii | gRPC call failed at request time | As above. Check the service on port 50051. |

> **No matched content appears in any of these strings.** Secrets emit a pattern name,
> injection a score, PII a count. This is what makes the message safe to log and to
> store in the audit trail, and it is asserted by
> `TestNoPayload_FilterResultStruct`.

## 5. Policy: 451

Stage: [`internal/filter/policy`](https://github.com/aegis-gateway/aegis-ai-gateway/blob/ea72971186eb5c316966b065bf710f2d85f578b1/internal/filter/policy/opa.go).
Runs **after** routing, because it needs the resolved provider. OPA `v1.13.2`, Rego v1.

| Literal string | Trigger | Operator action |
|---|---|---|
| `Request denied by policy: <reason>` | A `deny` rule fired in the bundle | `<reason>` is the deny **message**, or several joined with `; `. See below. |
| `Policy evaluation failed: policy_evaluation_error` | The Rego query errored at evaluation time, including a builtin error inside a rule (an invalid regex, `to_number` on a non-number), which is strict since this change | **Fail-closed refusal.** The full OPA error is in the gateway's process log (`policy evaluation failed`), not in the response or the sealed reason, because it can quote the value it failed on. Check the bundle. A failed *compile* leaves the last known-good query in place; this is an evaluation fault, which does not. |

### Deny reasons in the shipped bundle

[`configs/policies/default.rego`](https://github.com/aegis-gateway/aegis-ai-gateway/blob/ea72971186eb5c316966b065bf710f2d85f578b1/configs/policies/default.rego)
contains one deny message:

| Reason text | Condition |
|---|---|
| `RESTRICTED data cannot be routed through alias "<alias>": it is not cleared for RESTRICTED` | `classification == "RESTRICTED"` and the alias is not in `restricted_cleared_aliases` |

`restricted_cleared_aliases` is empty as shipped, because no route in
`configs/models.yaml` declares a `classification_ceiling` of `RESTRICTED`. Add an alias
there only once a route exists that is approved for it, and keep the two in step.

**When this rule actually fires.** Policy is evaluated after routing, because it needs the
resolved provider. On the configuration as shipped, no route declares a
`classification_ceiling` of `RESTRICTED`, so `routeEligible` skips every route and
`ResolveRoute` fails first: a `RESTRICTED` request receives `503 No provider available`
and never reaches this rule. It fires once an operator adds a route whose ceiling admits
`RESTRICTED`, at which point routing succeeds and the alias allowlist decides.

If you are debugging a refused `RESTRICTED` request, check the 503 path first.

> **Historical note, worth knowing if you inherit an older bundle.** This rule previously
> read `input.request.provider_type == "external"`. That field is populated from
> `adapter.Name()`, which reports the adapter implementation (`"openai"`, `"anthropic"`)
> and never a trust boundary: `azure_openai` and `internal_vllm` both route through the
> OpenAI adapter and both report `"openai"`. The rule compiled, read correctly, and could
> never fire, so the shipped bundle denied nothing. If you are carrying a local policy
> that tests `provider_type` against `"external"`, it is dead code. Gate on
> `input.request.model` or `input.request.classification` instead.

### The reason string carries messages, not rule names

`deny` is a set of strings, aggregated by `concat("; ", deny)`. Rego's
`deny contains msg if` rules are set-generating and are **not individually named**, so a
rule name never reaches the reason. A deny reason of the form `rule <name>` is not
something this engine can produce.

## 6. Routing: 503

Stage: [`internal/router`](https://github.com/aegis-gateway/aegis-ai-gateway/blob/ea72971186eb5c316966b065bf710f2d85f578b1/internal/router/provider.go).
Type `server_error`, code `service_unavailable`.

| Literal string | Trigger | Operator action |
|---|---|---|
| `No provider available: no eligible provider for model %s at classification %s` | Every route for the alias was skipped | Three distinct causes, below. |

A route is skipped when: the model alias is unknown; the route's
`classification_ceiling` does not allow the key's classification; the request carries
image parts and the route does not list `image` in `unscanned_parts`; or the provider's
circuit breaker is open. **Check `/aegis/v1/health` first**, it reports circuit breaker
state per provider, which distinguishes "provider is down" from "key is not cleared for
this data".

`routeEligible` fails **open** on an unparseable request classification and **closed**
on an unparseable ceiling. That asymmetry is intentional.

## 7. Provider and streaming: 500 / 503

| Literal string | Status | Trigger | Operator action |
|---|---|---|---|
| `Failed to prepare provider request` | 500 | Adapter's `TransformRequest` failed | Gateway bug or malformed provider config. |
| `Provider request failed` | 503 | Upstream unreachable after all retries | Check provider status and credentials. Retries are exponential with jitter. |
| `Provider returned error` | 503 | Upstream returned an error status mid-stream | As above. |
| `Failed to process provider response` | 500 | `TransformResponse` failed | Usually an upstream response shape change. |
| `Streaming not supported` | 500 | `ResponseWriter` does not implement `http.Flusher` | A proxy in front of the gateway is buffering. Disable response buffering. |
| `Not authenticated` | 401 | Auth context missing at the handler | Should be unreachable; middleware runs first. Indicates a routing misconfiguration. |

---

## What is *not* here

**Response scanning does not exist.** Every filter above implements `ScanRequest` and
runs on the **inbound** request only. There is no `ScanResponse` in the `filter.Filter`
interface and no outbound filtering anywhere in the codebase. Model output is not
scanned for secrets, PII, or injection.

This is recorded because the project has previously shipped a security policy claiming
response scanning that did not exist. It still does not exist.
