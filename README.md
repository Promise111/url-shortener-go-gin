# URL Shortener (Go + Gin)

HTTP API that stores long URLs, issues a short code, and redirects public visitors to the original address. Link CRUD belongs to the logged-in user.

Stack: **Go**, **Gin**, **PostgreSQL** (`pgx` pool), **Redis** (`go-redis` v9) for redirect cache-aside and per-IP rate limits, **asynq** (same Redis) for click increment and expire sweep, **bcrypt** + **JWT** (HS256), **Swag** for OpenAPI, **Air** for live reload.

## What works today

- Register, email verify, and login under `/api/v1/auth`. Register creates an opaque verification token (SHA-256 hash in `email_verification_tokens`; raw token logged for local use — no SMTP yet). `POST /auth/verify-email?token=…` sets `email_verified_at`; `POST /auth/resend-verification` replaces tokens for that user. Login requires a verified email (**403** if not), then returns a short-lived **access** JWT and a long-lived **refresh** token; the refresh hash is stored in `refresh_tokens`. `POST /auth/refresh` rotates refresh and returns a new pair; `POST /auth/logout` revokes by hash. Link routes accept **access** only (`tokenType: access`)
- Link create, list, get, update, and delete under `/api/v1/links` require `Authorization: Bearer <accessToken>`. Rows are scoped by `user_id` (owner IDOR: other users’ ids/codes are **404**)
- Optional `expires_at` on create and update (RFC3339 only; a set timestamp must be in the future). On **PATCH**, JSON `null` or a blank string clears expiry; omitting the field leaves it as-is
- Optional `status` (`active` or `disabled`) and `max_clicks` (≥ 5, or omit/`null` for unlimited). Create defaults `status` to `active`. The client cannot set `expired`
- On **PATCH**, JSON `null` on `max_clicks` clears the cap; omitting the field leaves it as-is
- Public redirect: `GET /{shortCode}` → **307 Temporary Redirect** (no auth). Unknown codes are **404**. Disabled, clock expiry, or `status` expired are **410 Gone**. After the 410 gates the API enqueues `redirect_increment` and 307s; the **worker** runs `clicks = clicks + 1`. Enqueue failure is logged; the 307 still happens. Click-cap can overshoot slightly under concurrent hits (the increment `UPDATE` is the real cap, not the HTTP path)
- Redirect lookup is **cache-aside** in Redis (`link:{shortCode}`, TTL 1 hour). Payload is `long_url`, `expires_at`, `max_clicks`, `status` — not `clicks`. Miss or Redis error falls through to Postgres; a successful miss is written back. Failed `SET` is logged; the 307 still happens. Successful **PATCH** and **DELETE** `DEL` that key (delete uses `RETURNING short_code`)
- Create generates a 10-character base62 code and retries the insert up to **3** times if Postgres reports a unique `short_code` (`23505`). Optional custom `short_code` on create: alphanumeric, 3–20 chars, stored lowercased; reserved words **422**; already taken **409**
- Per-IP rate limits on **create** and **public redirect** (Redis fixed window, `INCR` + TTL). Over limit → **429**. Redis errors after startup fail open (request is allowed). An unused in-process token-bucket file remains as a reference and is not wired
- asynq worker (`cmd/shortener-worker`): `redirect_increment` on each live redirect; `expire_link` every minute (scheduler) sets `status = expired` where `expires_at <= NOW()` and `status` is still `active`; daily `clear_expired_refresh` deletes expired refresh rows. Run the worker beside the API or clicks/`status` lag until it is up
- Health (`GET /api/v1/health`): readiness-style check — Pings **Postgres** and **Redis** (short timeout). All ok → **200**; any dependency down → **503** with per-check flags
- JSON bind failures return structured field errors (`status`, `message`, `errors: [{ field, message }]`) using `binding` tags; field names follow `json` tags via validator `RegisterTagNameFunc`
- Swagger UI at `/swagger/index.html` with **BearerAuth** on protected link operations
- Docker Compose: Postgres, Redis, one-shot **migrate**, API, and worker (`Dockerfile` multi-stage build)
- Tests: unit tests for short-code generation, opaque verification tokens, SHA-256 hashing, and `LowerTrim`; integration tests for the register → verify gate and link **IDOR** (owner-scoped 404); E2E-style public redirect (**307** / **404** / disabled **410**)

## Why two kinds of URL

CRUD is an authenticated API. A short link is something a person shares.

| Kind | Mounted on | Auth | Example |
|---|---|---|---|
| Auth | `/api/v1/auth` | No | `POST /api/v1/auth/login` |
| Link API | `/api/v1/links` | Bearer JWT | `GET /api/v1/links/1` returns JSON for **your** row |
| Public | server root | No | `GET /abc123` redirects to the long URL |

Gin treats `/:id` and `/:shortCode` as the same pattern. Public redirect is `GET /:shortCode`. Owner JSON lookup by code is `GET /api/v1/links/code/:shortCode` (static `code` so it does not clash with `/:id`).

Redirect is **307** (temporary), not 301/308. Links can be patched or expire later; a permanent redirect would be cached by browsers and skip this server.

## Project layout

```text
cmd/shortener-api/     # HTTP API
  main.go              # config, deps, validator JSON field names, swagger host, listen
  docs/                # generated by swag (do not edit by hand)
cmd/shortener-worker/  # asynq server + scheduler (not Gin)
internal/
  config/              # load .env → Config (JWT_SECRET, REDIS_ADDR, …)
  database/            # pgx pool; Redis client; unique-violation helper (SQLSTATE 23505)
  handler/             # HTTP adapters
    link_handler.go    # JSON CRUD (owner-scoped); PATCH/DELETE invalidate Redis
    user_handler.go    # register, login, refresh, logout, verify-email, resend-verification
    redirect_handler.go  # cache-aside then 410 gates then enqueue increment then 307
    health_handler.go  # Postgres + Redis Ping readiness
    validation.go      # bind → field errors (json tag names)
    response.go        # WriteError / WriteBindError
  middleware/          # JWT auth (access only); Redis fixed-window limiter (live); in-process token bucket (unwired)
  model/               # Links, Users, RefreshTokens, EmailVerificationTokens
  queue/               # asynq task names + constructors (`redirect_increment`, `expire_link`, …)
  repository/          # SQL (takes context.Context; 5s timeout on the request ctx)
  router/              # Gin routes
  shortcode/           # random base62 short-code generator (+ unit tests)
  token/               # opaque verify secret + SHA-256 hash helpers (+ unit tests)
  handler/*_test.go    # LowerTrim unit; auth + IDOR integration; redirect E2E (`handler_test`)
migrations/            # Postgres DDL (000001–000009)
Dockerfile             # multi-stage build (api + worker binaries)
compose.yml            # postgres, redis, migrate, api, worker
.env.example           # env key names (copy to gitignored .env)
```

Request flow: **router → auth middleware (link group) → handler → repository → Postgres**. Create and public redirect run the Redis limiter first (`INCR rl:{prefix}:{ip}`). Public redirect then: **Redis GET `link:` → (miss) Postgres → SET → 410 gates → enqueue `redirect_increment` → 307**. The worker pops that job and runs the increment `UPDATE`. Once a minute the worker scheduler enqueues `expire_link` (sweep). Handlers pass `c.Request.Context()`; the repository wraps SQL with a 5 second timeout.

## Prerequisites

- Go 1.26+ (for local Air / `go run`)
- PostgreSQL and Redis **or** Docker Desktop (Compose brings up both)
- [Air](https://github.com/air-verse/air) (optional, live reload)
- [swag](https://github.com/swaggo/swag) CLI (only when you change API comments)
- [golang-migrate](https://github.com/golang-migrate/migrate) (local Air only; Compose runs `migrate up` via a one-shot service)

## Setup

1. Copy `.env.example` → `.env` and fill in values (`.env` is gitignored).
2. **Local (no Docker):** create a Postgres database, run Redis, then apply migrations (`000001` … `000009`). `000005` adds `NOT NULL user_id` on `links`; empty the table first if you already have rows without an owner. `000007` creates `refresh_tokens`. `000008` adds `users.email_verified_at`. `000009` creates `email_verification_tokens`.
3. **Docker:** Compose starts Postgres (healthy) → one-shot **migrate** → api + worker. No host migrate CLI required.

Example `.env` keys (see `.env.example`):

```env
# Local Air
DATABASE_URL=postgres://USER:PASSWORD@localhost:5432/DBNAME?sslmode=disable
JWT_SECRET=change-me-to-a-long-random-string
ACCESS_EXPIRATION=900
REFRESH_EXPIRATION=604800
PORT=8003
REDIS_ADDR=localhost:6379

# Docker Compose (compose.yml)
POSTGRES_PASSWORD=secret
JWT_SECRET_KEY=change-me-to-a-long-random-string
```

Avoid `$` inside secrets that Compose reads (it treats `$name` as interpolation). Prefer a plain string, or escape as `$$`.

`config.Load()` tries `godotenv` then always reads `os.Getenv` (missing `.env` is OK in Docker when Compose injects env). Mapping:

| Env var | Used for |
|---|---|
| `DATABASE_URL` | pgx connection string (local Air; Compose overrides for api/worker) |
| `JWT_SECRET` | HMAC-SHA256 key (local Air / process env name inside api container) |
| `JWT_SECRET_KEY` | Compose-only: value injected into the api container as `JWT_SECRET` |
| `POSTGRES_PASSWORD` | Compose Postgres + migrate + api/worker DB URLs |
| `ACCESS_EXPIRATION` | Access JWT lifetime in **seconds** (e.g. `900` = 15 minutes) |
| `REFRESH_EXPIRATION` | Refresh JWT / DB row lifetime in **seconds** (e.g. `604800` = 7 days) |
| `PORT` | HTTP listen port and Swagger host |
| `REDIS_ADDR` | Redis `host:port` (`go-redis` `Options.Addr`) |
| `TEST_DATABASE_URL` | Integration / redirect E2E tests (host Postgres; Compose maps **5433**) |
| `TEST_REDIS` | Integration / redirect E2E tests (host Redis; Compose maps **6380**) |

## Testing

```bash
go test ./...
```

### Unit

No Docker required. Packages under test:

| Package | What |
|---|---|
| `internal/shortcode` | Generated length + alphabet; non-positive length |
| `internal/token` | Opaque hex token length/charset; SHA-256 hex hash stability |
| `internal/handler` | `LowerTrim` table test (`package handler`) |

```bash
go test ./internal/shortcode ./internal/token ./internal/handler -run 'TestGenerate|TestHash|TestLowerTrim|TestGenerateVerification' -v -count=1
```

### Integration + redirect E2E

`auth_integration_test.go` and `redirect_e2e_test.go` use **`package handler_test`** (external test package) so they can import `router` without an import cycle (`handler` ← `router` ← `handler`).

Shared helpers (in the integration file): `setupTestApp` (DB + Redis + Gin), `doJSON` (optional `Authorization: Bearer`), `registerVerifiedUser` (fixture: register → plant known verify token → verify → login → access token).

| Test | Asserts |
|---|---|
| `TestRegisterAndLoginGate` | Register **201** → login **403** (unverified) → verify → login **200** + non-empty access/refresh |
| `TestLinkOwnershipIDOR` | User A creates a link; user B `DELETE`/`GET` that id → **404**; user A `DELETE` → **204** |
| `TestPublicRedirectE2E` | Create link → public `GET /{shortCode}` → **307** + `Location`; unknown code → **404**; `PATCH` disabled → public GET → **410** |

Same stack as production handlers via `httptest` (no open browser port). Click increments still need the **worker** — these tests do **not** assert `clicks`.

Needs a reachable Postgres + Redis (Compose ports are fine). Put these in root `.env` (loaded from the test via `../../.env` because `go test` runs with cwd = the package dir):

```env
TEST_DATABASE_URL=postgres://app:secret@localhost:5433/shortener?sslmode=disable
TEST_REDIS=localhost:6380
```

```bash
docker compose up -d postgres redis migrate   # or full stack; worker optional for these tests
go test ./internal/handler -v -count=1 -run 'TestRegisterAndLoginGate|TestLinkOwnershipIDOR|TestPublicRedirectE2E'
```

If `TEST_*` is unset or the dependency is down, those tests **`t.Skip`**. Wrong HTTP status or empty tokens → **`t.Fatalf`** (product/fixture failure, not “environment missing”).

After each integration/E2E test, `t.Cleanup` deletes created users by email (`ON DELETE CASCADE` clears links, refresh tokens, and verification tokens). Redis keys are not cleared.

Owner-scoped routes return **404** (not **403**) when the row is missing **or** belongs to someone else, so ids cannot be enumerated via existence leaks.

## Run

### Docker Compose (recommended smoke path)

```bash
docker compose up --build -d
docker compose ps
docker compose logs -f migrate api worker
```

Order: Postgres healthy → one-shot `migrate up` → `api` + `worker`. Host ports: Postgres **5433**, Redis **6380**, API **8003**. Inside the network, services use `postgres:5432` / `redis:6379` — not `localhost`.

Published API: `http://localhost:8003` (health: `/api/v1/health`, Swagger: `/swagger/index.html`).

Stop: `docker compose down` (add `-v` only if you intend to wipe the Postgres volume).

After changing `.env` values used by Compose: `docker compose up -d --force-recreate api worker`.

### Local (Air)

Two processes. Same `.env` / host `REDIS_ADDR`.

API (terminal 1):

```bash
air
```

Air builds `./cmd/shortener-api` into `tmp/` and restarts on `.go` changes.

Without Air:

```bash
go run ./cmd/shortener-api
```

Worker (terminal 2):

```bash
go run ./cmd/shortener-worker
```

If the worker is down, redirects still **307**. `clicks` and `status = expired` wait until it is up. Notes sit in Redis (`asynq:{default}:pending` is a **list** — `LRANGE`, not `GET`).

API base (default port): `http://localhost:8003`

## Auth

Passwords are stored with **bcrypt** (length **8–72**; 72 is bcrypt’s byte limit). Login looks up by **email or username** (at least one required after trim; values are lowercased to match register). If both are sent, **email wins**. Soft-deleted users (`deleted_at IS NOT NULL`) are treated as unknown (**401**). Wrong user or password → **401** `"Invalid credentials."` Correct password but `email_verified_at IS NULL` → **403** `"Please verify your email"` (no JWTs). Duplicate email/username on register → **409**. Unexpected DB errors on register → **500**.

**Email verification:** on register the API generates 32 random bytes (`crypto/rand`), hex-encodes them (64 chars), stores **SHA-256 hex** in `email_verification_tokens` (`expires_at` = now + 24h), and logs a link like `http://localhost:8003/api/v1/auth/verify-email?token=<raw>` (stand-in for email). `POST /auth/verify-email?token=…` looks up by hash (`expires_at > NOW()`), sets `users.email_verified_at`, and deletes that user’s verification rows. Already verified → **200** and cleanup. `POST /auth/resend-verification` takes `{ "email" }`; unknown or already-verified emails still get a generic **200** (`If that email exists, a link was sent`); unverified users get old tokens deleted, a new hash inserted, and a new link logged.

Successful login (**200**) returns `data.user` (no password hash; model tag `json:"-"`), `data.accessToken`, and `data.refreshToken`. Both are HS256 JWTs with a `tokenType` claim (`access` or `refresh`). Lifetimes come from `ACCESS_EXPIRATION` / `REFRESH_EXPIRATION` (seconds).

The **refresh** raw string is hashed with **SHA-256** (hex) and inserted into `refresh_tokens` **synchronously** on login (and again on each successful refresh). Access tokens are not stored in the DB. Verification tokens use the same hash style but are **not** JWTs.

Send the **access** token on every `/api/v1/links` request:

```http
Authorization: Bearer <accessToken>
```

The scheme is `Bearer` (capital B) plus a space. Claims: `id`, `email`, `username`, `exp`, `tokenType`. Middleware checks HS256, validity, and `tokenType == access`, then `c.Set("user_id", id)`. A refresh JWT in `Authorization` is rejected. Handlers never take `user_id` from JSON.

| Endpoint | Auth | Body / query | Result |
|---|---|---|---|
| `POST /api/v1/auth/verify-email` | No | query `token` | Hash → lookup → set `email_verified_at` → delete tokens. Idempotent if already verified |
| `POST /api/v1/auth/resend-verification` | No | `{ "email": "…" }` | Replace tokens + log new link, or generic 200 (no account leak) |
| `POST /api/v1/auth/refresh` | No | `{ "refresh_token": "…" }` | Validates hash (not revoked, not expired), loads user, **deletes** old refresh row, issues new access + refresh, persists new hash (**rotation**). Returns both tokens |
| `POST /api/v1/auth/logout` | No | `{ "refresh_token": "…" }` | Hashes body → sets `revoked_at`. Access may already be expired; do not require Bearer |

Unknown / expired verification or refresh → **401**. Do not put refresh tokens on link routes. Verify is **POST** with a query param (opening the logged URL in a browser is GET → **404**).

## HTTP API

Base URL (default): `http://localhost:8003`

JSON as `Content-Type: application/json`. Interactive docs: `/swagger/index.html`.

### Conventions

Success (except delete and redirect):

```json
{ "status": true, "message": "...", "data": {} }
```

Error (general):

```json
{ "status": false, "message": "..." }
```

JSON **bind / validation** errors (**400**) add an `errors` array. `field` uses the request’s **`json` tag** name (not the Go struct field):

```json
{
  "status": false,
  "message": "Bad request",
  "errors": [
    { "field": "email", "message": "email must be a valid email address." },
    { "field": "password", "message": "password must be at least 8 characters long." }
  ]
}
```

Malformed JSON (not a validator field failure) still returns **400** with `status` / `message` and no `errors` list. Business errors (401 / 403 / 409 / …) keep the flat `{ status, message }` shape.

`expires_at` is **RFC3339 only** (example `2027-04-08T00:00:00Z`). Date-only strings are rejected. Create uses `*time.Time` (RFC3339, or omit/`null`). PATCH also accepts JSON `null` / blank strings to clear expiry.

`max_clicks` is a JSON integer (≥ 5) or omit/`null` (unlimited). PATCH `{ "max_clicks": null }` clears the cap. `status` on write is `active` or `disabled` only.

**401** — missing/invalid Bearer token (link API).  
**429** (create and public redirect only):

```json
{ "status": false, "message": "Too many requests." }
```

| Method | Path | Auth | Action |
|---|---|---|---|
| GET | `/api/v1/health` | No | Readiness (API + Postgres + Redis) |
| POST | `/api/v1/auth/register` | No | Register (+ verification token) |
| POST | `/api/v1/auth/login` | No | Login (access + refresh; requires verified email) |
| POST | `/api/v1/auth/verify-email` | No | Verify email (`?token=`) |
| POST | `/api/v1/auth/resend-verification` | No | Resend verification link |
| POST | `/api/v1/auth/refresh` | No | Rotate refresh; new access + refresh |
| POST | `/api/v1/auth/logout` | No | Revoke refresh |
| POST | `/api/v1/links` | Bearer | Create |
| GET | `/api/v1/links` | Bearer | List **your** links (paginated) |
| GET | `/api/v1/links/{id}` | Bearer | Get by id (your row) |
| GET | `/api/v1/links/code/{shortCode}` | Bearer | Get by short code (your row) |
| PATCH | `/api/v1/links/{id}` | Bearer | Update |
| DELETE | `/api/v1/links/{id}` | Bearer | Delete |
| GET | `/{shortCode}` | No | Public redirect |

### `GET /api/v1/health`

Pings Postgres and Redis with a short timeout (readiness). No auth.

**200** — both dependencies ok:

```json
{
  "status": true,
  "service_status": "ok",
  "checks": { "postgres": "ok", "redis": "ok" },
  "message": "💪 Shortener API is up and running!"
}
```

**503** — one or both down (`checks` marks `"error"` per dependency):

```json
{
  "status": false,
  "service_status": "unavailable",
  "checks": { "postgres": "ok", "redis": "error" },
  "message": "Service unavailable"
}
```

### `POST /api/v1/auth/register`

```json
{
  "email": "hello@hi.com",
  "password": "myPass123",
  "username": "randomgee"
}
```

Email, password (8–72), username (3–30) required. Email and username are stored trimmed and lowercased. `email_verified_at` stays `NULL`. A verification token hash is inserted and the raw link is **logged** (check API stdout / Air).

**201** — `data` is the user (`id`, `email`, `username`, timestamps; no password hash).  
**400** — bind/validation (structured `errors` when field tags fail). **409** — email or username taken. **500**.

### `POST /api/v1/auth/login`

```json
{
  "email": "hello@hi.com",
  "password": "myPass123"
}
```

Or `username` instead of `email`. If both are present, email is used. Password is required (8–72).

**200** — `{ "status": true, "data": { "user": { ... }, "accessToken": "eyJ...", "refreshToken": "eyJ..." } }`.  
**400** — neither email nor username, or bind/validation. **401** — unknown, soft-deleted, or bad password. **403** — password OK but email not verified. **500**.

### `POST /api/v1/auth/verify-email`

Query param (required): `token` — the raw opaque string from the logged link (not a JWT).

```text
POST /api/v1/auth/verify-email?token=<64-char-hex>
```

No JSON body. Use Swagger Try it out, curl, or Postman — not a browser address bar (that is GET).

**200** — `{ "status": true, "message": "Email verified successfully" }` or `"Email already verified"`. Tokens for that user are deleted.  
**400** — missing/blank token. **401** — invalid or expired hash / user gone. **500**.

### `POST /api/v1/auth/resend-verification`

```json
{ "email": "hello@hi.com" }
```

Email is trimmed and lowercased. Always returns the same success message when the email is unknown or already verified (no account enumeration).

**200** — `{ "status": true, "message": "If that email exists, a link was sent" }` (new link logged when a resend actually ran).  
**400** — bind/validation. **500**.

### `POST /api/v1/auth/refresh`

```json
{ "refresh_token": "eyJ..." }
```

No Bearer header. Body field is `refresh_token` (snake_case).

**200** — `{ "status": true, "message": "...", "data": { "accessToken": "...", "refreshToken": "..." } }`. Client must replace the stored refresh; the previous one is deleted.  
**400** — missing/invalid body. **401** — unknown, revoked, expired, or user gone. **500**.

### `POST /api/v1/auth/logout`

```json
{ "refresh_token": "eyJ..." }
```

**200** — `{ "status": true, "message": "Refresh token revoked successfully" }` (`revoked_at` set on the row).  
**400** — bind. **401** — hash not found. **500**.

### `POST /api/v1/links`

Create a short link owned by the JWT user. `long_url` required (`url`, max 2048). `expires_at` optional; if set, must be in the future. `short_code` optional (`alphanum`, min 3, max 20). Omit it (or send empty) to generate a 10-character code. `max_clicks` optional (integer ≥ 5); omit or `null` means unlimited. `status` optional (`active` or `disabled`); omit means `active`. Do not send `expired`. Do not send `user_id`.

```json
{
  "long_url": "https://example.com/very/long/path",
  "expires_at": "2027-04-08T00:00:00Z",
  "short_code": "docs",
  "max_clicks": 50,
  "status": "active"
}
```

Custom codes are trimmed and lowercased. Reserved names (`api`, `health`, `links`, `swagger`) are rejected so they cannot shadow `/api`, `/health`, `/links`, or `/swagger`.

**201** — `data` is the link (`id`, `long_url`, `short_code`, `expires_at`, `clicks`, `status`, `max_clicks`, `user_id`, `created_at`, `updated_at`).  
**400** — validation. **401**. **409** — custom `short_code` already taken. **422** — reserved `short_code`. **429** — per-IP create limit. **500** — server/DB, including after three unique collisions on a **generated** code.

Share `http://localhost:8003/{short_code}` using `data.short_code`.

### `GET /api/v1/links`

Query (all optional):

| Name | Default | Notes |
|---|---|---|
| `page` | `1` | Must be > 0 or the default is kept |
| `limit` | `10` | Capped at `100` |

Lists **your** rows only (including disabled and expired), newest first. `total` is `COUNT(*)` for that `user_id`. Public redirect still returns **410** for dead links.

**200** — `{ status, message, data, total, totalPage, page, limit }`.  
**401**. **500**.

### `GET /api/v1/links/{id}`

`id` is a numeric path param (`int64`).

**200** — one of **your** links (disabled and expired rows are returned; public redirect still **410**).  
**400** — `id` not an integer. **401**. **404** — no row **or** the row belongs to someone else. **500**.

### `GET /api/v1/links/code/{shortCode}`

Owner JSON lookup. Path param is matched **exactly** as stored (generated codes are mixed-case; custom codes were lowercased on create).

**200** — your link. **401**. **404** — unknown or not yours. **500**.

This is not the public redirect. Visitors use `GET /{shortCode}`.

### `PATCH /api/v1/links/{id}`

JSON **body is required**. At least one of `long_url`, `expires_at`, `status`, or `max_clicks` must be present (`expires_at` and `max_clicks` count as present even when `null`).

```json
{ "long_url": "https://example.com/new" }
```

Pause a link:

```json
{ "status": "disabled" }
```

Clear expiry or the click cap (same endpoint):

```json
{ "expires_at": null }
```

```json
{ "max_clicks": null }
```

For `expires_at`, `""` and whitespace-only strings are treated as null. For `max_clicks`, send a JSON integer or `null` (not a string). **Omit** a field to leave the stored value unchanged.

`status` may be `active` or `disabled` only. A set `max_clicks` must be ≥ 5.

**200** — updated link in `data`. After a successful update, Redis key `link:{short_code}` is deleted so the next public hit reloads from Postgres. A failed `DEL` is logged; the PATCH still **200**.

**400** — bad id, bind/validation, or empty patch. **401**. **404**. **500**.

### `DELETE /api/v1/links/{id}`

**204** — empty body (success). The row is removed with `DELETE … RETURNING short_code`; that code is used to `DEL link:{short_code}`. Failed `DEL` is logged; the client still gets **204**.  
**400** — bad id. **401**. **404** — no row or not yours. **500**.

### `GET /{shortCode}`

Public. Not under `/api/v1`. Gin param name is `shortCode`. Lookup is by `short_code` (exact match). No JWT.

Redis is tried first (`GET link:{shortCode}`). `redis.Nil` is a miss (not logged). Other Redis errors are logged; lookup continues in Postgres. Bad JSON in cache is logged and treated as a miss. After a Postgres hit, a JSON blob (no `clicks`) is `SET` with TTL **1 hour**. Cache/Set failures never fail the redirect.

**404** — no row (Postgres; unknown codes are not cached).  
**410** — row exists but is not live. No increment job is enqueued. Time/`status` gates use cached fields when present. Cached `clicks` is always 0, so a click-cap 410 on this request is unreliable; the worker `UPDATE` (`clicks < max_clicks`) is the real cap.

| Cause | Message |
|---|---|
| `status` is `disabled` | `This link has been disabled.` |
| Clock expiry, `status` is `expired`, or cached `clicks` already at `max_clicks` | `This link has expired.` |

**307** — live link. `Location` is `long_url`. Then a `redirect_increment` note is enqueued (fail open). The worker runs `clicks = clicks + 1` where `status = 'active'`, the row is not past `expires_at`, and `max_clicks` is null or `clicks < max_clicks`. 0 rows on that `UPDATE` is acked (no retry), not a 410 to the visitor.  
**429** — per-IP redirect limit. **500**.

```text
http://localhost:8003/{short_code}
```

## Short codes

`shortcode.Generate(n)` draws `n` random bytes (`crypto/rand`) and maps each byte onto a 62-character alphabet (`0-9`, `a-z`, `A-Z`). The argument is the **output length**: when `short_code` is omitted, create calls `Generate(10)` (**10 characters**). The `links.short_code` column is `VARCHAR(64)` with a `UNIQUE` constraint.

Custom create: client sends `short_code` → trim + lowercase → reject reserved (`api`, `health`, `links`, `swagger`) with **422** → `INSERT`. Duplicate custom code is **409** (no retry). Generated codes still retry up to **3** times on `23505`.

`Generate` does not talk to the database. Uniqueness is the unique index, not a `SELECT` before insert.

## Redis cache

Redirect-only, cache-aside (`github.com/redis/go-redis/v9`). Startup `Ping` uses `REDIS_ADDR`; failure exits the process. A Redis outage **after** startup does not 500 the public path: GET errors fall through to Postgres; SET/DEL errors are logged.

| Key | Value | TTL | Written | Deleted |
|---|---|---|---|---|
| `link:{shortCode}` | JSON of `long_url`, `expires_at`, `max_clicks`, `status` | 1 hour | after a Postgres redirect lookup | successful PATCH and DELETE |
| `rl:create:{ip}` / `rl:redirect:{ip}` | integer hit count | window (see rate limiting) | `INCR` on limited routes | expires with the window |

`clicks` stays in Postgres. The increment `UPDATE` runs in the **worker**, not in the redirect handler. Owner JSON GET/list does not read this cache. Rate-limit keys are not the link cache; do not `DEL` them on PATCH/DELETE. asynq uses the same Redis under `asynq:…` keys (not `GET redirect_increment` — that string is a task type, not a key).

## Rate limiting

Live path: Redis **fixed window** (`INCR`, `Expire` only when the count is `1`). One counter per client IP (`c.ClientIP()`) and route prefix so create and redirect do not share a budget. Health, auth, list, get, patch, and delete are **not** limited. Two API processes share the same Redis keys.

| Route | Key | Max | Window |
|---|---|---|---|
| `POST /api/v1/links` | `rl:create:{ip}` | 10 | 1 minute |
| `GET /{shortCode}` | `rl:redirect:{ip}` | 6 | 1 second |

Over limit → **429** `{ "status": false, "message": "Too many requests." }`. The handler (and Postgres) does not run.

`INCR` never returns `redis.Nil` (a miss is count `1`). If `INCR` fails after startup, the error is logged and the request is **allowed** (fail open). If `Expire` fails, that is logged; the request still goes through the max check. A key left without a TTL can 429 that IP until Redis drops it.

At the edge of a window an IP can fire `max` at the end of one window and `max` again at the start of the next. That is expected for fixed window.

`rate_limiter_middleware.go` is the old in-process token bucket (`golang.org/x/time/rate`). It is **not** attached in the router. Locally, curl and the browser often share `127.0.0.1`, so they share one create counter. Behind a reverse proxy, configure Gin trusted proxies or every client may look like one IP.

## asynq

Same `REDIS_ADDR` as cache/rate limit. The API holds an `asynq.Client` (`queue.NewClient`). The worker holds an `asynq.Server` (`Concurrency: 5`) and an `asynq.Scheduler` (`scheduler.Run` in a goroutine so `srv.Run` can block). `HandleFunc` is a local map of task type → function; it does not write Redis.

| Type | When it is enqueued | Payload | Worker |
|---|---|---|---|
| `redirect_increment` | live public redirect, after 410 gates | JSON `{ "short_code": "…" }` | `IncrementClickCount`; `ErrNoRows` → ack (`nil`), other errors retry |
| `expire_link` | scheduler cron `*/1 * * * *` (every minute, UTC) | none | `ExpireLink` sweep: `status = expired` where `active` and `expires_at <= NOW()`; `Exec` errors retry; 0 rows is success |
| `clear_expired_refresh` | scheduler cron `0 0 * * *` (daily midnight UTC) | none | `DeleteExpiredRefreshTokens` |

`ExpireLinkTask` sets `MaxRetry(5)` and `Timeout(20s)`. Increment uses asynq defaults if you set nothing on `NewTask`. Refresh hashes are persisted **in the login/refresh handlers**, not via asynq.

Inspect (CLI, same Redis): `asynq ls default`, `asynq stats`, `asynq cron ls` (worker must be up for cron). Pending notes are a Redis **list**: `LRANGE asynq:{default}:pending 0 -1`, not `GET`.

## Swagger

Comments live on the handler functions. Generated files: `cmd/shortener-api/docs/`.

UI: `http://localhost:8003/swagger/index.html`

Link operations use `@Security BearerAuth`. Scheme is declared in `main.go` (`@securityDefinitions.apikey`, header `Authorization`). Auth is **not** a Parameters field: use **Authorize** (top right). Paste `Bearer <accessToken>` (word `Bearer`, space, **access** JWT from login/refresh — not the refresh token). Hard-refresh if the lock does not appear after `swag init`. Confirm the running spec at `/swagger/doc.json` contains `securityDefinitions`.

After you change `// @Router` / `// @Param` / `// @Security` comments:

```bash
swag init -g ./cmd/shortener-api/main.go -o ./cmd/shortener-api/docs --parseInternal
```

`--parseInternal` is required because handlers sit under `internal/`.

### BasePath `/`

CRUD, auth, and the public redirect do not share one prefix, so BasePath is `/`:

- `// @BasePath /` in `main.go`
- `docs.SwaggerInfo.BasePath = "/"` at runtime (this overrides the comment if they differ)

Documented URL = BasePath + `@Router`. With BasePath `/`, `@Router` must be the **full** path Gin actually serves:

| Operation | `@Router` |
|---|---|
| Health | `/api/v1/health [get]` |
| Register / login | `/api/v1/auth/register [post]` / `/api/v1/auth/login [post]` |
| Verify email / resend | `/api/v1/auth/verify-email [post]` / `/api/v1/auth/resend-verification [post]` |
| Refresh / logout | `/api/v1/auth/refresh [post]` / `/api/v1/auth/logout [post]` |
| Create / list | `/api/v1/links [post]` / `[get]` |
| Get / patch / delete | `/api/v1/links/{id} [...]` |
| Get by code | `/api/v1/links/code/{shortCode} [get]` |
| Redirect | `/{shortCode} [get]` |

Swag uses `{shortCode}`, not Gin’s `:shortCode`. Path type for a short code is `string`, not `int`.

Do not document the redirect as `/api/v1/links/{shortCode}` — that is not the live route.

## Data model

Table `users` (migration `000004`):

| Column | Notes |
|---|---|
| `id` | UUID, `gen_random_uuid()` |
| `email` | unique, non-empty |
| `password_hash` | bcrypt, never returned on register/login JSON |
| `username` | unique, non-empty |
| `deleted_at` | nullable soft delete; login/get-by-email/username/id require `deleted_at IS NULL` |
| `email_verified_at` | nullable timestamptz (`000008`); `NULL` = unverified; login requires non-null |
| `created_at` / `updated_at` | defaults |

`UNIQUE` on email and username already creates indexes. Extra duplicate indexes were dropped in `000006`.

Table `links`:

| Column | Notes |
|---|---|
| `id` | `BIGSERIAL` |
| `long_url` | non-empty, max 2048 chars |
| `short_code` | unique, non-empty, max 64 |
| `expires_at` | nullable timestamptz |
| `status` | enum `active` / `disabled` / `expired`; `NOT NULL DEFAULT 'active'` |
| `max_clicks` | nullable bigint; `NULL` = unlimited; if set, must be `> 0` (API create/PATCH also require ≥ 5) |
| `clicks` | default 0; worker increments after a live 307 (`redirect_increment`); not on 410 |
| `user_id` | UUID `NOT NULL REFERENCES users(id) ON DELETE CASCADE` (`000005`) |
| `created_at` / `updated_at` | default `NOW()`; PATCH sets `updated_at = NOW()` |

Indexes (migration `000002`): `expires_at` (partial, non-null), `clicks`, `created_at DESC`.  
Index (migration `000003`): `status`. Enum type `link_status` is created in `000003`.  
Index (migration `000005`): `user_id` (FK, not unique — many links per user).

Table `refresh_tokens` (migration `000007`):

| Column | Notes |
|---|---|
| `id` | `SERIAL` PK |
| `user_id` | UUID `NOT NULL REFERENCES users(id) ON DELETE CASCADE` |
| `token_hash` | SHA-256 hex of the raw refresh JWT; `UNIQUE NOT NULL` |
| `expires_at` | `NOT NULL` (aligned with refresh JWT lifetime) |
| `revoked_at` | nullable; set on logout |
| `created_at` | default `NOW()` |

Indexes: `user_id`; `UNIQUE` on `token_hash` (lookup on refresh/logout). Optional index on `expires_at` for the daily sweeper.

Table `email_verification_tokens` (migration `000009`):

| Column | Notes |
|---|---|
| `id` | UUID PK, `gen_random_uuid()` |
| `token_hash` | SHA-256 hex of the raw opaque token; `UNIQUE NOT NULL` (never return raw/hash in JSON) |
| `user_id` | UUID `NOT NULL REFERENCES users(id) ON DELETE CASCADE` |
| `expires_at` | `NOT NULL`; app sets now + 24h on insert (table default also 24h) |
| `created_at` | default `NOW()` |

Index: `user_id` (delete-all-for-user on verify/resend). Lookup filters `token_hash` + `expires_at > NOW()`.

## License

MIT (see Swagger metadata in `cmd/shortener-api/main.go`).
