# Local MCP clients (stdio mode)

When running locally with Gemini CLI, Claude Desktop, Cursor, or Antigravity, you do not need a tunnel or OAuth. Run `gemini-pc-mcp` with `--transport stdio` so the client launches it directly over stdin/stdout. On Linux, use the Linux binary path and start the client from your X11 desktop session for GUI tools.

Linux command example:

```json
{
  "mcpServers": {
    "pc-control": {
      "command": "/home/your-user/bin/gemini-pc-mcp",
      "args": ["start", "--transport", "stdio"]
    }
  }
}
```

## Gemini CLI

Add an entry to `~/.gemini/settings.json`:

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

## Claude Desktop

Add the same block to `%APPDATA%\Claude\claude_desktop_config.json`:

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

## Cursor / VS Code / Antigravity

Point your MCP config (`mcp.json` or `mcp_config.json`) at:

```json
{
  "mcpServers": {
    "pc-control": {
      "command": "C:\\path\\to\\gemini-pc-mcp.exe",
      "args": ["start", "--transport", "stdio", "--profile", "full"]
    }
  }
}
```

## Using a stricter profile for local agents

Pass `--profile balanced` or `--profile readonly` in `args` if you want a local coding agent to inspect screenshots, windows, and files without running arbitrary destructive shell commands. All calls in stdio mode are still written to the application's user data directory (for example `%LOCALAPPDATA%\gemini-pc-mcp\audit.jsonl` on Windows).
