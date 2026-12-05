# Frozen Shake Cash Tracker

A daily cash book for running several milkshake shops. For each shop you record
one revenue total per day, the day's expenses, and cash handed to partners. The
app shows **cash in hand = revenue − expenses − handovers**.

It's an installable PWA that works offline, backed by a Go API and PostgreSQL.

```
React PWA (Vite + React Router, TypeScript)   Today · History · Partners · Settings
   │  service worker: app shell + cached reads · offline write queue (src/sync.ts)
   ▼
Go REST API (net/http, pgx)                   auth · shop isolation · validation
   ▼
PostgreSQL                                    NUMERIC money · per-shop constraints
```

## Quick start (Docker)

```bash
cp .env.example .env        # optional; defaults work for local use
docker compose up --build
```

Sign-in is by phone number and SMS code (Firebase phone auth). There is no
sign-up: add yourself first (see [Users and shops](#users-and-shops)), then open
<http://127.0.0.1:8080>. For local testing, add a test number with a fixed code
in the Firebase console (Authentication → Sign-in method → Phone → Phone
numbers for testing) and add `127.0.0.1` to Authentication → Settings →
Authorized domains.

## Users and shops

Only the admin creates users, shops and memberships, directly in the database
(psql, or Neon's SQL editor). A user can sign in only if their `phone` is set,
in E.164 form (`+91` followed by 10 digits).

```sql
-- Add a user
INSERT INTO users (phone, name) VALUES ('+919876543210', 'Asim');

-- Create a shop owned by that user (adds the default expense categories;
-- partners are added in the app)
SELECT create_shop('+919876543210', 'Frozen Shake MG Road');

-- Give another user access to a shop
INSERT INTO shop_members (shop_id, user_id, role)
SELECT s.id, u.id, 'member' FROM shops s, users u
WHERE s.name = 'Frozen Shake MG Road' AND u.phone = '+919812345678';

-- Revoke access
DELETE FROM shop_members WHERE user_id = '…' AND shop_id = '…'; -- one shop
UPDATE users SET phone = NULL WHERE id = '…';                   -- block sign-in now, keep history

-- Delete a shop and all of its records
DELETE FROM shops WHERE id = '…';
```

A signed-in user who isn't a member of any shop sees "No shop assigned yet".

## Local development

Requirements: Go 1.26+, Node 22+, Docker (for Postgres).

```bash
# 1. Database
docker run -d --name fs-dev-db -p 55433:5432 \
  -e POSTGRES_USER=frozen -e POSTGRES_PASSWORD=frozen -e POSTGRES_DB=frozen postgres:17-alpine

# 2. API on :8080 (migrations run automatically at startup)
cd backend
DATABASE_URL='postgres://frozen:frozen@localhost:55433/frozen?sslmode=disable' go run .

# 3. Web on :5173 (proxies /api to :8080)
cd frontend
npm install
npm run dev
```

The service worker only registers in production builds. To test offline mode
locally, use `npm run build && npm run preview`, which serves on :4173 and
proxies `/api` the same way.

### Tests

```bash
# Backend integration tests: tenant isolation, cash math, idempotent replay, auth.
# They DROP the public schema of the target DB, so use a throwaway database.
docker exec fs-dev-db psql -U frozen -c 'CREATE DATABASE frozen_test'
cd backend
TEST_DATABASE_URL='postgres://frozen:frozen@localhost:55433/frozen_test?sslmode=disable' go test ./...

# Frontend unit tests: paise math, timezone dates
cd frontend && npm test
```

## Configuration (API)

| Variable | Default | |
|---|---|---|
| `DATABASE_URL` | `postgres://frozen:frozen@localhost:55433/frozen?sslmode=disable` | |
| `ADDR` | `:8080` | Listen address |
| `COOKIE_SECURE` | `false` | Set to `true` behind HTTPS |
| `FIREBASE_PROJECT_ID` | `frozen-shake` | Firebase project whose phone-auth ID tokens are accepted. Must match `frontend/src/firebase.ts` |
| `GOOGLE_SA_JSON`, `GOOGLE_SHEETS` | – | Google Sheets mirror, below |

### Google Sheets mirror

Each shop can have a Google Sheet that mirrors all of its data: a Summary tab
(all-time totals, month by month, by category, by partner, salaries by staff),
then Daily, Expenses, Salaries, Handovers, Staff, Leaves, Cash counts and
Categories. About 15 seconds after any change, the API rebuilds the app's tabs
from the database in one atomic update (`backend/sheets.go`). It's one-way:
edits in those tabs are overwritten. Your own tabs are never touched.

1. In Google Cloud: create a project, enable the **Google Sheets API**, create
   a service account and download a JSON key for it.
2. Set `GOOGLE_SA_JSON` to the key's contents.
3. Share each shop's sheet with the service account's `client_email` as
   **Editor**. The API also logs this email at startup.
4. Set `GOOGLE_SHEETS=shopId=https://docs.google.com/spreadsheets/d/…,shopId=…`.
   Open `/api/shops` while signed in to see your shop ids.

Every linked shop syncs once at startup. Errors go to the API log.

## Production deployment

Free deployment guides:
- [docs/DEPLOY.md](docs/DEPLOY.md): Render + Neon. No card needed. Uses the
  root `Dockerfile`, where one container serves the API and the PWA, together
  with `render.yaml`.
- [docs/DEPLOY-VPS.md](docs/DEPLOY-VPS.md): your own always-on VM (Oracle
  Always Free) with Docker Compose + Caddy.

`web` is nginx. It serves the built PWA, proxies `/api` to the `api` service on
the same origin, sends security headers and a CSP, and stops `sw.js` and the
manifest from being cached so updates roll out. `docker-compose.prod.yml` adds
Caddy in front for automatic HTTPS.

## How it works

**Multi-shop isolation.** Every `/api/shops/{shopId}/…` request first goes
through one membership check (`backend/shops.go` → `shop()`). Another user's
shop id returns 404. Each query is then scoped by `shop_id`. Composite foreign
keys `(shop_id, category_id)` and `(shop_id, partner_id)` make cross-shop
references impossible at the database level. `TestTenantIsolation` covers this.

**Money and dates.** Amounts are validated as decimal strings and stored as
`NUMERIC(12,2)`. The client does its math in integer paise. Business dates are
plain `DATE` values. "Today" is computed in the shop's timezone (Asia/Kolkata
by default) and never derived from UTC.

**History survives renames.** Each expense and handover stores a copy of the
category or partner name it was recorded with. Categories and partners are only
ever deactivated, never deleted.

**Offline.**
- The service worker (`frontend/public/sw.js`) precaches the app shell and
  serves API reads network-first with a cache fallback, so screens you've opened
  before stay readable offline.
- Every write goes through a local queue (`frontend/src/sync.ts`) stored on the
  device. The queue shows pending changes immediately and replays them in order
  when the connection returns.
- Replays are idempotent: client UUIDs act as idempotency keys, revenue is an
  upsert, and deletes are idempotent. Retrying never creates duplicates.
- Changes the server rejects stay on the device and are marked **Not saved**,
  so you can retry or discard them. Nothing is dropped silently.

API reference: [docs/API.md](docs/API.md).

## Project layout

```
backend/            Go API
  main.go           config, migrations runner, routes
  auth.go           phone sign-in (Firebase ID token check), sessions
  shops.go          shop read/update + tenant middleware
  records.go        revenue, expenses, handovers, categories, partners, history
  export.go         PDF statement (fpdf, with the Inter font embedded from fonts/)
  httpx.go          JSON/errors/validation helpers
  migrations/       SQL migrations (embedded)
  api_test.go       integration tests
frontend/           React PWA
  public/           manifest, service worker, icons
  src/pages/        Today, History, Partners, Settings, auth screens
  src/sync.ts       offline queue
  src/lib.ts        money/date helpers (+ lib.test.ts)
docker-compose.yml  db + api + web
```
