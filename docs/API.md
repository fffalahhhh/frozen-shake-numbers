# Shaky — REST API

Base path: `/api`. All bodies are JSON. Authentication is an HttpOnly session
cookie (`fs_session`, SameSite=Lax) set by `POST /auth/firebase`.

## Conventions

- **Money** is a decimal string with up to 2 places (`"820.50"`). Requests may
  send a string or a JSON number; responses always return strings. Stored as
  `NUMERIC(12,2)`. Negative amounts are rejected; expenses and handovers must be > 0.
- **Dates** are calendar dates `YYYY-MM-DD` in the shop's timezone
  (default `Asia/Kolkata`). They are never converted through UTC.
- **Errors** are always shaped like this:

  ```json
  { "error": { "code": "validation", "message": "Amount must be more than ₹0" } }
  ```

  | Status | code | Meaning |
  |---|---|---|
  | 401 | `unauthorized` / `invalid_token` | Not signed in / Firebase ID token rejected |
  | 403 | `forbidden` | Signed in, but the role isn't allowed (e.g. a member editing shop details) |
  | 404 | `not_found` / `not_registered` | Not found **or not yours** (other users' shop ids always return 404) / phone number not added by the admin |
  | 409 | `conflict` | Duplicate name, or an id that belongs to another shop |
  | 422 | `validation` | Invalid input |

- **Tenant isolation:** every `/api/shops/{shopId}/…` route first checks that
  the signed-in user is a member of `shopId`. Every query is then scoped by
  `shop_id`. Composite foreign keys stop a record from referencing another
  shop's category or partner.

## Idempotency (offline sync)

The PWA saves changes locally and replays them when it's back online, so every
write is safe to repeat:

| Write | How replays stay safe |
|---|---|
| `POST …/expenses`, `POST …/handovers`, `POST …/counts` | The client sends its own UUID as `id`. This is the idempotency key. Replaying it returns the stored row with `200` instead of `201`. If the id belongs to another shop you get `409`. |
| `PUT …/revenue/{date}` | Upsert: there is exactly one row per shop per date |
| `PUT …/{id}` | Full replacement, last write wins |
| `DELETE …/expenses/{id}`, `DELETE …/handovers/{id}`, `DELETE …/counts/{id}` | Always `204`, even if the row is already gone |

## Auth

| Method & path | Body | Response |
|---|---|---|
| `POST /auth/phone/check` | `{phone}` (E.164, e.g. `+919876543210`) | `204` if the number may sign in, else `404 not_registered`. The app calls this before asking Firebase for an SMS. Limited to 5 calls a minute and 20 an hour per client IP (`429 rate_limited`) |
| `POST /auth/firebase` | `{idToken}` (Firebase phone-auth ID token) | `200 {user}` + cookie. `401 invalid_token` if the token fails verification; `404 not_registered` if the verified number isn't in `users` |
| `POST /auth/logout` | – | `204`, session deleted |
| `GET /auth/me` | – | `{user: {id, phone, name, defaultShopId}}` |

There is no sign-up and there are no passwords: the admin adds users (with a
phone) in the database. The ID token is verified with Google's public keys
(RS256, `aud`/`iss` = the Firebase project, `sign_in_provider` = `phone`), and
the sign-in must be less than 5 minutes old. Clearing a user's `phone` ends their
sessions at once. Session tokens are 256-bit random values, and only their
SHA-256 hashes are stored.

## Shops

| Method & path | Notes |
|---|---|
| `GET /shops` | `{shops: [{id, name, address, timezone, role, isDefault, createdAt}]}` |
| `GET /shops/{shopId}` | `{shop}` |
| `PUT /shops/{shopId}` | Any of `{name, address, timezone}` (owner only) and `{isDefault}` (any member; this is a per-user preference) |

Shops are created and deleted by the admin in SQL (`create_shop(owner_phone, name)`,
see the README), not through the API.
## Cash & online

Every figure is split by how it was paid. A day's revenue has a `cash` and an
`online` part (`amount` is their total). Each expense and handover has a
`method` of `cash` (the default) or `online`. Records from before the split are
all cash. List, partner and history endpoints take `?method=cash|online` to
show only one side.

## Revenue (one entry per day, split into cash + online)

| Method & path | Notes |
|---|---|
| `GET /shops/{shopId}/revenue?from=&to=&limit=` | `{revenue: [{date, amount, cash, online, updatedAt}]}`, newest date first (`limit` for "recent") |
| `PUT /shops/{shopId}/revenue/{date}` | `{cash?, online?}` (a missing part is 0) → `{revenue: {date, amount, cash, online, updatedAt}}` (upsert). The old `{amount}` is still accepted and stored as cash |

## Expenses

| Method & path | Notes |
|---|---|
| `GET /shops/{shopId}/expenses?from=&to=&categoryId=&method=&limit=` | `{items: [Expense]}`, newest first, up to 500 |
| `POST /shops/{shopId}/expenses` | `{id?, date, amount, method?, categoryId, note?}` → `201 {item}` (or `200` on replay) |
| `PUT /shops/{shopId}/expenses/{id}` | `{date, amount, method?, categoryId, note?}` → `{item}` |
| `DELETE /shops/{shopId}/expenses/{id}` | `204` |

`Expense = {id, date, amount, method, categoryId, categoryName, note, createdAt, updatedAt}`.
`categoryName` is copied onto the expense when it's created. It keeps the
original name if the category is later renamed or hidden, and only changes if
you move the expense to a different category.

## Partner handovers

Same shape as expenses, with `partnerId` / `partnerName` in place of the category fields:

| Method & path | Notes |
|---|---|
| `GET /shops/{shopId}/handovers?from=&to=&partnerId=&method=&limit=` | `{items: [Handover]}` |
| `POST /shops/{shopId}/handovers` | `{id?, date, amount, method?, partnerId, note?}` |
| `PUT /shops/{shopId}/handovers/{id}` | `{date, amount, method?, partnerId, note?}` |
| `DELETE /shops/{shopId}/handovers/{id}` | `204` |

## Cash counts

A log of physical cash counts ("I counted the drawer and found this much"). They're
for your reference only and never change any total.
`CashCount = {id, countedAt, amount, expected, note}`, where `countedAt` is an RFC 3339 timestamp and `amount` is `>= 0`. `expected` is the app's cash in hand when the count was made (it can be negative, or `null` if unknown). It is set only on create and never changed by an update.

| Method & path | Notes |
|---|---|
| `GET /shops/{shopId}/counts?limit=` | `{items: [CashCount]}`, newest first |
| `POST /shops/{shopId}/counts` | `{id?, countedAt?, amount, expected?, note?}`. `countedAt` defaults to now |
| `PUT /shops/{shopId}/counts/{id}` | `{countedAt, amount, note?}`. A missing `countedAt` resets it to now |
| `DELETE /shops/{shopId}/counts/{id}` | `204` |

## Categories & partners

Categories and partners are never hard-deleted. `DELETE` deactivates them, so
historical records keep a valid reference.

| Method & path | Notes |
|---|---|
| `GET /shops/{shopId}/categories` | `{categories: [{id, name, isDefault, active, isSalary, dueAmount, dueDay, dueIgnored}]}` |
| `POST /shops/{shopId}/categories` | `{name}`. Names are unique per shop, ignoring case |
| `PUT /shops/{shopId}/categories/{id}` | `{name?, active?}`: rename, hide or show |
| `DELETE /shops/{shopId}/categories/{id}` | Hide (`active=false`) |
| `PUT /shops/{shopId}/categories/{id}/due` | `{amount, day}` sets a monthly due (rent, bills); `{amount: null}` clears it. A due counts as paid once an expense in that category is dated in the current month |
| `PUT /shops/{shopId}/categories/{id}/salary` | `{isSalary}`: whether expenses in this category are staff salaries (Home salary reminders, Sheets "Salaries"). New shops' "Salaries" category starts marked |
| `PUT /shops/{shopId}/categories/{id}/due/ignore` | `{month: "YYYY-MM-DD"}` hides the due on Home for that month (stored as `dueIgnored`, the month's first day); `{month: null}` un-hides it |
| `GET /shops/{shopId}/partners?from=&to=` | `{partners: [{id, name, active, totalHandedOver, handoverCount}]}`. The totals respect the date range |
| `POST /shops/{shopId}/partners` | `{name}` |
| `PUT /shops/{shopId}/partners/{id}` | `{name?, active?}` |
| `DELETE /shops/{shopId}/partners/{id}` | Deactivate |

## Staff & leaves

Staff are available every day unless a leave is recorded for that date. Staff
use the same add / rename / deactivate endpoints as partners.

| Method & path | Notes |
|---|---|
| `GET /shops/{shopId}/staff` | `{staff: [{id, name, active, dueAmount, dueDay, dueIgnored}]}` |
| `POST /shops/{shopId}/staff` | `{name}` |
| `PUT /shops/{shopId}/staff/{id}` | `{name?, active?}` |
| `DELETE /shops/{shopId}/staff/{id}` | Deactivate |
| `PUT /shops/{shopId}/staff/{id}/salary` | `{amount, day}` sets a monthly salary; `{amount: null}` clears it. Home counts it paid once a Salaries expense whose note includes their name is dated in the current month |
| `PUT /shops/{shopId}/staff/{id}/salary/ignore` | Same as the category ignore, for a salary |
| `GET /shops/{shopId}/leaves?from=&to=` | `{leaves: [{staffId, date, note}]}`, newest first |
| `PUT /shops/{shopId}/staff/{id}/leaves/{date}` | `{note?}`. Marks one day off; upsert, safe to retry |
| `DELETE /shops/{shopId}/staff/{id}/leaves/{date}` | Back to available. Idempotent |

## Summary & history

Cash in hand is a **running, all-time balance**: every revenue minus every
expense minus every partner handover. Handovers are not counted as expenses.
Entries are still dated, but a single day doesn't need to balance on its own.

`GET /shops/{shopId}/summary`

```json
{
  "summary": { "revenue": "353375.00", "expenses": "330878.00", "handovers": "13205.00", "cashInHand": "9292.00" },
  "cash":    { "revenue": "203375.00", "expenses": "180878.00", "handovers": "13205.00", "cashInHand": "9292.00" },
  "online":  { "revenue": "150000.00", "expenses": "150000.00", "handovers": "0.00", "cashInHand": "0.00" },
  "since": "2026-10-03"
}
```

`cash` and `online` are the same totals for each side. Their `cashInHand`
values add up to the overall one: cash in the drawer and the online balance.

`GET /shops/{shopId}/history?from=YYYY-MM-DD&to=YYYY-MM-DD&method=` (`from`/`to` required; `method` optional, limits every figure and balance to that side)

```json
{
  "days": [
    { "date": "2026-10-14", "revenue": "1000.00", "expenses": "3000.00", "handovers": "0.00", "net": "-2000.00", "balance": "550.00" },
    { "date": "2026-10-13", "revenue": "4000.00", "expenses": "1050.00", "handovers": "500.00", "net": "2450.00", "balance": "2550.00" }
  ],
  "totals": { "revenue": "5000.00", "expenses": "4050.00", "handovers": "500.00", "net": "450.00", "openingBalance": "100.00", "closingBalance": "550.00" }
}
```

- Only dates that have some activity are returned, newest first.
- `net` is that day's revenue − expenses − handovers.
- `balance` is the cash in hand at the end of that day, counting everything
  before it.
- `openingBalance` is the cash in hand before `from`.
- `closingBalance` is `openingBalance` plus the period's `net`.

## PDF statement

`GET /shops/{shopId}/export.pdf?from=&to=&method=&sections=&items=1`

Returns an A4 PDF statement (`Content-Disposition: attachment`) for one shop and period.

| Param | |
|---|---|
| `from` | Start date. Leave it out for all time |
| `to` | End date (required) |
| `method` | `cash` or `online` limits every figure to that side, as in history |
| `sections` | Comma list of `expenses`, `handovers`, `revenue`, `days`. Empty means all of them |
| `items` | `1` lists each expense under its category and each handover under its partner. Otherwise only their totals are shown |

The first page has the summary: opening balance, revenue (split into cash and
online), expenses, handed over, net and closing balance. Expenses are grouped
by their category's current name and handovers by partner, biggest first.
Periods longer than 62 days, and all time, show revenue and the totals table
per month instead of per day. Long tables continue onto the next page with
their headings repeated, and every page carries "Page X of Y".
