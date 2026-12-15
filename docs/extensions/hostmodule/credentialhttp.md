# Host-Managed Credential HTTP Broker (`credential_http`)

This document specifies the opt-in, hub-side-only host module for injecting managed credentials into approved extension HTTP requests inside the host process.

## Security Model and Defaults

- **Off by default**: The broker starts disabled (`SetEnabled(false)`). Ordinary extension egress through `egress.Proxy` and `/__persona_runtime_fetch` is unchanged.
- **No transparent full-traffic injection**: Credentials are never injected automatically into ordinary proxy requests or tunnels. A guest must invoke the explicit broker method (`credential_http.request`) with an active opaque handle that matches an explicit allowlist rule.
- **Hub-side only (`NodeSafe` forbidden)**: Version 1 runs exclusively inside the hub extension manager. `extension.HostModule("credential_http")` sets `HubOnly() == true` and `NodeSafe() == false`. Policies specifying `"node_safe": true` and any node-originated invocation fail closed with `ErrNodeSafeForbidden`.
- **Fail-closed execution fence**: Every broker call runs inside the `extmgr/hostmodule.Guard` invocation fence, enforcing active enablement, monotonic generation checks, required permission grants, fail-closed admission auditing, and immediate cancellation on disable or revocation.

## Explicit Allowlist Policy

Schema: [`schema/extension/hostmodule/credentialhttp.schema.json`](../../../schema/extension/hostmodule/credentialhttp.schema.json).

Each rule explicitly declares four mandatory dimensions:

1. **Exact HTTPS `origin`**: Lowercase hostname with optional explicit non-default port (`https://api.example.com` or `https://api.example.com:8443`). Plain `http://`, wildcards, IP literals, userinfo, paths, queries, fragments, `localhost`, and `.internal` hostnames are refused.
2. **Closed `methods` set**: Non-empty deduplicated list drawn from `GET`, `HEAD`, `POST`, `PUT`, `PATCH`, and `DELETE`. `CONNECT` and `TRACE` are never allowed.
3. **Explicit `paths` set**: Exact paths (for example `/v1/items`) or explicit segment-prefix patterns ending in `/*` (for example `/v1/records/*`). Root wildcard `/*`, empty segments (`//`), dot segments (`.` or `..`), backslashes, whitespace, control characters, and encoded traversal tokens (`%2e`, `%2f`, `%5c`, `%00`) are refused in both policy patterns and incoming request URLs.
4. **Declared `credential` placement**:
   - `key`: managed credential slot identifier (`^[a-z0-9][a-z0-9_.-]{0,63}$`).
   - `location`: `"header"` or `"query"`.
   - `name`: target header name (excluding reserved transport and proxy headers such as `Host`, `Proxy-Authorization`, `Connection`, `Content-Length`, `Transfer-Encoding`, and `X-Forwarded-*`) or query parameter name.
   - `prefix`: optional static prefix such as `"Bearer "`.

If a guest request supplies the broker-managed credential header or query parameter, the broker refuses the request (`ErrCredentialFieldCollision`).

## Handle Binding and Lifecycle

Opaque credential handles issued by the host carry no secret material and bind five mandatory invariants:

- **Installation**: installation storage key (`extension.Record.StorageKey()`).
- **Origin**: exact canonical HTTPS origin permitted by the policy.
- **Account**: logical account identifier owning the managed credential.
- **Process generation**: monotonic `hostmodule.Generation` (and optional `host.InvocationRun` token) of the active process attempt.
- **Short TTL**: bounded lifetime between `1s` and `15m` (`DefaultHandleTTL = 5m`).

Handles are invalidated immediately and in-flight requests are canceled upon:

- Explicit handle revocation (`RevokeHandle`),
- Account or installation revocation (`RevokeAccount`, `RevokeInstallation`),
- Extension disable or permission revocation,
- Extension process restart or generation replacement (preventing ABA reuse),
- TTL expiry, or
- Global broker disable (`SetEnabled(false)`).

## Refresh, Transport, Bounds, and Redaction

- **Fail-closed refresh**: When a resolved secret has expired (`now >= expiresAt`), the broker calls the host credential provider's refresh path. If refresh returns an error, an empty secret, or a still-expired secret, the broker fails closed immediately without dialing upstream and never reuses the expired secret.
- **Redirect refusal**: Brokered requests use `http.Transport.RoundTrip` directly without redirect following. Any redirect response (`301`, `302`, `303`, `307`, `308`, or any `3xx` carrying a `Location` header) is refused with `ErrRedirectRefused` so credentials never leave the approved origin and path.
- **Anti-DNS-rebind pinned dialing**: Every request uses a fresh single-use transport (`DisableKeepAlives: true`, `Proxy: nil`, pinned `TLSClientConfig.ServerName`) dialed through `egress.Proxy.DialPinned`. DNS is resolved once per dial, every returned address is checked against loopback, link-local, metadata, unspecified, multicast, broadcast, RFC 1918 private, RFC 4193 ULA, CGNAT, benchmark, reserved, and self-service port rules, and only checked numeric addresses are dialed (including numeric `CONNECT` targets when an upstream proxy is configured).
- **Strict request and response bounds**: Request headers, request bodies, upstream response header counts, upstream response header total bytes (`MaxResponseHeaderBytes = 32 KiB`, `MaxResponseHeaderCount = 64`), and upstream response bodies (`MaxResponseBodyBytes = 2 MiB`, hard cap `4 MiB`) are enforced fail-closed.
- **Non-disclosure**: Secret values are never placed in handle metadata, audit events, guest errors, or host logs. Raw transport errors (such as `*url.Error` carrying query parameters) are mapped to closed error codes, and guest-visible response headers and bodies are scrubbed for the injected secret and its URL-encoded and Base64-encoded forms.

## Verification Coverage

The broker test suite covers seven deterministic security invariants without fixed sleeps:

1. `TestCredentialNeverReachesGuestLogsOrErrors`
2. `TestOriginMethodPathAllowlist`
3. `TestRedirectAndDNSRebindRefused`
4. `TestResponseSizeAndHeaderBounds`
5. `TestRefreshFailureDoesNotUseExpiredSecret`
6. `TestRevocationAndGenerationReplacementInvalidateHandle`
7. `TestOrdinaryEgressUnchanged`
