# Security policy

## Reporting a vulnerability

Because `gemini-pc-mcp` grants remote computer control, security bugs in OAuth handling, host/loopback isolation, policy enforcement, or input sanitization are treated as top priority.

Please do not open a public GitHub issue for unpatched security vulnerabilities. Instead:

1. Use GitHub's private vulnerability reporting ("Report a vulnerability" under the Security tab of `Waddah0-0/gemini-pc-mcp`), or
2. Contact the maintainer privately via GitHub profile links.

Include steps to reproduce, the version (`gemini-pc-mcp version`), OS, and the affected endpoint or tool. You can expect an initial response within 72 hours.

## Scope

In scope:
- Authentication bypasses in `internal/auth` (OAuth 2.1, PKCE, RFC 8707 resource binding, pairing PIN lockout/gate, CIMD SSRF checks, token revocation)
- Loopback isolation, CSRF, or clickjacking bypasses on `/ui` or `/api/*`
- DNS rebinding or `Host` validation bypasses on `/mcp`, `/oauth/*`, or `/.well-known/*`
- Policy profile or `allowed_paths`/`denied_paths` bypasses in `internal/policy`
- Command, argument, or symlink injection in `internal/platform` helpers (Windows PowerShell helpers for `InspectUI`, `Notify`, `PowerAction`, and Linux desktop helpers for `LaunchApp`, `RecyclePath`, `ClipboardGet`/`ClipboardSet`, `Notify`, `MediaControl`, `PowerAction`)

Out of scope:
- Intentional full-control behavior when running under `--profile full` with a valid authorized OAuth token (see [docs/security.md](docs/security.md))
