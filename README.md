# hriz-dash

Ultra-lightweight single-binary Go dashboard for self-hosted Docker servers. Streams live host vitals, mount-guard alerts, and Docker container metrics over SSE while using ~0% CPU when no browser tab is open.

## Features

- **Zero JS build chain:** Vanilla embedded HTML, CSS, and JS compiled into a static `scratch` container image (`GOMEMLIMIT=24MiB`).
- **Zero idle polling:** Collector ticks run only while at least one SSE client (`/api/events`) is connected.
- **Host-aware service tiles:** Port-based services resolve dynamically to `http://<hostname>:<port>` so bookmarks work over Tailscale, MagicDNS, or home LAN without hard-coded IPs.
- **Laptop & storage safety:** Monitors `coretemp`/`x86_pkg_temp`, `hwmon` fan RPM (distinguishing `0 RPM` from absent sensors), AC/battery UPS state, Wi-Fi/VPN interfaces (including `tailscale0` TUN state), and `/proc/1/mounts` mount verification with timeout-guarded `statfs`.
- **Action-only authentication:** Viewing telemetry is instant. Start/Stop/Restart controls and live container log viewing (`Logs` modal with tail, filter, pause/resume, timestamps, wrap, and copy) require unlocking with a salted PBKDF2-SHA256 password/PIN (`HttpOnly; SameSite=Strict` cookie, per-IP rate limiting, same-origin CSRF checks, and 3-layer self-container protection).

## Quick Start

1. Copy the example files:

   ```sh
   cp compose.example.yml compose.yml
   cp config.example.toml config.toml
   cp .env.example .env
   ```

2. Build the image and generate credentials (leave `.env` blank to run in read-only mode):

   ```sh
   docker compose build
   docker compose run --rm -T --entrypoint /hriz-dash hriz-dash hash-password
   ```

   Enter your password/PIN (or pipe it with `printf '%s\n' "$PW" | ...`) and copy the two printed `DASH_*` lines into `.env`, then run `chmod 600 .env`. Avoid redirecting stdout directly on an interactive TTY (`> .env`), since the prompt text would be mixed in.

   Both generated values are `$`-free (`pbkdf2-sha256:210000:<salt-b64url>:<hash-b64url>`) so Docker Compose `env_file` parsing never truncates them.

3. Set `user: "<uid>:<docker-gid>"` in `compose.yml` (`id -u` and `getent group docker | cut -d: -f3`), edit `config.toml`, and start:

   ```sh
   docker compose up -d
   ```

## Authentication & Sessions

Session cookies are stateless HMAC-SHA256 tokens signed with `DASH_SESSION_SECRET` (30-day TTL). Clicking **Lock Controls** clears the cookie in the current browser; rotating `DASH_SESSION_SECRET` and restarting the container invalidates all active sessions across every device.

Rate limiting tracks failed login attempts per direct client IP (`RemoteAddr`) and never trusts `X-Forwarded-For`.

## Development Checks

```sh
test -z "$(gofmt -l .)" && go vet ./... && go test -race ./...
```

## License

MIT — see [LICENSE](LICENSE).
