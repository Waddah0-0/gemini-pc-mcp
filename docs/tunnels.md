# HTTPS tunnel options

The Gemini web and mobile apps require a public `https://` endpoint for custom MCP servers. `gemini-pc-mcp` always listens on loopback (`127.0.0.1:8765`) and lets you pick how to expose it.

## Comparison

| Provider | Permanent free URL | Account required | Free tier limits | Best for |
|---|---|---|---|---|
| Tailscale Funnel | Yes (`*.ts.net`) | Free personal account | No session timeout | Daily personal use |
| ngrok | 1 static domain | Free account + authtoken | 1 simultaneous agent on free tier | If you are not already running ngrok for another service |
| Cloudflare Tunnel (`cloudflared`) | Named tunnel (requires your domain); Quick Tunnel is random | None for Quick Tunnel; free account for named | Quick Tunnel DNS can lag or flake occasionally | Users who already have a domain on Cloudflare |
| Custom reverse proxy (`--public-url`) | Yes | Your own host/VPS | None | Self-hosters using Caddy, Nginx, or WireGuard |

## Tailscale Funnel (recommended)

1. Install Tailscale:
   - Windows: `winget install Tailscale.Tailscale` (or download from `https://tailscale.com/download/windows`).
   - Linux: install via your package manager or `https://tailscale.com/download/linux`.
2. Sign in to Tailscale.
3. Run:

```powershell
# Windows
.\bin\gemini-pc-mcp.exe start --tunnel tailscale
```

```sh
# Linux/X11
./bin/gemini-pc-mcp start --tunnel tailscale
```

The first run prints a one-time Tailscale admin link if Funnel is not yet enabled on your tailnet. After enabling it, your PC keeps the same `https://<hostname>.<tailnet>.ts.net/mcp` URL across restarts and reboots.

## ngrok

1. Install `ngrok` and configure your authtoken (`ngrok config add-authtoken <token>`).
2. Run:

```powershell
.\bin\gemini-pc-mcp.exe start --tunnel ngrok
```

If you claimed a free static domain in the ngrok dashboard, pass `--ngrok-domain your-name.ngrok-free.app` (or set `tunnel.ngrok_domain` in `config.yaml`).

Note: the ngrok free tier only allows 1 running agent at a time. If you already run ngrok for another local MCP server, use Tailscale Funnel or Cloudflare Tunnel here so they do not conflict.

## Cloudflare Tunnel (`cloudflared`)

Place `cloudflared.exe` in your `PATH` or right next to `gemini-pc-mcp.exe`, then run:

```powershell
.\bin\gemini-pc-mcp.exe start --tunnel cloudflared
```

`gemini-pc-mcp` runs `cloudflared` over `--protocol http2` (TCP 443) so it works on networks that block UDP QUIC port 7844. For a permanent URL on your own domain, configure a named Cloudflare Tunnel pointing to `http://127.0.0.1:8765` and start the server with:

```powershell
.\bin\gemini-pc-mcp.exe start --public-url https://pc-mcp.yourdomain.com
```

## Bring your own proxy

If you already expose `127.0.0.1:8765` through Caddy, Nginx, or an SSH tunnel, pass `--public-url`:

```powershell
.\bin\gemini-pc-mcp.exe start --public-url https://your-public-host.example
```

`gemini-pc-mcp` uses `--public-url` for its OAuth issuer URL, RFC 9728 metadata, and its strict `Host` header allowlist on `/mcp`, `/oauth/*`, and `/.well-known/*`.
