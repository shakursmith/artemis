# Artemis Cleanup Plan — remove Fire TV and Wyze camera code

**Status:** DONE (2026-12-06). `go build`, `go vet` and `go test ./...` pass.

### Outcome / decisions made
- Deleted `firetv/`, `camera/`, `handlers/firetv.go`, `handlers/camera.go`, their
  routes, startup health checks and config fields. `/api/firetv/*` and
  `/api/cameras*` now return 404.
- **Existing device rows:** the local `pantheon.db` only contained `govee_light`
  devices, so no data migration was written. If another environment has
  `fire_tv` / `wyze_camera` rows, toggling them now returns 400
  "unsupported device type" (previously a fake success); they can be deleted
  from the app.
- Default room templates (`room_template.go`) no longer contain TV, monitor or
  camera elements. This matches Apollo's bundled JSON (already on main).
- Remaining mentions of fire_tv/wyze_camera are only in the regression test
  `TestToggleDevice_UnsupportedTypes`.
**Why:** The `wyze-bridge` submodule and the Fire TV service are gone from
pantheon. Artemis still compiles against them, so new devs see dead endpoints,
config, and startup warnings. We are focusing on the MVP.
**Out of scope:** Govee. It stays, but is now optional (see "Already done").

## Already done
- `GOVEE_API_KEY` is no longer required: `config.Validate()` returns nil and
  `main.go` skips Govee clients when the key is empty (Govee endpoints return
  `[]` / "no clients"). Test: `config/config_test.go::TestValidate_GoveeOptional`.
- `WYZE_BRIDGE_*` removed from `.env` and `.env.example`.

## Step 1 — Delete packages and handlers
- `firetv/` (client.go, models.go)
- `camera/` (client.go, models.go)
- `handlers/firetv.go`, `handlers/camera.go`

## Step 2 — main.go
- Remove imports of `firetv` and `camera`.
- Remove the "Fire TV" and "Wyze Camera Bridge" blocks (client init, health
  checks that log warnings on every boot, and the routes
  `/firetv/discover|pair|command`, `/cameras`, `/cameras/stream`).
- Remove the matching lines in the startup endpoint printout.

## Step 3 — config/config.go
- Remove fields `FireTVServiceURL`, `WyzeBridgeURL`, `WyzeBridgeAPIKey` and
  their `getEnv` calls.

## Step 4 — handlers/device_control.go (+ tests)
- Remove the fire_tv / wyze_camera placeholder branches in toggle (and the
  doc comment mentioning them). Decide: unsupported types return the existing
  "unsupported device type" error.
- `device_control_test.go`: delete the Fire TV and camera placeholder tests
  (~11 matches); keep Govee tests.
- `device_test.go` (1 match): swap fire_tv/wyze_camera sample data for
  `govee_light` / `generic`.

## Step 5 — Data and templates
- `handlers/room_template.go` (2 matches): drop `firetv`/`camera`
  interactables from default templates. **Coordinate with Apollo** — its
  bundled JSON templates (`LivingRoom/Office/Bedroom.json`) must change in the
  same release.
- `db/models.go`, `db/migrations.go`, `db/repository_test.go`: remove the
  `fire_tv` / `wyze_camera` device_type mentions (comments, sample rows).
  **Decide first:** do existing rows with those types need a migration
  (delete or convert to `generic`)? Check `pantheon.db` locally for
  `SELECT device_type, COUNT(*) FROM devices GROUP BY 1;`.
- `contracts/`: grep for fire_tv / camera and update if present.

## Step 6 — Docs
- `README.md`: remove firetv/camera lines from the project tree (~L39-47), the
  endpoint tables (~L352-356), `FIRETV_SERVICE_URL` / `WYZE_BRIDGE_*` env rows
  (~L206-208), the device_type list (~L133), and mark `GOVEE_API_KEY` optional
  (~L204; currently says "required").
- `claude.md`: check for stale mentions.
- Also drop the local untracked `artemis` binary if it is not intended.

## Validation
```bash
cd artemis
go build ./... && go vet ./... && go test ./...
grep -rniE 'wyze|firetv|fire_tv|firestick|camera' --include='*.go' --include='*.md' --include='.env*' . 
# expect no hits
GOVEE_API_KEY= go run .      # boots with no Govee key and no warnings about Wyze/Fire TV
curl -s localhost:8080/api/cameras   # expect 404
```

## Suggested order
Apollo and Artemis can be done in either order, but ship Apollo's removal of
the Fire TV/camera UI and API calls first (or together), so no client calls a
deleted endpoint.
