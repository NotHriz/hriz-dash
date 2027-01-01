# Design System: `hriz-dash`

Matte-dark, zero-bloat home-server dashboard inspired by the precision and restraint of Vercel Dashboard, Linear, and Tailscale Admin. Zero external runtime fonts, icons, or frontend build steps.

## Tokens

| Role | Token | Value |
|---|---|---|
| Canvas | `--bg` | `#0f1117` |
| Card surface | `--surface` | `#171a21` |
| Card hover | `--surface-hover` | `#1c2029` |
| Control surface | `--surface-ctrl` | `#1f2430` |
| Hairline border | `--border` | `#262b36` |
| Control border | `--border-strong` | `#303746` |
| Primary text | `--text-strong` | `#f9fafb` |
| Body text | `--text` | `#e5e7eb` |
| Card title | `--text-card` | `#f3f4f6` |
| Muted text | `--text-muted` | `#9ca3af` |
| Subtle metric text | `--text-subtle` | `#8b93a3` |
| Interactive accent | `--accent` | `#3b82f6` |
| Healthy status | `--green` | `#22c55e` |
| Warning / battery / reconnecting | `--amber` | `#f59e0b` |
| Error / unmounted / stopped | `--red` | `#ef4444` |

## Typography

- **UI sans:** `-apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, sans-serif`
- **Tabular metrics:** `ui-monospace, SFMono-Regular, Menlo, Consolas, monospace` with `font-variant-numeric: tabular-nums`
- **Scale:** Host title `20px / 600`, telemetry primary value `22px / 600`, service name `15px / 600`, section headers / buttons / meta `13px`, card labels / sub-metrics / badges `11–12px`.

## Layout & Responsive Breakpoints

- Max container width: `1360px`, centered with `24px 32px 48px` padding (`16px` on mobile).
- **Desktop (`> 1080px`):** 4-column telemetry strip and 4-column service grids.
- **Tablet (`641px–1080px`):** 2-column telemetry strip and 2-column service grids.
- **Mobile (`<= 640px`):** Single-column stacked layout, full-width header button (`min-height: 42px`), card action buttons `min-height: 40px`, stacked modal actions, zero horizontal overflow.

## Components & States

- **Header:** Hostname, live SSE connection pill (`Live` green / `Connecting...` & `Reconnecting...` amber), host identity line (`window.location.host · OS · Up <dur>`), a subtle `Reload Config` button shown only when controls are unlocked, and the `Unlock Controls` / `Lock Controls` toggle button (hidden in read-only mode).
- **Telemetry cards:** Flat `#171a21` surface with `1px solid #262b36` hairline and `5px` progress meter. Utilization meters (CPU, Memory, Storage) shift blue → amber (`>= 75%`) → red (`>= 90%`). Signal/health meters (Wi-Fi quality, AC battery) invert polarity so `100%` stays cobalt blue `#3b82f6` and shifts amber/red only when weak or on battery.
- **Alerts:** High-contrast full-width alert banner (`red`) for `UNMOUNTED` storage and `ON BATTERY` power, an amber warning banner (`alert-warn`) for failed live `config.toml` reloads (`config_error`) and degraded Docker telemetry, plus card-level full-border tint and uppercase badges. `[hidden] { display: none !important; }` is enforced globally so author `display` rules never leak hidden states.
- **Service cards:** Host-aware `<a>` tiles for port/URL services, non-link `<div>` tiles for internal/TCP services, `9px` semantic status dot with accessible `aria-label`, live CPU/RAM when running, and inline controls shown only when unlocked: Start/Stop/Restart for controllable containers, plus a `Logs` action on every existing container (including self-protected and `allow_actions = false` containers). Focus is preserved across 2.5s SSE refreshes.
- **Modals:** Native `<dialog>` elements for password unlock, Stop/Restart confirmation, and the live container log viewer (matte-dark monospace viewport, live/paused/ended/error status pill, subtle red left-accent `stderr` rows, tail/filter/pause/timestamps/wrap/copy toolbar, smart auto-scroll with jump-to-bottom pill, and responsive mobile layout `<= 640px`) with dimmed backdrop, visible blue keyboard focus ring (`outline: 2px solid #3b82f6`), and `prefers-reduced-motion` transition disabling.
