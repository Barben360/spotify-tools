# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Project Overview

`spotify-tools` is a Go CLI tool that automates actions on Spotify via its Web API. It uses OAuth2 authorization code flow to authenticate users and exposes commands for inspecting and managing playlists/shows.

## Repository Layout

```
.
├── main.go                          # Entrypoint: wires up CLI with signal handling
├── go.mod / go.sum                  # Go module definition (module: github.com/Barben360/spotify-tools)
├── .env.example                     # Template for local env vars
├── cli/
│   ├── cli.go                       # CLI struct, cobra command registration, flag definitions
│   ├── handlers.go                  # Per-command handler functions (delegates to app layer)
│   └── utils.go                     # Config file/JSON loading helper
├── app/
│   ├── app.go                       # App struct, constructor, public API methods, daemon loop
│   ├── models.go                    # AppConfig struct and internal features aggregation
│   ├── spotify/
│   │   ├── spotify.go              # Spotifier interface (composed of sub-interfaces)
│   │   ├── models.go               # Domain models: Playlist, Show, Item, PlaylistFilterConfig (+ Validate), etc.
│   │   ├── errors.go               # Fatal errors (ErrReauthRequired, ErrInvalidClientCredentials, IsFatal)
│   │   └── default/
│   │       ├── spotify.go          # Spotify struct, constructor, token caching from disk
│   │       ├── auth.go             # OAuth2 flow: Login, Logout, AuthStatus, token refresh, authExec, local callback server
│   │       ├── retry.go            # Retry policy for transient Spotify failures
│   │       ├── errors.go           # APIError: failed call named after its operation
│   │       ├── playlist.go         # Playlist CRUD + filter/reorder logic
│   │       ├── show.go             # Show/episode fetching with pagination
│   │       └── spotifyclient/      # Auto-generated OpenAPI client (do not edit manually)
│   │           └── assets/
│   │               ├── spotify-open-api.yml        # OpenAPI spec (with local patches)
│   │               └── patches/0001-Make-oneof-less-strict.patch
│   ├── services/
│   │   └── logger/logger.go        # Zap-based logger with context propagation
│   └── utils/
│       └── httpclient.go           # Custom http.RoundTripper with logging & request transforms
├── docker/
│   └── Dockerfile                  # Multi-stage build (golang:1.26-alpine → scratch)
└── examples/
    ├── docker-compose.yml
    └── playlist-filter/
        ├── name-filter.json         # Example: filter by item name regexp
        └── grosses-tetes.json       # Example: filter by regexp + min duration
```

## Architecture

The project follows a clean layered architecture:

```
main.go
  └── cli/           (cobra CLI layer — parses flags, loads config, builds App)
        └── app/     (application layer — orchestrates features, validates config)
              └── app/spotify/default/  (infrastructure layer — Spotify API calls)
```

### Key Design Patterns

- **Interface-driven**: `spotify.Spotifier` is an interface composed of `SpotifiyAuther`, `SpotifyPlaylister`, and `SpotifyShower`. The CLI and app layers depend only on the interface, not the concrete implementation.
- **Context propagation**: The logger is stored in and retrieved from `context.Context` via `logger.ToContext` / `logger.FromContext`.
- **Token caching on disk**: Access and refresh tokens are persisted to `/tmp/.spotify-tools-cache.json` (or `--config-cache-file`) to avoid re-authorization on every run.
- **Retries**: `authExec` in `app/spotify/default/auth.go` wraps every API call: transient failures (network errors and timeouts, `429` honouring `Retry-After` up to 2 min, `500/502/503/504`) are retried with exponential backoff and jitter (`retry.go`, 5 attempts), and a `401` refreshes the access token once. A `nonIdempotent` call (appending items) is retried only on `429`: after a timeout or a `5xx` Spotify may have applied it, and a retry would add the items twice; the next run adds what is missing. Errors are `*APIError`, named after the operation (`get playlist <id>: 503 Service Unavailable: <Spotify message>`).
- **Token persistence**: every token refresh rewrites the cache file atomically with mode 0600 (in place when it cannot be renamed over, e.g. a single bind-mounted file), keeping the new refresh token when Spotify rotates it, so a restart never needs a re-login.
- **Fatal errors**: `spotify.ErrReauthRequired` (no refresh token, or `invalid_grant`) and `spotify.ErrInvalidClientCredentials` (`invalid_client`); `spotify.IsFatal` tells them apart from errors a later run can fix.
- **Episodes in playlists**: playlists are read with `additional_types=track,episode`. Without it Spotify sends episodes in the shape of a track, without a release date, and `order_by: release_date` cannot sort them. The fake server of the tests does the same.
- **Pagination**: Both playlist and show fetching loop over paginated API responses transparently.

## Available Commands

| Command | Description |
|---|---|
| `auth status` | Checks whether tokens exist and validates them via a refresh; exits 2 if unauthenticated |
| `auth login` | Forces a new OAuth authorization flow (clears existing tokens first) |
| `auth logout` | Removes cached tokens from disk; never fails; no credentials required |
| `get-playlist <playlistID>` | Prints JSON of a playlist and all its items |
| `get-show <showID>` | Prints JSON of a show and all its episodes |
| `filter-playlists` | Reads a JSON config and populates/reorders target playlists |

### Global Flags

| Flag | Env var | Default | Description |
|---|---|---|---|
| `-i / --spotify-app-client-id` | `SPOTIFY_TOOLS_CLIENT_ID` | — | Spotify OAuth app Client ID |
| `-s / --spotify-app-client-secret` | `SPOTIFY_TOOLS_CLIENT_SECRET` | — | Spotify OAuth app Client Secret |
| `--dev` | — | `false` | Dev mode (verbose/development zap logger) |
| `--public-api-endpoint` | — | `http://127.0.0.1:8080` | Public URL for the OAuth redirect URI |
| `--server-listen-port` | — | `8080` | Port for the local OAuth callback server |
| `--config-cache-file` | `SPOTIFY_TOOLS_CACHE_FILE` | `/tmp/.spotify-tools-cache.json` | Path to the auth token cache file on disk |

### `filter-playlists` Extra Flags

| Flag | Default | Description |
|---|---|---|
| `-f / --config-file` | — | Path to JSON config file (mutually exclusive with `--config`) |
| `-c / --config` | — | Inline JSON config string |
| `--daemon` | `false` | Run repeatedly on a timer |
| `-p / --period` | `1h` | Interval between runs in daemon mode |

Daemon mode (`app.RunPlaylistFiltersDaemon`): the config is validated at startup (exit 1 on error). A failed target is logged and the other targets still run; a failed run is retried at the next period. Only a fatal error (authorization lost) ends the process, with exit 1, so a restart loop signals it. SIGTERM/SIGINT stops at once: calls in flight are cancelled, which never shortens a playlist (see below); a second signal forces exit 130.

## filter-playlists Config Schema

The config is a JSON array of `PlaylistFilterConfig` objects:

```json
[
  {
    "target_playlist_id": "<Spotify playlist ID to update>",
    "description": "Human-readable label (used in logs)",
    "order_by": "added_at" | "release_date",
    "order_direction": "asc" | "desc",          // optional, default "asc" (oldest first)
    "add_latest_update_date_to_description": true | false,
    "latest_update_date_location": "Europe/Paris",
    "sources": [
      {
        "playlist_id": "<source playlist ID>",   // mutually exclusive with show_id
        "show_id": "<source show ID>",            // mutually exclusive with playlist_id
        "filters": {
          "item_name_regexp": "<Go regexp>",      // optional
          "min_duration": 3600,                  // seconds, optional
          "max_duration": 7200                   // seconds, optional
        }
      }
    ]
  }
]
```

Filter behaviour:
1. Items already present in the target playlist are skipped (idempotent).
2. Items that do not match `item_name_regexp` are skipped.
3. Items outside `[min_duration, max_duration]` are skipped.
4. Surviving items are appended to the target playlist (an item found by two sources once).
5. Appended items get `added_at` = now locally, as Spotify dates them.
6. Duplicates are removed (Spotify deletes by URI, every copy: the item is deleted then added back once).
7. The playlist is sorted by `order_by`, in `order_direction` (stable: equal dates keep their order) with single-item moves (`range_start`/`insert_before`), never by replacing its content: an interrupted run leaves it partly sorted, never shorter. Positions count unavailable entries (`"track": null`), which end up after the sorted items. An already sorted playlist costs no call.

## Development Setup

### Prerequisites

- Go 1.26+
- A Spotify developer app with the redirect URI `http://127.0.0.1:8080/authorize` (or your custom endpoint) configured.

### Local Environment

```sh
cp .env.example .env
# Fill in SPOTIFY_TOOLS_CLIENT_ID and SPOTIFY_TOOLS_CLIENT_SECRET
```

The `.env` file is gitignored and used by VS Code launch configs.

### Build

```sh
go build -o spotify-tools .
```

### Run (examples)

```sh
# Check authentication status
./spotify-tools auth status -i <client-id> -s <client-secret>

# Log in (opens browser for OAuth flow)
./spotify-tools auth login -i <client-id> -s <client-secret>

# Log out (no credentials required)
./spotify-tools auth logout

# Or via env vars
export SPOTIFY_TOOLS_CLIENT_ID=<id>
export SPOTIFY_TOOLS_CLIENT_SECRET=<secret>
./spotify-tools get-playlist 37i9dQZF1DXdrln2UyZD7F

# Filter playlists from a config file
./spotify-tools filter-playlists -f examples/playlist-filter/name-filter.json

# Daemon mode, runs every 5 minutes
./spotify-tools filter-playlists -f examples/playlist-filter/grosses-tetes.json --daemon -p 5m
```

### Testing

```sh
go test -race $(go list ./... | grep -v /spotifyclient)
```

`app/spotify/default/stability_test.go` runs the filter against a fake Spotify server (`httptest`) that applies moves, deletes and paging like Spotify: retries (and the non-retried append), token refresh, rotation and the in-place fallback, fatal auth errors, reorder decisions, unavailable entries, interrupted reorders. `app/daemon_test.go` covers the daemon loop. A new behaviour gets a test that fails without it.

## CI/CD

Two GitHub Actions workflows are defined in `.github/workflows/`:

- **`ci.yml`**: On every push and pull request: `go build`, `gofmt` (generated client excluded), `go vet` and `go test -race`.
- **`docker.yml`**: Builds and pushes a multi-platform (`linux/amd64`, `linux/arm64`) Docker image to `ghcr.io/barben360/spotify-tools`. Triggered manually (tags with short commit SHA) or automatically on a GitHub Release (tags with the release tag and `latest`).

## Docker

### Build

```sh
export VERSION="v1.0.0"
docker build --build-arg=SPOTIFY_TOOLS_VERSION=$VERSION \
  -t ghcr.io/barben360/spotify-tools:$VERSION \
  -f ./docker/Dockerfile .
```

The Dockerfile uses a two-stage build (builder on `golang:1.26-alpine`, final image on `scratch`) and applies `upx` compression to the binary.

### Run

```sh
docker run -p 8080:8080 \
  -e SPOTIFY_TOOLS_CLIENT_ID=<id> \
  -e SPOTIFY_TOOLS_CLIENT_SECRET=<secret> \
  ghcr.io/barben360/spotify-tools:v1.0.0 filter-playlists -f /playlist-filter/config.json
```

See `examples/docker-compose.yml` for a daemon-mode compose setup.

## Regenerating the Spotify OpenAPI Client

The `app/spotify/default/spotifyclient/` directory is auto-generated and **must not be edited by hand**.

To regenerate:

1. Install [OpenAPI Generator](https://openapi-generator.tech/docs/installation) (requires `npm` and `java`).
2. Update or replace `app/spotify/default/assets/spotify-open-api.yml` if needed (sourced from [sonallux/spotify-web-api](https://github.com/sonallux/spotify-web-api)). Lines marked `Fix by Barben360` contain manual corrections that must be re-applied via the patch.
3. Run:

```sh
go generate ./...
go mod tidy
```

This re-runs the generator and automatically applies `assets/patches/0001-Make-oneof-less-strict.patch`.

## Key Files for Common Tasks

| Task | File(s) |
|---|---|
| Add a new CLI command | `cli/cli.go` (register), `cli/handlers.go` (handler), `app/app.go` (public method) |
| Add a new Spotify API operation | `app/spotify/spotify.go` (interface), `app/spotify/default/` (implementation) |
| Modify playlist filter logic | `app/spotify/default/playlist.go` → `UpdatePlaylistFilter` |
| Change domain models | `app/spotify/models.go` |
| Adjust logging | `app/services/logger/logger.go`, pass logger through context |
| Change HTTP transport behaviour | `app/utils/httpclient.go` |

## Conventions

- **Error wrapping**: Use `fmt.Errorf("context: %w", err)` for error wrapping throughout.
- **Validation**: Struct validation uses `github.com/go-playground/validator/v10` tags (`validate:"required"`, `validate:"omitempty"`, etc.).
- **Logging**: Always retrieve the logger from context (`logger.FromContext(ctx)`). Never create a new logger inside a function — propagate it via context.
- **No global state**: All state lives on the `Spotify` struct, protected by `authLock` for token operations.
- **Exit codes**: `main.go` checks for `app.ExitCodeError` to exit with a specific code. Currently used by `auth status` (exits 2 when unauthenticated). Regular errors exit 1; a forced shutdown (second signal) exits 130. `SilenceErrors: true` is set on the root command so `main.go` owns all error printing.
- **Batch size**: Spotify API calls that mutate playlists use a batch size of 100 items (API limit).
- **Token storage**: Tokens are written to `/tmp/.spotify-tools-cache.json` (plaintext, mode 0600, atomic rewrite) by default; override the path with `--config-cache-file` or `SPOTIFY_TOOLS_CACHE_FILE`. Using Docker is recommended to limit exposure.
- **Version injection**: The binary version is set at build time via `-ldflags "-X github.com/Barben360/spotify-tools/cli.version=<version>"`.
