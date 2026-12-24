# Connecting to the Gemini app

This guide walks through pairing `gemini-pc-mcp` with the consumer Gemini web and mobile apps (`gemini.google.com`).

## Prerequisites

- Windows 10 or 11 (x64 or arm64) in an interactive desktop session (do not run as a Windows Session 0 service, because Session 0 cannot capture the desktop or inject input), or Linux (x64 or arm64) in a logged-in X11 desktop session with XTEST and an EWMH-compatible window manager.
- An HTTPS tunnel pointing at `127.0.0.1:8765`. Tailscale Funnel is recommended because it gives you a free permanent URL that does not rotate on restart.

## Step 1: start the server

Windows (PowerShell):

```powershell
.\bin\gemini-pc-mcp.exe start --tunnel tailscale
```

Linux/X11 (shell):

```sh
./bin/gemini-pc-mcp start --tunnel tailscale
```

If this is your first time running Tailscale Funnel, `gemini-pc-mcp` will print a `https://login.tailscale.com/f/funnel?...` activation link. Open it, enable Funnel, and re-run the command.

Once running, note the two values printed in the terminal:

- Public MCP URL: `https://<your-pc>.<your-tailnet>.ts.net/mcp`
- Pairing PIN: six digits (for example `853-158`)

## Step 2: add the custom connector in Gemini

1. Go to `https://gemini.google.com` on desktop.
2. Open **Settings -> Connected Apps -> Custom apps** (or **Settings -> Connectors -> + Custom**, depending on your Gemini UI).
3. Paste your Public MCP URL (`https://<your-pc>.<your-tailnet>.ts.net/mcp`) and click **Next**. Leave "Additional settings" empty because `gemini-pc-mcp` handles OAuth discovery (RFC 9728 and RFC 8414) and dynamic client registration (RFC 7591) automatically.
4. A browser window will open your PC's consent screen. Check that the client says **Google** and the redirect host is `oauth-redirect.googleusercontent.com`.
5. Enter the pairing PIN from your terminal and click **Approve Access** (or press Enter).
6. Gemini redirects back, exchanges the authorization code with PKCE S256, fetches the tool list, and opens the **Save your custom app** dialog showing **PC Control** and all 30 tools.
7. Click **Connect**.

Because tokens are persisted locally (DPAPI-encrypted in `%LOCALAPPDATA%\gemini-pc-mcp\oauth_state.dat` on Windows, or owner-only in `~/.config/gemini-pc-mcp/oauth_state.dat` on Linux) and refreshed via refresh tokens, you do not need to re-pair after restarting `gemini-pc-mcp` as long as your public URL stays the same.

## Step 3: use it in chat

In any Gemini web or mobile chat, type `@PC Control` followed by what you want done:

- `@PC Control check my system specs and top 5 processes by RAM`
- `@PC Control take a screenshot and tell me what windows are open`
- `@PC Control open Notepad and type "Hello from Gemini!"`

Read-only tools (including `batch_read`) run immediately. Shell, file write, input tools, and `batch` prompt for confirmation inside Gemini ("Allow once" or "Always allow"). Approving `batch` covers every tool call inside it, and "Always allow" on `batch` skips future prompts for those subcalls, so prefer "Allow once" for `batch` when you want per-action control.

## Saving Gemini quota and latency

- Let Gemini use `batch_read` for independent read-only steps (such as listing a folder and reading two files), `batch` for multiple edits/writes, or `gui_batch` with `capture_after: true` for multi-step clicks. Each tool call is a full model turn, so combining steps cuts quota use and wall-clock time.
- Use `--profile readonly` or `policy.disabled_tools` when you do not need write access. Tools that cannot run are hidden from the tool list, so Gemini sends a much smaller schema and never wastes a turn on a denied tool.
- Ask for focused `screen_capture` regions (`region_x/y/w/h`, lower `max_width`) and filtered `ui_inspect` queries (`query`, `max_elements`) when the full screen or full accessibility tree is not needed. Smaller results stay in context and keep follow-up turns fast.

## Syncing new tools after an upgrade

If you update `gemini-pc-mcp` and new tools are added, open **Settings -> Connectors**, click the menu on **PC Control**, and trigger a sync/refresh so Gemini pulls the updated tool schemas.

## Common issues

- **"The MCP server could not be reached"**: check that your tunnel is still running and test `curl https://<your-url>/.well-known/oauth-protected-resource`. On ephemeral tunnels (like free `localhost.run` or `serveo`), the URL rotates or expires after a short window.
- **"Couldn't save app (1003)"**: avoid putting reserved names like "Gemini" or "Google" in the custom connector display name. `gemini-pc-mcp` defaults its display title to `PC Control` to avoid this.
- **"Account linking is required"**: the OAuth consent flow was denied, canceled, or timed out (pending auth requests expire after 5 minutes). Restart pairing from Gemini.
- **Need to disconnect immediately**: press physical `Esc` on Windows to cancel active tool calls, press `Ctrl+C` in the terminal, click **Pause Remote Access** at `http://127.0.0.1:8765/ui`, or run `gemini-pc-mcp revoke`.
