# Artemis

The backend API server for Pantheon - powering environment-based integrations.

## Overview

Artemis is a Go-based HTTP server that provides API endpoints for the Apollo iOS app. It handles integration logic, state management, and communication with external services. Profile, room, and device data is persisted in a local SQLite database.

## Project Structure

```
artemis/
├── main.go              # Application entry point and server setup
├── config/              # Configuration management
│   ├── config.go       # Environment variable loading
│   └── config_test.go  # Tax provider config gating tests
├── db/                  # SQLite database layer
│   ├── database.go     # Database initialization (WAL mode, FK enforcement)
│   ├── migrations.go   # Schema definitions (profiles, rooms, devices)
│   ├── models.go       # Go structs for database entities
│   ├── repository.go   # CRUD operations for all entities
│   └── repository_test.go  # 40 tests covering all operations
├── handlers/            # HTTP request handlers
│   ├── helpers.go      # Shared JSON response utilities
│   ├── profile.go      # Profile CRUD endpoints
│   ├── room.go         # Room CRUD + beacon config endpoints
│   ├── room_template.go # Room scene template endpoint
│   ├── device.go       # Device CRUD + assign/unassign endpoints
│   ├── device_control.go # Device control: toggle, brightness, color (from room scene)
│   ├── diagnostics.go  # Beacon diagnostic report endpoints
│   ├── profile_test.go # Profile handler tests
│   ├── room_test.go    # Room handler tests
│   ├── room_template_test.go # Room template handler tests
│   ├── device_test.go  # Device handler tests
│   ├── device_control_test.go # Device control handler tests (toggle, brightness, color)
│   ├── diagnostics_test.go # Diagnostics handler tests
│   ├── lightbulb.go    # Lightbulb toggle endpoint
│   └── govee.go        # Govee smart light endpoints
├── tax/                 # TaxProvider: manual rates, Stripe Tax, fake (tests)
├── push/                # APNs push notifications for orders (MO-030)
│   ├── apns.go         # APNsSender: HTTP/2 + ES256 JWT (cached 50 min)
│   ├── log_sender.go   # LogSender: dev default when APNs isn't configured
│   ├── store.go        # push_devices table access
│   ├── dispatcher.go   # Order event → recipients/copy; async worker
│   └── format.go       # Money, "12:45 PM" in the location's timezone, "#A1B2"
├── middleware/          # HTTP middleware
│   ├── cors.go         # CORS headers for frontend requests
│   └── logging.go      # Request logging middleware
├── govee/              # Govee API client
├── .env                 # Environment configuration (not committed)
├── .env.example         # Example environment configuration
└── go.mod              # Go module dependencies
```

## Getting Started

### Prerequisites

- Go 1.24 or higher
- Git
- GCC / C compiler (required by `go-sqlite3` — comes preinstalled on macOS)

### Installation

1. Clone the repository (if not already cloned)
2. Copy the example environment file:
   ```bash
   cp .env.example .env
   ```
3. Install dependencies:
   ```bash
   go mod download
   ```

### Running the Server

Start the server with:
```bash
go run main.go
```

The server will start on the configured port (default: 8080). On startup it:
- Initializes the SQLite database (creates `./pantheon.db` if it doesn't exist)
- Runs schema migrations (safe to run repeatedly)
- Connects to external service clients (currently Govee)

```
🗄️  Database initialized at ./pantheon.db
🗄️  Database ready at ./pantheon.db
💡 Primary Govee client initialized
🚀 Starting Artemis server in development mode
📍 Server will be available at http://0.0.0.0:8080
✅ Server is listening on 0.0.0.0:8080
```

### Building for Production

Build a binary:
```bash
go build -o artemis
./artemis
```

## Database

Artemis uses SQLite for local persistence of profiles, rooms, and devices. The database is created automatically on first run.

### Schema

Three tables with foreign key relationships:

```
profiles
├── id (TEXT PK)
├── name
├── created_at
└── updated_at

rooms
├── id (TEXT PK)
├── profile_id → profiles(id) ON DELETE CASCADE
├── name
├── icon (SF Symbol name)
├── beacon_uuid (iBeacon UUID, optional)
├── beacon_major (iBeacon major, optional)
├── beacon_minor (iBeacon minor, optional)
├── created_at
└── updated_at

devices
├── id (TEXT PK)
├── profile_id → profiles(id) ON DELETE CASCADE
├── room_id → rooms(id) ON DELETE SET NULL
├── name
├── device_type ("govee_light", "generic")
├── external_id (third-party service ID, optional)
├── model (optional)
├── metadata (JSON blob, optional)
├── created_at
└── updated_at

push_devices (MO-030 — APNs tokens; one row per token, upserted)
├── token (TEXT PK, lowercase hex)
├── platform ("ios"), environment ("sandbox" | "production")
├── role ("customer" | "staff")
├── customer_id → customers(id) ON DELETE CASCADE (role = customer)
├── location_id → locations(id) ON DELETE CASCADE (role = staff)
└── created_at, updated_at, last_seen_at
```

**Cascade behavior:**
- Deleting a profile deletes all its rooms and devices
- Deleting a room unassigns its devices (sets `room_id` to NULL)

### Inspecting the Database

You can use the `sqlite3` CLI (preinstalled on macOS) to inspect the database:

```bash
# Open the database
sqlite3 pantheon.db

# Show all tables
.tables

# Show schema for a table
.schema profiles
.schema rooms
.schema devices

# List all profiles
SELECT * FROM profiles;

# List rooms with their profile
SELECT r.name, r.icon, r.beacon_uuid, p.name as profile_name
FROM rooms r JOIN profiles p ON r.profile_id = p.id;

# List devices and which room they're in
SELECT d.name, d.device_type, r.name as room_name
FROM devices d LEFT JOIN rooms r ON d.room_id = r.id;

# Pretty-print mode
.mode column
.headers on
SELECT * FROM rooms;

# Exit
.quit
```

**Tip:** The database uses WAL mode, so you can read from it while the server is running without conflicts.

### Database Configuration

| Variable | Description | Default |
|----------|-------------|---------|
| `DB_PATH` | Path to SQLite database file | `./pantheon.db` |

Set `DB_PATH=:memory:` for an ephemeral in-memory database (useful for testing).

## Configuration

All configuration is managed through environment variables. Copy `.env.example` to `.env` and modify as needed.

### Available Configuration Options

| Variable | Description | Default |
|----------|-------------|---------|
| `PORT` | Server port | `8080` |
| `HOST` | Server host address | `0.0.0.0` |
| `ENVIRONMENT` | Runtime environment (development/staging/production) | `development` |
| `API_BASE_PATH` | Base path for API routes | `/api` |
| `ENABLE_REQUEST_LOGGING` | Enable HTTP request logging | `true` |
| `GOVEE_API_KEY` | Govee API key (optional — Govee is disabled when unset) | — |
| `GOVEE_API_KEY_SECONDARY` | Second Govee account key (optional) | — |
| `DB_PATH` | SQLite database path | `./pantheon.db` |
| `TAX_PROVIDER` | Checkout tax provider: `manual` or `stripe` | `manual` |
| `STRIPE_SECRET_KEY` | Stripe secret key; required for `TAX_PROVIDER=stripe` | — |
| `APNS_KEY_PATH` | Path to the APNs Auth Key (`.p8`). Never commit it | — |
| `APNS_KEY_ID` | Key ID of that `.p8` key | — |
| `APNS_TEAM_ID` | Apple Developer Team ID | — |
| `APNS_BUNDLE_ID` | Apollo's bundle ID (sent as `apns-topic`) | — |
| `APNS_USE_SANDBOX` | `true` = send every token to the sandbox gateway (local dev) | `false` |

If any of the four `APNS_*` values (key path, key ID, team ID, bundle ID) is unset, or the key file can't be
loaded, pushes are **log-only**: the server logs each would-be push and sends nothing.

**Note:** After changing `.env`, restart the server for changes to take effect.

## API Endpoints

### Profile, Room & Device Management

| Method | Endpoint | Description |
|--------|----------|-------------|
| POST | `/api/profile` | Create a new profile |
| GET | `/api/profile/{id}` | Get profile with rooms and devices |
| GET | `/api/profiles` | List all profiles |
| PUT | `/api/profile/{id}` | Update profile name |
| DELETE | `/api/profile/{id}` | Delete profile (cascades to rooms & devices) |
| POST | `/api/profile/{profileId}/rooms` | Create a room |
| GET | `/api/profile/{profileId}/rooms` | List rooms for a profile |
| GET | `/api/room/{id}` | Get room with its devices |
| PUT | `/api/room/{id}` | Update room name and icon |
| PUT | `/api/room/{id}/beacon` | Set iBeacon config for a room |
| GET | `/api/room/{id}/template` | Get default room scene template |
| DELETE | `/api/room/{id}` | Delete room (unassigns devices) |
| POST | `/api/profile/{profileId}/devices` | Register a new device |
| GET | `/api/profile/{profileId}/devices` | List devices for a profile |
| GET | `/api/device/{id}` | Get a device |
| PUT | `/api/device/{id}` | Update device name |
| PUT | `/api/device/{id}/assign` | Assign device to a room |
| PUT | `/api/device/{id}/unassign` | Remove device from room |
| DELETE | `/api/device/{id}` | Delete a device |
| POST | `/api/device/{id}/toggle` | Toggle device on/off (routes to correct integration) |
| POST | `/api/device/{id}/brightness` | Set device brightness (0-100, Govee lights only) |
| POST | `/api/device/{id}/color` | Set device color (RGB 0-255, Govee lights only) |

#### Example: Full onboarding flow via curl

```bash
# 1. Create a profile
curl -s -X POST http://localhost:8080/api/profile \
  -H 'Content-Type: application/json' \
  -d '{"name": "Shakur"}' | jq .

# 2. Create rooms (use the profile ID from step 1)
curl -s -X POST http://localhost:8080/api/profile/<PROFILE_ID>/rooms \
  -H 'Content-Type: application/json' \
  -d '{"name": "Living Room", "icon": "sofa"}' | jq .

curl -s -X POST http://localhost:8080/api/profile/<PROFILE_ID>/rooms \
  -H 'Content-Type: application/json' \
  -d '{"name": "Office", "icon": "desktopcomputer"}' | jq .

# 3. Register a device
curl -s -X POST http://localhost:8080/api/profile/<PROFILE_ID>/devices \
  -H 'Content-Type: application/json' \
  -d '{"name": "Desk Lamp", "deviceType": "govee_light", "model": "H6160"}' | jq .

# 4. Assign device to a room
curl -s -X PUT http://localhost:8080/api/device/<DEVICE_ID>/assign \
  -H 'Content-Type: application/json' \
  -d '{"roomId": "<ROOM_ID>"}' | jq .

# 5. Set beacon config for a room
curl -s -X PUT http://localhost:8080/api/room/<ROOM_ID>/beacon \
  -H 'Content-Type: application/json' \
  -d '{"uuid": "E2C56DB5-DFFB-48D2-B060-D0F5A71096E0", "major": 1, "minor": 1}' | jq .

# 6. Get the full profile (enriched with rooms + devices)
curl -s http://localhost:8080/api/profile/<PROFILE_ID> | jq .
```

### Welcome Message & Featured Item (shop mode)

The owner's welcome message (`PUT /api/business/{id}`, `welcomeMessage`) can include `[name]` and `[featured menu item]`. `GET /api/shop-config/{locationId}` returns the raw message plus `featuredItem`, and the iOS app fills in the placeholders on the customer Home tab. See `contracts/shop-config.yaml`.

| Method | Endpoint | Description |
|--------|----------|-------------|
| GET | `/api/business/{id}/featured-item` | Current featured item + every item that can be featured |
| PUT | `/api/business/{id}/featured-item` | Set (`{"itemId":"..."}`) or clear (`{"itemId":null}`) |

```bash
# Feature an item, then check it shows up in shop-config
curl -s -X PUT http://localhost:8080/api/business/<BUSINESS_ID>/featured-item \
  -H 'Content-Type: application/json' -d '{"itemId":"<ITEM_ID>"}' | jq .featuredItem
curl -s http://localhost:8080/api/shop-config/<LOCATION_ID> | jq '{welcomeMessage, featuredItem}'
```

### Checkout Quote & Tax (shop mode)

Before showing the pay button, the app asks the server for a **price quote**:
real per-line subtotals and tax, a tax breakdown, fees, the total before tip,
and 10/15/20% tip suggestions. The client never calculates tax. Each quote is
saved in `checkout_quotes` for 15 minutes with a SHA-256 fingerprint of the
cart, so `POST /orders` can charge exactly what was quoted. See "Checkout Price
Quote" in `contracts/cart-checkout.yaml` and "Tax settings" in
`contracts/store-info.yaml`.

| Method | Endpoint | Description |
|--------|----------|-------------|
| POST | `/api/cart/{cartId}/quote` | Price the cart for pickup at `{"locationId": "..."}` |
| GET | `/api/location/{id}/tax-settings` | Location's tax rates + active provider |
| PUT | `/api/location/{id}/tax-settings` | Set `taxRatePercent` (0–20, ≤3 decimals), optional `groceryTaxRatePercent` |

**How tax is calculated** (`tax/` package, chosen by `TAX_PROVIDER`):

- **`manual` (default)** — each line is taxed by its item's `taxCategory`:
  `prepared_food` → `taxRatePercent`, `grocery` → `groceryTaxRatePercent`,
  `non_taxable` → 0. Rates are stored as integer milli-percent (9.5% = 9500);
  tax is rounded half-up **per line** and the total is the sum of lines. A
  location with no rate set returns 502 `TAX_UNAVAILABLE`. Locations that
  existed before tax settings were backfilled once with 9%.
- **`stripe`** — calls the Stripe Tax Calculations API with the store address
  and a Stripe tax code per category (`txcd_40060003` prepared food,
  `txcd_40040000` grocery, `txcd_00000000` non-taxable). The Stripe
  calculation ID is saved on the quote. **Gotcha:** Stripe returns 0 tax
  (no error) anywhere your account has no tax registration — add
  registrations in the Stripe Dashboard before switching.
- Any provider failure returns **502 `TAX_UNAVAILABLE`** — never a 0-tax quote.

Item `taxCategory` is read/written on the product catalog endpoints (omitted on
create / bulk import = `prepared_food`; omitted on update = unchanged).

```bash
# Seed shop (SEED_SHOP_DATA=true) is at 9.5% / grocery 0%
LOC=l0000000-0000-0000-0000-000000000001
curl -s -X PUT localhost:8080/api/location/$LOC/tax-settings -d '{"taxRatePercent":9.5}' | jq
curl -s -X POST localhost:8080/api/cart/<CART_ID>/quote -d "{\"locationId\":\"$LOC\"}" | jq
```

**Manual Stripe check (not in CI):** set `TAX_PROVIDER=stripe` and a test-mode
`STRIPE_SECRET_KEY`, add a test tax registration for the store's state (seed
store is Portland, OR — Oregon has no sales tax, so update the location address
to a taxing state or expect 0), restart, and request a quote: `taxProvider`
should be `stripe` and tax should match Stripe's calculation.

### Push Notifications (MO-030)

Contract: `contracts/push-notifications.yaml`.

| Method | Endpoint | Description |
|--------|----------|-------------|
| POST | `/api/push/devices` | Register/update an APNs token (upsert on `token`, 204) |
| DELETE | `/api/push/devices/{token}` | Unregister a token (204, idempotent) |

How it works:
- `push.Dispatcher` is registered in `main.go` as an order-event listener (next to SSE).
  Order creates, `PUT /order/{id}/status`, and the pending-timeout job all go through it.
- `Dispatch` only puts the event on a buffered channel; one worker goroutine builds the copy,
  looks up devices, and sends. A slow or failing APNs never delays or fails the order request.
- Recipients: new orders → staff devices at that location; accepted / ready / declined /
  cancelled → that customer's devices. No push for `preparing`, `completed`, or the
  customer's own cancel. Auto-accepted orders send the customer "accepted" and staff a
  silent "(auto-accepted)" notice.
- `APNsSender` uses stdlib `net/http` (HTTP/2 over TLS is automatic) and signs the ES256
  provider JWT by hand — no third-party APNs/JWT library. Each token goes to the gateway
  it registered with (`sandbox` / `production`).
- A `410`, `Unregistered`, or `BadDeviceToken` (from the token's own gateway) deletes the
  registration. Other errors are logged and the push is dropped (no retry queue).
- **No auth yet** — anyone can register a token for any customer/location (see the contract).

```bash
# Run the push tests
go test ./push/ ./handlers/ -run "Push|Device" -v

# Without APNs config: register a device, change an order, watch the log for
# "🔔 [push log-only] ..." lines
curl -s -X POST localhost:8080/api/push/devices \
  -d '{"token":"<64 hex chars>","platform":"ios","environment":"sandbox","role":"customer","customerId":"cu000000-0000-0000-0000-000000000001"}'
curl -s -X PUT localhost:8080/api/order/<id>/status -d '{"status":"confirmed"}'
curl -s -X PUT localhost:8080/api/order/<id>/status -d '{"status":"ready"}'   # a real device buzzes with APNs config
curl -s -X DELETE localhost:8080/api/push/devices/<token>
```

### Integration Endpoints

| Method | Endpoint | Description |
|--------|----------|-------------|
| POST | `/api/lightbulb/toggle` | Toggle lightbulb state |
| GET | `/api/govee/devices` | List all Govee devices |
| POST | `/api/govee/devices/control` | Control Govee device |
| GET | `/api/govee/devices/state` | Query device state |
| GET | `/api/health` | Health check |

### GET /api/health

Health check endpoint.

**Response:**
```json
{
  "status": "healthy",
  "service": "artemis"
}
```

## Development

### Running with Auto-Reload

For development, you can use tools like `air` for auto-reloading:
```bash
go install github.com/cosmtrek/air@latest
air
```

### Testing

Run all tests:
```bash
go test ./...
```

Run specific test packages with verbose output:
```bash
go test ./db/ -v        # 40 DB repository tests
go test ./handlers/ -v  # 58 HTTP handler tests
```

Current test coverage:
- `db/repository_test.go` — 40 tests covering all CRUD operations, cascade deletes, beacon configuration, device assignment, and full integration flows
- `handlers/profile_test.go` — Profile handler tests (create, get enriched, list, update, delete, cascade)
- `handlers/room_test.go` — Room handler tests (create, list, get enriched, update, beacon config, delete, unassign on delete)
- `handlers/device_test.go` — Device handler tests (create, list, get, update, assign, unassign, delete, full lifecycle flow)
- `handlers/room_template_test.go` — Room template handler tests (living room, office, unknown room type, not found, description field)

## Deployment

When deploying to production:

1. Set `ENVIRONMENT=production` in your `.env`
2. Configure appropriate `HOST` and `PORT` values
3. Build a production binary with `go build -o artemis`
4. Run the binary or use a process manager like systemd

## Connecting with Frontend

The frontend (Apollo) should be configured to point to this server's address. For local development:
- If testing on simulator: `http://localhost:8080`
- If testing on physical device: `http://<your-computer-ip>:8080`

Make sure CORS is enabled (it is by default) to allow the frontend to make requests.
