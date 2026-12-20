# Contributing to gemini-pc-mcp

PRs, bug reports, and platform ports are welcome.

## Repository layout

```text
cmd/gemini-pc-mcp/     CLI entrypoint (start, init, doctor, revoke, version)
internal/auth/         Embedded OAuth 2.1 server, DPAPI store, consent UI
internal/config/       YAML config loader, env overrides, validation
internal/platform/     OS abstraction interface (platform.go) + build-tagged backends
internal/policy/       Permission profiles, kill-switch, rate limiter, JSONL audit log
internal/server/       MCP server setup, Streamable HTTP / Stdio transports, local /ui
internal/tunnel/       Tunnel runners (tailscale, ngrok, cloudflared)
pkg/tools/             Modular MCP tool packs (shell, fs, gui, window, system)
```

## Development workflow

Requires Go 1.27+.

```powershell
# Run vet and tests
go vet ./...
go test -v ./...

# Build compact Windows binary
go build -ldflags="-s -w" -o bin\gemini-pc-mcp.exe .\cmd\gemini-pc-mcp
```

For Linux/X11, build with:

```sh
go build -ldflags="-s -w" -o bin/gemini-pc-mcp ./cmd/gemini-pc-mcp
```

Linux desktop integration requires an active X11 session and the XTEST extension. `xclip` is required for clipboard operations and Unicode typing; notification, media, and brightness integrations use optional desktop commands.

## Platform backends

All OS-specific logic lives behind the `Platform` interface in `internal/platform/platform.go`.

- `windows.go`, `screen_windows.go`, `input_windows.go`, `window_windows.go`, `extra_windows.go` implement Windows natively.
- `linux.go`, `screen_linux.go`, `input_linux.go`, and `window_linux.go` implement Linux/X11.
- `other.go` provides minimal fallbacks for operating systems without a backend.

Linux Wayland control and macOS support are not implemented. Keep OS-specific code behind build tags and preserve the shared `Platform` contract.

## Adding a new tool

1. Keep tools small, focused, and well-typed with `jsonschema` struct tags.
2. Register through `tools.Register` (or `tools.RegisterRaw` for `ImageContent` / custom content) so policy profiles, kill-switch, rate limiting, and audit logging apply automatically.
3. Always set accurate `mcp.ToolAnnotations` (`ReadOnlyHint`, `DestructiveHint`, `IdempotentHint`, `OpenWorldHint`) because clients like the Gemini app rely on them for confirmation prompts.
4. Add or update tests in `internal/server/server_test.go`.
