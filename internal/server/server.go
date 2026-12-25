package server

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Waddah0-0/gemini-pc-mcp/internal/auth"
	"github.com/Waddah0-0/gemini-pc-mcp/internal/policy"
	"github.com/Waddah0-0/gemini-pc-mcp/pkg/tools"
	"github.com/Waddah0-0/gemini-pc-mcp/pkg/tools/fs"
	"github.com/Waddah0-0/gemini-pc-mcp/pkg/tools/gui"
	"github.com/Waddah0-0/gemini-pc-mcp/pkg/tools/shell"
	"github.com/Waddah0-0/gemini-pc-mcp/pkg/tools/system"
	"github.com/Waddah0-0/gemini-pc-mcp/pkg/tools/window"
)

// Version is overridden at build time via -ldflags.
var Version = "0.1.0-dev"

// NewMCPServer constructs the MCP server and registers all tool packs and resources.
func NewMCPServer(deps tools.Dependencies) *mcp.Server {
	if deps.Registry == nil {
		deps.Registry = tools.NewRegistry()
	}
	srv := mcp.NewServer(&mcp.Implementation{
		Name:        "gemini-pc-mcp",
		Title:       "PC Control",
		Description: "Full-control host-computer MCP server for shell, files, screen vision, mouse/keyboard, and window management.",
		Version:     Version,
		WebsiteURL:  "https://github.com/Waddah0-0/gemini-pc-mcp",
		Icons:       serverIcons(deps.PublicURL),
	}, &mcp.ServerOptions{
		Instructions: "Full-control host computer MCP server. Provides shell execution & interactive sessions, process management, filesystem read/write/edit/search/manage, screen vision, mouse/keyboard input, gui_batch multi-step automation (prefer gui_batch with capture_after=true for multi-click/type workflows), batch_read for combining read-only calls without prompts and batch for combining write/mixed calls in one turn (saves quota and roundtrips), native accessibility inspection where supported, window/app management, clipboard, notifications, and media control. Linux desktop control requires an X11 session; Linux UI inspection uses AT-SPI when exposed by the desktop and application.",
		// Tools and resources are static for the lifetime of the server, so clients that support
		// MCP list caching can avoid refetching them while the daemon runs.
		SetCacheable: func(_ context.Context, req mcp.Request, c *mcp.Cacheable) {
			switch req.(type) {
			case *mcp.ListToolsRequest, *mcp.ListResourcesRequest, *mcp.ListResourceTemplatesRequest:
				c.TTLMs = 300000
				c.CacheScope = "private"
			}
		},
	})

	tools.RegisterBatch(srv, deps)
	shell.Register(srv, deps)
	fs.Register(srv, deps)
	gui.Register(srv, deps)
	window.Register(srv, deps)
	system.Register(srv, deps)
	return srv
}

// RunStdio serves the MCP protocol over stdin/stdout for local clients (Gemini CLI, Claude Desktop, Cursor).
func RunStdio(ctx context.Context, srv *mcp.Server) error {
	return srv.Run(ctx, &mcp.StdioTransport{})
}

// NewHTTPHandler builds the full HTTP router combining OAuth 2.1, Streamable HTTP /mcp, and local-only /ui.
func NewHTTPHandler(mcpSrv *mcp.Server, authSrv *auth.Server, pol *policy.Engine) http.Handler {
	mux := http.NewServeMux()

	// 1. OAuth 2.1 + RFC 9728 / RFC 8414 discovery endpoints (protected against DNS rebinding).
	oauthMux := http.NewServeMux()
	authSrv.RegisterRoutes(oauthMux)
	oauthHandler := allowedHostMiddleware(authSrv, oauthMux)
	mux.Handle("/.well-known/", oauthHandler)
	mux.Handle("/oauth/", oauthHandler)

	// 2. Streamable HTTP MCP endpoint protected by OAuth 2.1 Bearer verification + strict Host allowlist.
	// DisableLocalhostProtection is set because tunnels (ngrok/cloudflared/tailscale/serveo) deliver
	// requests over loopback with the public tunnel Host header; allowedHostMiddleware enforces
	// DNS-rebinding protection against the configured public URL host and loopback hosts.
	mcpHandler := mcp.NewStreamableHTTPHandler(
		func(_ *http.Request) *mcp.Server {
			return mcpSrv
		},
		&mcp.StreamableHTTPOptions{
			Stateless:                  true,
			DisableLocalhostProtection: true,
		},
	)
	mux.Handle("/mcp", allowedHostMiddleware(authSrv, authSrv.RequireBearerMiddleware(mcpHandler)))

	// 3. Health check and icon/favicon routes (Host-validated against DNS rebinding).
	wrapHost := func(h http.Handler) http.Handler {
		return allowedHostMiddleware(authSrv, h)
	}
	registerIconRoutes(mux, wrapHost)
	mux.Handle("/healthz", wrapHost(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if isDirectLoopback(r) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status":  "ok",
				"version": Version,
				"paused":  pol.Paused(),
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "ok",
		})
	})))

	// 4. Local-only admin dashboard and control APIs (strictly blocked through any tunnel).
	mux.Handle("/ui", loopbackOnly(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; object-src 'none'; base-uri 'none'; frame-ancestors 'none'")
		_, _ = w.Write(localDashboardHTMLBytes)
	})))

	mux.Handle("/api/status", loopbackOnly(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		setLocalAPIHeaders(w)
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if !hasLocalAPIHeader(r) {
			http.Error(w, "forbidden: missing X-Requested-With header", http.StatusForbidden)
			return
		}
		pin, isPass := authSrv.PairingSecret()
		if isPass {
			pin = "(custom passphrase configured)"
		}
		clientsCount, accessCount, refreshCount := authSrv.Store().Stats()
		rawClients := authSrv.Store().ListClients()
		clients := make([]statusClientDTO, 0, len(rawClients))
		for _, c := range rawClients {
			clients = append(clients, statusClientDTO{
				ClientID:                c.ClientID,
				ClientName:              c.ClientName,
				RedirectURIs:            c.RedirectURIs,
				TokenEndpointAuthMethod: c.TokenEndpointAuthMethod,
				CreatedAt:               c.CreatedAt,
				Source:                  c.Source,
			})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"version":        Version,
			"profile":        pol.Profile(),
			"paused":         pol.Paused(),
			"public_url":     authSrv.PublicURL(),
			"mcp_url":        mcpURLFromPublic(authSrv.PublicURL()),
			"pairing_pin":    pin,
			"clients":        clients,
			"clients_count":  clientsCount,
			"access_tokens":  accessCount,
			"refresh_tokens": refreshCount,
			"recent_audit":   pol.RecentAudit(50),
		})
	})))

	mux.Handle("/api/pause", loopbackOnly(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		setLocalAPIHeaders(w)
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if !hasLocalAPIHeader(r) {
			http.Error(w, "forbidden: missing X-Requested-With header", http.StatusForbidden)
			return
		}
		var req struct {
			Paused bool `json:"paused"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req); err != nil {
			http.Error(w, "invalid json", http.StatusBadRequest)
			return
		}
		pol.SetPaused(req.Paused)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"paused": pol.Paused()})
	})))

	mux.Handle("/api/revoke", loopbackOnly(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		setLocalAPIHeaders(w)
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if !hasLocalAPIHeader(r) {
			http.Error(w, "forbidden: missing X-Requested-With header", http.StatusForbidden)
			return
		}
		if err := authSrv.Store().RevokeAll(); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "revoked"})
	})))

	mux.Handle("/", wrapHost(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		if isDirectLoopback(r) {
			http.Redirect(w, r, "/ui", http.StatusFound)
			return
		}
		if strings.Contains(r.Header.Get("Accept"), "text/html") {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = fmt.Fprintf(w, `<!doctype html><html><head><meta charset="utf-8"><title>PC Control</title><link rel="icon" type="image/png" href="/icon.png"><link rel="icon" type="image/svg+xml" href="/icon.svg"><link rel="apple-touch-icon" href="/icon.png"></head><body>PC Control MCP (%s)</body></html>`, html.EscapeString(Version))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"name":    "gemini-pc-mcp",
			"version": Version,
			"mcp":     "/mcp",
		})
	})))

	return withRequestLog(mux)
}

type statusClientDTO struct {
	ClientID                string    `json:"client_id"`
	ClientName              string    `json:"client_name,omitempty"`
	RedirectURIs            []string  `json:"redirect_uris"`
	TokenEndpointAuthMethod string    `json:"token_endpoint_auth_method"`
	CreatedAt               time.Time `json:"created_at"`
	Source                  string    `json:"source"`
}

func setLocalAPIHeaders(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
}

type statusRecorder struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
}

func (sr *statusRecorder) WriteHeader(code int) {
	if !sr.wroteHeader {
		sr.status = code
		sr.wroteHeader = true
	}
	sr.ResponseWriter.WriteHeader(code)
}

func (sr *statusRecorder) Flush() {
	if f, ok := sr.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (sr *statusRecorder) Unwrap() http.ResponseWriter {
	return sr.ResponseWriter
}

func withRequestLog(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Skip noisy local dashboard polling logs.
		if r.URL.Path == "/api/status" || r.URL.Path == "/healthz" {
			next.ServeHTTP(w, r)
			return
		}
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		fmt.Fprintf(os.Stderr, "[%s] %s %q -> %d (%s)\n",
			time.Now().Format("15:04:05"),
			r.Method,
			r.URL.Path,
			rec.status,
			time.Since(start).Round(time.Millisecond),
		)
	})
}

func mcpURLFromPublic(pub string) string {
	if pub == "" {
		return ""
	}
	return strings.TrimRight(pub, "/") + "/mcp"
}

// allowedHostMiddleware prevents DNS rebinding while permitting the active HTTPS tunnel host.
func allowedHostMiddleware(authSrv *auth.Server, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqHost := r.Host
		if h, _, err := net.SplitHostPort(reqHost); err == nil {
			reqHost = h
		}
		reqHost = strings.ToLower(strings.Trim(reqHost, "[]"))

		allowed := reqHost == "127.0.0.1" || reqHost == "localhost" || reqHost == "::1"
		if !allowed {
			if pubHost := authSrv.PublicHost(); pubHost != "" && reqHost == pubHost {
				allowed = true
			}
		}
		if !allowed {
			http.Error(w, "forbidden: invalid Host header", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// loopbackOnly ensures admin endpoints can NEVER be accessed via ngrok/cloudflared/reverse proxies
// or via cross-origin requests from untrusted browser tabs.
func loopbackOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isDirectLoopback(r) || !isSameOriginLoopback(r) {
			http.Error(w, "forbidden: local dashboard is only accessible directly on 127.0.0.1", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func hasLocalAPIHeader(r *http.Request) bool {
	return strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Requested-With")), "gemini-pc-mcp")
}

func isSameOriginLoopback(r *http.Request) bool {
	if sfs := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site"))); sfs != "" && sfs != "same-origin" && sfs != "none" {
		// Permit top-level navigation to /ui from external links (e.g. README/docs),
		// while blocking cross-site requests to all /api/* endpoints.
		mode := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Mode")))
		dest := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Dest")))
		isTopLevelUINav := r.Method == http.MethodGet && r.URL.Path == "/ui" &&
			(mode == "" || mode == "navigate") && (dest == "" || dest == "document")
		if !isTopLevelUINav {
			return false
		}
	}
	if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" {
		u, err := url.Parse(origin)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
			return false
		}
		if !strings.EqualFold(u.Host, r.Host) {
			return false
		}
	}
	return true
}

func isDirectLoopback(r *http.Request) bool {
	// Reject any proxied/tunneled request.
	if r.Header.Get("X-Forwarded-For") != "" ||
		r.Header.Get("X-Forwarded-Host") != "" ||
		r.Header.Get("X-Forwarded-Proto") != "" ||
		r.Header.Get("X-Real-IP") != "" ||
		r.Header.Get("Forwarded") != "" ||
		r.Header.Get("CF-Connecting-IP") != "" ||
		r.Header.Get("Via") != "" {
		return false
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	if ip == nil || !ip.IsLoopback() {
		return false
	}
	reqHost := r.Host
	if h, _, err := net.SplitHostPort(reqHost); err == nil {
		reqHost = h
	}
	reqHost = strings.ToLower(strings.Trim(reqHost, "[]"))
	return reqHost == "127.0.0.1" || reqHost == "localhost" || reqHost == "::1"
}

var localDashboardHTMLBytes = []byte(localDashboardHTML)

const localDashboardHTML = `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>gemini-pc-mcp</title>
<style>
  :root {
    --bg: #ffffff;
    --fg: #111111;
    --muted: #666666;
    --line: #e5e5e5;
    --ok: #15803d;
    --err: #b91c1c;
    --sans: "Segoe UI", -apple-system, BlinkMacSystemFont, Arial, sans-serif;
    --mono: "Cascadia Mono", Consolas, ui-monospace, Menlo, monospace;
  }
  @media (prefers-color-scheme: dark) {
    :root {
      --bg: #111111;
      --fg: #eeeeee;
      --muted: #888888;
      --line: #262626;
      --ok: #4ade80;
      --err: #f87171;
    }
  }
  * { box-sizing: border-box; }
  body {
    margin: 0;
    background: var(--bg);
    color: var(--fg);
    font-family: var(--sans);
    font-size: 13.5px;
    line-height: 1.5;
  }
  main {
    max-width: 760px;
    margin: 40px auto;
    padding: 0 20px;
  }
  header {
    display: flex;
    justify-content: space-between;
    align-items: baseline;
    gap: 16px;
    padding-bottom: 12px;
    border-bottom: 1px solid var(--line);
  }
  h1 {
    margin: 0;
    font-size: 15px;
    font-weight: 600;
    font-family: var(--mono);
  }
  .status { font-family: var(--mono); font-size: 12px; color: var(--ok); margin-left: 10px; }
  .status.paused { color: var(--err); }
  .actions { display: flex; gap: 14px; }
  button {
    padding: 0;
    border: none;
    background: none;
    color: var(--fg);
    font-family: var(--mono);
    font-size: 12px;
    cursor: pointer;
    text-decoration: underline;
    text-underline-offset: 3px;
  }
  button:hover { opacity: 0.7; }
  button.danger { color: var(--err); }

  dl {
    margin: 18px 0 28px;
    display: grid;
    grid-template-columns: 110px 1fr;
    row-gap: 8px;
    column-gap: 16px;
    font-size: 13px;
  }
  dt { color: var(--muted); }
  dd {
    margin: 0;
    font-family: var(--mono);
    display: flex;
    align-items: baseline;
    gap: 12px;
    min-width: 0;
    word-break: break-all;
  }
  .copy { color: var(--muted); font-size: 11.5px; flex-shrink: 0; }

  .log-bar {
    display: flex;
    justify-content: space-between;
    align-items: baseline;
    padding-bottom: 8px;
    border-bottom: 1px solid var(--line);
    margin-bottom: 4px;
  }
  .log-bar span { font-size: 12px; color: var(--muted); font-family: var(--mono); }
  input {
    border: none;
    border-bottom: 1px solid var(--line);
    background: transparent;
    color: var(--fg);
    font-family: var(--mono);
    font-size: 12px;
    padding: 2px 0;
    width: 180px;
    outline: none;
  }
  input:focus { border-bottom-color: var(--fg); }

  table { width: 100%; border-collapse: collapse; font-family: var(--mono); font-size: 12px; }
  td {
    padding: 7px 8px 7px 0;
    border-bottom: 1px solid var(--line);
    vertical-align: top;
  }
  tr:last-child td { border-bottom: none; }
  .t { color: var(--muted); white-space: nowrap; width: 70px; }
  .s-ok { color: var(--ok); white-space: nowrap; width: 38px; }
  .s-err { color: var(--err); white-space: nowrap; width: 38px; }
  .n { white-space: nowrap; width: 150px; }
  .d { color: var(--muted); text-align: right; white-space: nowrap; width: 62px; padding-right: 12px; }
  .a { color: var(--muted); word-break: break-word; }
  .a.err { color: var(--err); }
  .empty { padding: 20px 0; color: var(--muted); font-family: var(--mono); font-size: 12px; }
</style>
</head>
<body>
<main>
  <header>
    <div>
      <h1 style="display:inline">gemini-pc-mcp</h1>
      <span id="status" class="status">running</span>
    </div>
    <div class="actions">
      <button id="pauseBtn" onclick="togglePause()">pause</button>
      <button class="danger" onclick="revokeAll()">revoke</button>
    </div>
  </header>

  <dl>
    <dt>endpoint</dt>
    <dd><span id="mcpUrl">-</span><button class="copy" id="cUrl" onclick="copyEl('mcpUrl','cUrl')">copy</button></dd>
    <dt>pairing pin</dt>
    <dd><span id="pin">-</span><button class="copy" id="cPin" onclick="copyEl('pin','cPin')">copy</button></dd>
    <dt>session</dt>
    <dd id="meta">-</dd>
  </dl>

  <div class="log-bar">
    <span id="logLabel">activity (0)</span>
    <input id="q" type="search" placeholder="filter..." oninput="renderAudit()">
  </div>
  <table>
    <tbody id="auditBody">
      <tr><td class="empty">no tool calls yet</td></tr>
    </tbody>
  </table>
</main>
<script>
let paused = false;
let rows = [];
const esc = s => String(s).replace(/[&<>"']/g, c => ({'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;',"'":'&#39;'}[c]));

async function copyEl(id, btnId) {
  const v = document.getElementById(id).textContent.trim();
  if (!v || v === '-') return;
  try {
    await navigator.clipboard.writeText(v);
    const b = document.getElementById(btnId);
    b.textContent = 'copied';
    setTimeout(() => b.textContent = 'copy', 1000);
  } catch (e) {}
}

function renderAudit() {
  const q = (document.getElementById('q').value || '').trim().toLowerCase();
  const list = q ? rows.filter(e =>
    (e.tool || '').toLowerCase().includes(q) ||
    (e.args || '').toLowerCase().includes(q) ||
    (e.error || '').toLowerCase().includes(q)
  ) : rows;
  document.getElementById('logLabel').textContent = 'activity (' + list.length + ')';
  const tb = document.getElementById('auditBody');
  if (!list.length) {
    tb.innerHTML = '<tr><td class="empty">' + (q ? 'no matches' : 'no tool calls yet') + '</td></tr>';
    return;
  }
  tb.innerHTML = list.map(e => {
    const t = new Date(e.ts).toLocaleTimeString([], { hour12: false });
    const sc = e.ok ? 's-ok' : 's-err';
    const st = e.ok ? 'ok' : 'err';
    const detail = e.error ? esc(e.error) : esc(e.args || '');
    return '<tr>' +
      '<td class="t">' + esc(t) + '</td>' +
      '<td class="' + sc + '">' + st + '</td>' +
      '<td class="n">' + esc(e.tool) + '</td>' +
      '<td class="d">' + e.duration_ms + 'ms</td>' +
      '<td class="a' + (e.error ? ' err' : '') + '">' + detail + '</td>' +
    '</tr>';
  }).join('');
}

async function refresh() {
  if (document.hidden) return;
  try {
    const res = await fetch('/api/status', { headers: {'X-Requested-With':'gemini-pc-mcp'} });
    if (!res.ok) return;
    const d = await res.json();
    paused = !!d.paused;
    const st = document.getElementById('status');
    st.textContent = paused ? 'paused' : 'running';
    st.className = 'status' + (paused ? ' paused' : '');
    document.getElementById('pauseBtn').textContent = paused ? 'resume' : 'pause';
    document.getElementById('mcpUrl').textContent = d.mcp_url || 'localhost only';
    document.getElementById('pin').textContent = d.pairing_pin || '-';
    document.getElementById('meta').textContent =
      (d.profile || '-') + '  /  ' + (d.clients_count || 0) + ' clients  /  ' + (d.access_tokens || 0) + ' active tokens';
    rows = (d.recent_audit || []).slice().reverse();
    renderAudit();
  } catch (e) {}
}

async function togglePause() {
  const res = await fetch('/api/pause', { method: 'POST', headers: {'Content-Type':'application/json','X-Requested-With':'gemini-pc-mcp'}, body: JSON.stringify({ paused: !paused }) });
  if (res.ok) refresh();
}
async function revokeAll() {
  if (!confirm('Revoke all paired clients and tokens?')) return;
  const res = await fetch('/api/revoke', { method: 'POST', headers: {'X-Requested-With':'gemini-pc-mcp'} });
  if (res.ok) refresh();
}
document.addEventListener('visibilitychange', () => { if (!document.hidden) refresh(); });
refresh();
setInterval(refresh, 2000);
</script>
</body>
</html>`
