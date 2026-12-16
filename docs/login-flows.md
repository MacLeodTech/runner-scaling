# Login flows: runner-scaling

The dashboard has local accounts (opt in with `DASHBOARD_USERS_FILE`), a bearer `DASHBOARD_TOKEN` for machines, the CLI and Prometheus, and optionally OpenID Connect and Edge SSO. There is no TOTP.

| Flow | What it is here |
|---|---|
| Password | Accounts file with admin and user roles; the first admin gets a generated password that must be changed. Sessions are in memory. |
| TOTP | Not built yet. |
| OpenID Connect | The app is its own OIDC client. Routes: `GET /api/auth/oidc/login`, `GET /api/auth/oidc/callback`. |
| **Edge SSO** | The front door signs the person in and hands the app a signed Google ID token. Route: `GET /api/auth/oidc/edge`. |

## The flows

### Password
```mermaid
sequenceDiagram
    participant B as Browser
    participant A as runner-scaling
    B->>A: sign-in form (username + password)
    A->>A: verify hash, check rate limit
    A-->>B: session cookie
```

### OpenID Connect (the app's own client)
```mermaid
sequenceDiagram
    participant B as Browser
    participant A as runner-scaling
    participant P as Provider (Google, Entra, ...)
    B->>A: GET /api/auth/oidc/login
    A-->>B: redirect to provider (state, nonce, PKCE)
    B->>P: sign in
    P-->>B: redirect back with a code
    B->>A: GET /api/auth/oidc/callback
    A->>P: exchange code (+ PKCE verifier)
    P-->>A: ID token
    A->>A: verify signature, issuer, audience = this app's client id, nonce
    A->>A: apply allow-list / role mapping
    A-->>B: session cookie
```

### Edge SSO (signed in at the front door)
```mermaid
sequenceDiagram
    participant B as Browser
    participant C as Caddy
    participant O as oauth2-proxy
    participant A as runner-scaling
    B->>C: GET /api/auth/oidc/edge
    C->>O: forward_auth /oauth2/auth
    alt not signed in
        O-->>C: 401
        C-->>B: redirect to oauth sign-in (Google), then back
    else signed in
        O-->>C: 202 + Authorization: Bearer <Google ID token>
        C->>A: GET /api/auth/oidc/edge + Authorization
    end
    A->>A: peer must be a trusted proxy (TCP address, never a header)
    A->>A: verify signature, issuer, expiry, audience = proxy's client id
    A->>A: apply the same allow-list / role mapping
    A-->>B: session cookie, redirect to the app
```
If the app refuses (not on the list, bad token, untrusted peer) the person lands on the normal sign-in page with a message, and every other method still works.

## Edge SSO

Edge SSO is the name for "the reverse proxy already signed this person in, so do not ask again". It differs from a trusted-header scheme in one way that matters: the app does not believe a header. It receives the provider's **signed ID token** and checks it itself, so a forged request cannot pass as a signed-in person.

What the app checks, in order:

1. The route exists only when the audience is configured (otherwise 404).
2. The TCP peer is a trusted proxy (never `X-Forwarded-For`).
3. The token is signed by the provider's published keys with an asymmetric algorithm (RS256); `alg: none` and HMAC are refused.
4. Issuer, expiry and **audience = the proxy's client id** (not this app's own client id, so a token minted for the app's own login does not work here).
5. The email is verified by the provider and on this app's own allow-list; the role comes from the app's own mapping, never from the proxy.
6. Failures count against the sign-in rate limit and are logged; the person is sent to the normal sign-in page.

It never counts as a fresh or step-up sign-in, and it never replaces the app's other methods.

## Configuration

| Setting | Where |
|---|---|
| OIDC | `OIDC_ISSUER`, `OIDC_CLIENT_ID`, `OIDC_CLIENT_SECRET`, `PUBLIC_URL`, `OIDC_NAME`, `OIDC_EMAIL_ROLES` (`you@example.com=admin,other@example.com=user`) |
| Edge SSO audience | `OIDC_EDGE_AUDIENCE` |
| Client secret | `OIDC_CLIENT_SECRET` is only needed for the browser Google button. With just `OIDC_EDGE_AUDIENCE` set, the dashboard offers Edge SSO alone. |
| Skip the sign-in page | automatic over https: the login view sends the browser to the Edge SSO route. Not after a refusal (`sso_error`) or after signing out in the same tab; a plain-http visit to the published port still gets the form. |
| Trusted proxies | `OIDC_EDGE_PROXIES` (addresses or CIDRs; start-up fails with an audience and no proxies) |
| Who may sign in | `OIDC_EMAIL_ROLES`; an empty list lets nobody in. The last admin is never demoted by the list. |

The audience is the Google client id used by `oauth2-proxy` (the `oauth` stack). The Caddy side is the `edge_sso` snippet; see `~/docker/docs/edge-sso.md` for the shared spec, including the Caddy route for this app (host: runner.macleodtech.ca (LAN/VPN only)).

## Notes

The bearer token keeps working for machines whatever else is on. The Caddy site for the dashboard has no `oauth` gate today (LAN/VPN only); turn Edge SSO on by adding the `edge_sso` route (see the shared spec).

## Tests

`internal/dashboard/sso_test.go`.
