<div align="center">

<img src="site/assets/beacon.svg" width="84" height="84" alt="Gemini PC MCP lighthouse" />

# Gemini PC MCP

**Control your Windows or Linux/X11 PC from Gemini on your phone or in a browser.**

[Website](https://waddah0-0.github.io/gemini-pc-mcp/) · [Get started](#how-to-use-it-gemini-web-and-mobile) · [Local clients](docs/local-clients.md) · [Tools](#tools-included-30-tools--3-resources) · [Security](#is-it-secure-where-does-your-data-go)

[![Go 1.27+](https://img.shields.io/badge/go-1.27+-00ADD8?logo=go&logoColor=white)](https://go.dev/)
[![License: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)
[![CI](https://github.com/Waddah0-0/gemini-pc-mcp/actions/workflows/ci.yml/badge.svg)](https://github.com/Waddah0-0/gemini-pc-mcp/actions/workflows/ci.yml)
[![Releases](https://img.shields.io/github/v/release/Waddah0-0/gemini-pc-mcp?color=2563eb)](https://github.com/Waddah0-0/gemini-pc-mcp/releases)
[![Platforms: Windows and Linux/X11](https://img.shields.io/badge/platform-Windows%20%7C%20Linux%2FX11-0078D4)](#platform-status--contributing)
[![Gemini PC MCP on Glama](https://glama.ai/mcp/servers/Waddah0-0/gemini-pc-mcp/badges/score.svg)](https://glama.ai/mcp/servers/Waddah0-0/gemini-pc-mcp)
[![Listed on mcpservers.org](https://mcpservers.org/badge.svg)](https://mcpservers.org/servers/waddah0-0/gemini-pc-mcp)

</div>

Gemini PC MCP runs on your PC as a single Go executable. Ask Gemini to open an app, edit a file, run a terminal command or check why your computer is slow. Local MCP clients can also connect over stdio.

## See it in action

| Phone to Windows PC | Autonomous Paint & wallpaper | Linux/X11 desktop control |
|---|---|---|
| [![Watch: Controlling my Windows PC from the Gemini iPhone app](https://i.ytimg.com/vi/nL4iC4kOvQY/maxresdefault.jpg)](https://www.youtube.com/watch?v=nL4iC4kOvQY) | [![Watch: I let Gemini draw in MS Paint and set its own wallpaper](https://i.ytimg.com/vi/2wlM9zQ_J5M/maxresdefault.jpg)](https://www.youtube.com/watch?v=2wlM9zQ_J5M) | [![Watch: Gemini PC MCP now supports Linux](https://i.ytimg.com/vi/pRoJH_fT4Aw/maxresdefault.jpg)](https://www.youtube.com/watch?v=pRoJH_fT4Aw) |
| [Watch on YouTube](https://www.youtube.com/watch?v=nL4iC4kOvQY) | [Watch on YouTube](https://www.youtube.com/watch?v=2wlM9zQ_J5M) | [Watch on YouTube](https://www.youtube.com/watch?v=pRoJH_fT4Aw) |

## What you can use it for

- **Control your PC from your phone.** Ask Gemini on mobile to grab a file from your Desktop and summarize it, check if a long script or build finished, kill a frozen app, adjust volume or brightness, or lock your screen.
- **Work across desktop apps.** Gemini can take screenshots, click controls by name or coordinates, type text and press shortcuts. It uses Windows UI Automation or Linux AT-SPI when apps expose accessible controls. A click-through border shows when Gemini is using the desktop.
- **Work in the background.** Search files, edit code, check processes or use a persistent shell without moving the pointer or changing the active window.
- **Everyday PC cleanup and dev tasks.** Sort Downloads, search folders for specific docs, inspect local `.png`/`.jpg` images directly, check why RAM is full, or run `git` and build commands remotely.

## Example prompts

For longer workflows, try Gemini Task mode if it's available on your account.

<p align="center">
  <img src="docs/assets/demo-gemini.png" width="760" alt="Gemini controlling Calculator, Chrome, and Notepad on Windows via gemini-pc-mcp" />
</p>

Once paired as `@PC Control` in Gemini, just describe the end goal:

```text
@PC Control open my repo in C:\Projects\api-server, run the test suite, inspect
any failing test files, fix the bug, re-run the tests until green, and send me
a desktop notification with a summary of what changed
```

```text
@PC Control open Chrome, check the top 5 Hacker News stories and my open GitHub
notifications, draft a short daily briefing in a new Notion or Notepad window,
and save a backup copy to my Desktop as briefing.md
```

```text
@PC Control look at the error screenshot in my Pictures\Screenshots folder,
find which local service on my PC is causing it, restart the process, and
verify the port is listening again
```

```text
@PC Control set up my work desktop: open VS Code in C:\Projects\app on the
left half of the screen, Chrome with localhost:3000 on the right half, start
the dev server in a persistent terminal session, and tell me when it is live
```

```text
@PC Control audit my Downloads folder, group all PDFs, installers, and images
into clean subfolders, move duplicate installers older than 30 days to the
Recycle Bin, and lock my screen when you finish
```

## Is it secure? Where does your data go?

> **Warning:** Treat this as remote access to your computer. **The default profile is `full`.** A connected client can request screenshots, read files and run commands with your user permissions. Anyone with access to your signed-in Gemini account may be able to use the connection.

- **What leaves your PC.** Gemini receives the tool results it requests. Screenshots can include API keys, private messages and unrelated windows. Hide sensitive content first. Request a specific window or region when possible. If Windows cannot capture a window directly, the fallback captures its desktop rectangle, which may include other apps.
- **Network and storage.** The project operates no relay and collects no telemetry. Your tunnel provider carries remote traffic. The server records calls in a local audit log.
- **Pairing.** The HTTP server listens on `127.0.0.1:8765` by default. OAuth 2.1 pairing uses a six-digit PIN or configured passphrase. The server stores token hashes. Windows encrypts OAuth state with DPAPI. Linux restricts access to the owner but stores the state unencrypted.
- **Permissions.** Start with `--profile readonly` for inspection. Read-only tools can still disclose sensitive data. Use `policy.disabled_tools` and path rules in [your configuration](config.example.yaml) to limit access. File deletes use the platform trash by default where supported.
- **Approvals.** Keep confirmations enabled for destructive actions. Hidden instructions in untrusted files or websites could trigger commands if you grant persistent approval. Approving `batch` covers every step inside it. Prefer one-time approval. The separate `batch_read` tool rejects writes and shell commands.

To stop remote work, press physical `Esc` on Windows to cancel active tool calls, click **pause** in the [local dashboard](http://127.0.0.1:8765/ui) or **Pause Remote Access** in the Windows tray, or stop the server with `Ctrl+C`. Run `gemini-pc-mcp revoke` to revoke all paired clients and tokens. See the [threat model](docs/security.md).

## How to use it (Gemini web and mobile)

### 1. Download or build

**Windows 10 or 11.** Download and extract the x64 (`amd64`) or ARM64 ZIP from [Releases](https://github.com/Waddah0-0/gemini-pc-mcp/releases). Run it in your signed-in desktop session. The commands below assume the executable is in `bin`. If you're already in the extracted folder, use `.\gemini-pc-mcp.exe` instead.

**Linux/X11.** Download and extract the Linux x64 (`amd64`) or ARM64 `.tar.gz` archive from [Releases](https://github.com/Waddah0-0/gemini-pc-mcp/releases) (v0.3.0+), or build from source. Wayland desktop control and the Linux tray are unsupported. Published release archives target Windows and Linux/X11 only; macOS is currently stubbed and excluded from release archives.

To build either version from source, install Git and Go 1.27+.

**Windows (PowerShell)**

```powershell
git clone https://github.com/Waddah0-0/gemini-pc-mcp.git
cd gemini-pc-mcp
go build -ldflags="-s -w" -o bin\gemini-pc-mcp.exe .\cmd\gemini-pc-mcp
```

**Linux/X11 (shell)**

```sh
git clone https://github.com/Waddah0-0/gemini-pc-mcp.git
cd gemini-pc-mcp
CGO_ENABLED=0 go build -ldflags="-s -w" -o bin/gemini-pc-mcp ./cmd/gemini-pc-mcp
./bin/gemini-pc-mcp doctor
```

Run the Linux binary from the logged-in X11 session. You need **XTEST** for keyboard and mouse input, an EWMH-compatible window manager for window actions, and `xclip` for clipboard access and non-ASCII text input (ASCII typing uses XTEST directly).

<details>
<summary>Accessibility, optional desktop tools and screenshots</summary>

- **Linux accessibility.** Install `at-spi2-core` and your toolkit's accessibility bridge. Apps must expose their accessibility tree. Chromium may need `--force-renderer-accessibility`.
- **Linux integrations.** Install `notify-send` for notifications, `playerctl` for playback, `wpctl` for volume and `brightnessctl` for brightness as needed.
- **Activity overlay.** Windows can hide the border from captures with `ui.hide_overlay_in_capture: true` and supports pressing physical `Esc` to cancel active tool calls. X11 captures may include the border. Without a compositor or 32-bit ARGB visual, the X11 overlay uses a solid border.
- **Capture size.** Windows limits a capture to 67,108,864 source pixels before resizing; Linux/X11 limits it to 16,777,216 source pixels. For a larger virtual desktop, capture one monitor or region at a time.
- **Optional OCR.** Set `ocr: true` on `screen_capture` to include locally recognized text. Install Tesseract and English data (`sudo apt install tesseract-ocr tesseract-ocr-eng` on Debian/Ubuntu or `tesseract.exe` on the Windows `PATH`). If OCR fails, the screenshot is still returned along with `ocr_error`.

</details>

### 2. Start with an HTTPS tunnel

Gemini needs a public HTTPS URL for the MCP server. Install Tailscale on the PC you want to control and sign in. Start the server from your desktop session. If Tailscale prompts you to enable Funnel, follow the link and rerun the command.

**Windows**

```powershell
.\bin\gemini-pc-mcp.exe start --tunnel tailscale --tray
```

On Linux/X11, run the binary from the logged-in desktop session:

```sh
./bin/gemini-pc-mcp start --tunnel tailscale
```

You can also use `--tunnel ngrok`, `--tunnel cloudflared`, or your own reverse proxy via `--public-url https://...` (see [docs/tunnels.md](docs/tunnels.md)).

Copy the public URL ending in `/mcp` from the terminal. Keep the PIN private. The local dashboard is available at `http://127.0.0.1:8765/ui`.

### 3. Pair it in Gemini

1. Open [Gemini on the web](https://gemini.google.com) and go to **Settings -> Connected Apps -> Custom apps**. If needed, look under **Personal Intelligence**. Check [Google's eligibility and setup guide](https://support.google.com/gemini/answer/17209137) if the option is missing.
2. Add the public MCP URL and select **Next**.
3. Review the connection request on your PC's authorization page, enter your six-digit PIN and select **Approve access**.
4. Select **Connect**. On the web or in the Gemini mobile app, type `@`, select **PC Control** and try `List my open windows`.

Pairing persists across restarts while the public URL and credentials remain valid. The PC, desktop session, server and tunnel must be running for remote control. See [troubleshooting](docs/gemini-app-setup.md#common-issues).

### 4. Optional: add the companion Gemini Skill

For faster runs and fewer wasted turns, add [skills/pc-control/SKILL.md](skills/pc-control/SKILL.md) under **Gemini -> Skills** (or drop it into your Gemini CLI / Antigravity skills folder). It teaches Gemini to stay silent on file and terminal work, group reads with `batch_read`, chain GUI actions with `gui_batch`, use accessibility inspection where available, and notify you when long or scheduled tasks finish.

## Local clients (Gemini CLI, Claude Desktop, Cursor)

A local client can start the server with `--transport stdio` without a tunnel or OAuth. Only grant access to clients you trust. Replace the example path with the absolute path to your executable.

```json
{
  "mcpServers": {
    "pc-control": {
      "command": "C:\\path\\to\\gemini-pc-mcp.exe",
      "args": ["start", "--transport", "stdio"]
    }
  }
}
```

For Linux, use the Linux executable path and start the client in your X11 desktop session. See [local client configurations](docs/local-clients.md).

## Tools included (30 tools + 3 resources)

| Category | Tools | What they do |
|---|---|---|
| Screen & UI | `screen_info`, `screen_capture`, `ui_inspect`, `ui_click` | Monitor bounds, JPEG screenshots with optional local OCR (`ocr: true`), Windows UI Automation or Linux/X11 AT-SPI inspection, and semantic click by element name |
| Mouse & Keyboard | `mouse_action`, `keyboard_action`, `gui_batch` | Smooth eased mouse movement/clicks/drag/scroll, Unicode typing and hotkeys, plus multi-step `gui_batch` sequences (`ui_click`, `ui_wait`, and optional `capture_after: true`) |
| Automation | `batch_read`, `batch` | Run multiple read-only calls (`batch_read`) or mixed/write calls (`batch`) in one request, cutting model roundtrips, quota use, and latency |
| Windows & Apps | `window_list`, `window_manage`, `app_launch` | List visible windows, focus/resize/minimize/maximize/close windows, and launch apps, files, or URLs |
| Shell & Processes | `shell_exec`, `shell_session_start`, `shell_session_send`, `shell_session_close`, `process_list`, `process_kill` | Host shell commands, persistent interactive terminal sessions, and process listing/termination |
| Files | `fs_read`, `fs_write`, `fs_edit`, `fs_list`, `fs_search`, `fs_manage` | Line-range text reads, native image viewing (`.png`/`.jpg`/`.webp`/`.gif`), atomic writes, exact edits, directory trees, glob/regex search, and platform trash where supported |
| System & Desktop | `system_info`, `clipboard_get`, `clipboard_set`, `notify`, `media_control`, `system_power` | CPU/RAM/disk/IP info, clipboard, desktop notifications, volume/media control, screen lock, sleep, and brightness where supported |

Read-only MCP resources: `host://system/summary`, `host://windows/open`, `host://clipboard/text`.

## Configuration and CLI

Run `gemini-pc-mcp init` to generate a config file in your user config directory, or see [config.example.yaml](config.example.yaml) for all options (`auth.data_dir`, `ui.overlay_mode: "gui" | "all"`, `ui.hide_overlay_in_capture`, `ui.border_color`, `ui.border_thickness`, `ui.smooth_mouse`, `ui.tray_enabled`, path rules, and rate limits). The overlay is available on Windows and X11; the tray is Windows-only.

Environment variable overrides (take precedence over `config.yaml`): `GEMINI_PC_MCP_HOST`, `GEMINI_PC_MCP_PORT`, `GEMINI_PC_MCP_PUBLIC_URL`, `GEMINI_PC_MCP_TUNNEL`, `GEMINI_PC_MCP_PASSPHRASE`, `GEMINI_PC_MCP_PROFILE`, and `GEMINI_PC_MCP_DATA_DIR`.

```text
gemini-pc-mcp start    Run the MCP server (--config, --transport, --host, --port, --tunnel, --ngrok-domain, --public-url, --profile, --passphrase, --tray, --no-overlay, --no-smooth-mouse)
gemini-pc-mcp init     Create default config.yaml
gemini-pc-mcp doctor   Check OS, desktop session, shell, tunnels, config, and OAuth state
gemini-pc-mcp revoke   Invalidate all paired OAuth clients and tokens
gemini-pc-mcp version  Show build version
```

<details>
<summary>Architecture overview</summary>

```mermaid
flowchart LR
    Gemini["Gemini App (Web / Mobile)"] -- "HTTPS + Bearer Token" --> Tunnel["Tunnel (Tailscale / ngrok / cloudflared)"]
    Tunnel -- "127.0.0.1:8765" --> Auth["OAuth 2.1 + Host Allowlist"]
    Local["Local Clients (Stdio)"] --> Policy
    Auth --> Policy["Policy Engine (Kill-Switch / Profiles / Audit)"]
    Policy --> MCP["MCP Core (30 Tools + 3 Resources)"]
    MCP --> Win32["Windows (Win32 / GDI / SendInput / UIA / Overlay / Tray)"]
    MCP --> X11["Linux (X11 / XTEST / EWMH / AT-SPI / Overlay)"]
    UI["Local UI (127.0.0.1:8765/ui)"] -. "Pause / Revoke / Live Log" .-> Policy
```

</details>

## Platform status & contributing

Windows is fully implemented using pure Go and Win32 syscalls (no CGo). Linux supports X11 screen capture, XTEST mouse/keyboard input, EWMH window management, the screen-edge activity overlay, AT-SPI accessibility inspection when exposed by the desktop and application, system/process information, and supported desktop integrations. Published release archives target Windows and Linux/X11 (x64 and ARM64) only. Wayland control and tray support are not implemented on Linux. macOS is currently unimplemented (stubbed in `internal/platform/other.go`) and excluded from release archives until a native macOS backend exists. See [CONTRIBUTING.md](CONTRIBUTING.md) to get started.

## License

MIT ([LICENSE](LICENSE))
