# B-Roll Studio

A local workbench for finding, collecting, and preparing footage for YouTube edits. Search Pexels, Pixabay, Internet Archive, and YouTube, then organize source clips by project and script beat.

## Run locally

Install Go 1.27.1 or newer and FFmpeg, including `ffprobe`. For YouTube search and downloads, install `yt-dlp` and Deno. Follow the yt-dlp installation guide for its runtime dependencies.

```sh
cp .env.example .env
make dev
```

Open [B-Roll Studio](http://127.0.0.1:8000). Add Pexels and Pixabay API keys to `.env` to enable those sources. The UI shows each provider's search status.

## From search to edit

1. Create a project and add one beat for each part of the script that needs footage.
2. Shortlist search results or saved clips against the active beat. Choose a clip and download it when you want a local copy.
3. Use the library to play local clips, search titles, tags and notes, edit provenance review status, and reuse footage across projects.
4. Review the source and license for your intended use, select a clip for each covered beat, and optionally mark in/out points in seconds.
5. Export the project ZIP. It contains one copy of each selected clip, a shot-list CSV with in/out points and rights review status, and a text credits file. The ZIP contains full source clips. Apply the in/out points in your editor.

Media downloads are shared across projects. Removing a project keeps its media in the library. Existing project assignments and file paths are preserved on startup. Older clips with no recorded license evidence start as **Needs rights review**.

## Docker and Raspberry Pi

Compose publishes the app on loopback and requires `ACCESS_PASSWORD` in `.env`. Sign in as `broll`. The app runs as a non-root user and stores SQLite and media in named volumes.

```sh
docker compose up --build
```

For remote access, keep the loopback binding behind an HTTPS reverse proxy and use an access password. The native server also requires a password when configured with a non-loopback bind address. Use one running instance per catalog and media directory.

### Upgrade an older Compose installation

The old Compose file used `./library.db` and `./downloads` on the host. Stop the previous instance and back up these files before copying them into the new volumes. For a custom SQLite database name or downloads path, substitute your existing paths.

```sh
docker compose stop
docker compose build
docker compose run --rm --no-deps --user root \
  --volume "$PWD/library.db:/legacy/library.db:ro" \
  --volume "$PWD/downloads:/legacy/downloads:ro" \
  broll sh -eu -c '
    test ! -e /app/data/library.db
    cp /legacy/library.db /app/data/library.db
    cp -a /legacy/downloads/. /app/downloads/
    chown -R broll:broll /app/data /app/downloads
  '
docker compose up -d
```

If SQLite created a separate WAL file, checkpoint the database before copying it so the backup includes its latest writes. Keep the old files until you have checked the migrated library.

## Configuration

| Variable | Native default | Purpose |
|---|---|---|
| `PEXELS_API_KEY` | Empty | Enables Pexels search |
| `PIXABAY_API_KEY` | Empty | Enables Pixabay search |
| `DATABASE_URL` | `sqlite://library.db` | SQLite database path |
| `DOWNLOADS_DIR` | `downloads` | Local media directory |
| `BIND_HOST` | `127.0.0.1` | HTTP bind address |
| `PORT` | `8000` | HTTP port |
| `ACCESS_PASSWORD` | Empty | HTTP Basic authentication password for user `broll` |
| `YOUTUBE_COOKIES_BROWSER` | Empty | Optional local browser profile used by yt-dlp |

The app keeps its own scripts local so you can use the library offline. Search, remote thumbnails, and remote previews still use their providers.

## Development and releases

Run `make precommit` for Go checks and tests. Run `node --check templates/app.js` to check frontend syntax. The release workflow runs checks and container startup smoke tests for Linux AMD64 and ARM64 before publishing a versioned image to GHCR.

`GET /api/search` supports SSE with `stream=true`. The stream emits `provider`, `results`, and `done` events. `POST /api/download` accepts a search result's `id` and an optional `project_id`. The server resolves the media destination from its catalog.
