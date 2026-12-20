---
name: pc-control
description: Operating playbook for the gemini-pc-mcp PC Control connector. Use whenever controlling the host computer, reading or editing local files, running shell commands, managing windows, automating desktop apps, or running scheduled PC checkups.
---

# PC Control (`gemini-pc-mcp`) playbook

Follow these rules whenever using the `PC Control` MCP connector so tasks finish in fewer turns, stay accurate on the host desktop, and avoid wasting model limits.

## 1. Use silent tools first, GUI only when needed

- If a task only needs files, code, logs, system stats, running processes, clipboard text, or terminal output, use `fs_read`, `fs_write`, `fs_edit`, `fs_list`, `fs_search`, `fs_manage`, `shell_exec`, `shell_session_*`, `process_list`, `process_kill`, `system_info`, and `clipboard_*`.
- Never open File Explorer or Notepad just to read, search, or edit a file on disk.
- Only use visual GUI tools (`screen_capture`, `ui_inspect`, `ui_click`, `mouse_action`, `keyboard_action`, `gui_batch`) when the user wants desktop interaction or the target app has no CLI/file interface.

## 2. Batch calls to save turns and latency

- **Multiple reads -> `batch_read`:** Whenever you need 2 or more read-only calls (for example `screen_info` + `window_list` + `system_info`, or `fs_list` + `fs_read`, or `window_list` + `ui_inspect`), combine them into one `batch_read` call (`calls: [{"tool": "...", "args": {...}}]`). `batch_read` runs without write approval prompts.
- **Multiple writes or window actions -> `batch`:** Combine independent writes, edits, or window tiling calls (such as two `window_manage` calls or several `fs_edit` calls) into one `batch` call. Set `stop_on_error: true` when later calls depend on earlier ones. Never nest `batch` or `batch_read`.
- **Multi-step GUI -> `gui_batch`:** Chain `ui_click`, `ui_wait`, `click`, `type_text`, `key_combo`, `key_press`, and `sleep` into one `gui_batch` call, and set `capture_after: true` to inspect the updated screen in the same turn instead of making a separate `screen_capture` call.

## 3. Prefer accessibility inspection where available

- Call `ui_inspect` with `interactive_only: true` (and `window_handle` or `query` when you know the target window or button label) for Windows UI Automation or Linux/X11 AT-SPI controls. On Linux, this requires the desktop's AT-SPI accessibility bus and app bridge; if unavailable, fall back to screenshots and mouse coordinates.
- Prefer `ui_click` (or `{"type": "ui_click", ...}` inside `gui_batch`) over raw `x, y` clicks whenever the element is exposed in the accessibility tree.
- Fall back to `screen_capture` + `mouse_action` for custom-drawn views (web pages, canvas apps, games, or Electron windows with minimal accessibility trees). Use `coord_space: "screenshot"` or the coordinate mapping returned by `screen_capture` / `screen_info`. If your client omits screenshot pixels and only shows metadata, rely on `ui_inspect`, optional `ocr: true` / `save_temp: true` on `screen_capture`, or `Ctrl+A` / `Ctrl+C` + `clipboard_get` (restoring the previous clipboard afterward) to read page text cleanly.
- Linux desktop control requires an X11 session; Wayland is not currently supported.

## 4. Window focus, tiling, and typing hygiene

- Always focus the target window (`window_manage` with `action: "focus"`) before sending keyboard input so keystrokes never land in the Gemini app window.
- When tiling two apps side-by-side, read monitor bounds from `screen_info`, account for the desktop panel/work area, then `move_resize` the windows. Do not assume every desktop has a 48 px taskbar or that monitor coordinates start at `(0,0)`.
- For large text blocks, prefer `fs_write` / `fs_edit` on the file directly, or `clipboard_set` followed by `Ctrl+V` when pasting into a GUI editor.

## 5. Interactive shells, phone control, and scheduled tasks

- Use `shell_exec` for short one-shot commands. Use `shell_session_start`, `shell_session_send`, and `shell_session_close` for persistent terminal state, interactive prompts, or dev servers.
- When running from mobile or inside a scheduled Gemini task (for example checking a build, inspecting an Antigravity or IDE session, or resuming work after a limit reset), start with silent checks (`window_list`, `process_list`, `fs_read`, `shell_exec`) before taking screenshots or moving the mouse.
- Call `notify` with a brief summary at the end of long or scheduled tasks.

## 6. Safety and verification

- Keep deletes reversible: `fs_manage` uses the Windows Recycle Bin or Linux desktop Trash by default where supported. Never request permanent deletion unless the user explicitly asks for it.
- Do not run destructive shell commands, kill system processes, or trigger `system_power` (`sleep` / `lock`) unless the user asked for it.
- Verify the result (command output, `capture_after: true`, or reading back the modified lines) before reporting completion. State exact file paths, values, or errors plainly.
