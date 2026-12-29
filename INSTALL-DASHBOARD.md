# Dashboard add-on for Distributed API Rate Limiter

## What this add-on does
- Adds a browser dashboard at `/` on both API instances.
- Shows health for API 1 (`localhost:8081`) and API 2 (`localhost:8082`).
- Sends requests to `/api/data` and `/api/heavy`.
- Uses the same `X-User-ID` across instances to demonstrate shared Redis quota.
- Displays HTTP status, rate-limit headers, retry-after, and recent requests.

## Install
1. Stop the running Compose stack from your project root:
   `docker compose down`
2. Extract this ZIP into the root of your existing project folder, preserving folders.
   It adds `cmd/server/web/` and replaces `cmd/server/main.go` with the dashboard-enabled version.
3. In PowerShell, from the project root, run:
   `gofmt -w .\cmd\server\main.go`
   `go test ./...`
   `docker compose up --build -d`
4. Open either:
   - http://localhost:8081/
   - http://localhost:8082/

## Notes
- The dashboard is embedded into the Go binary, so the existing Dockerfile's `COPY . .` build step includes it automatically.
- CORS is restricted to the four local development origins on ports 8081 and 8082, so the page can query the other local API instance.
- No third-party JavaScript library is required. Google Fonts are optional; the dashboard falls back to system fonts if unavailable.
- The token capacity/refill display reflects the current Docker Compose settings (capacity 5, refill 1 token every 2 seconds).
