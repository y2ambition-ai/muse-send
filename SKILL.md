---
name: muse-send
description: Send a task from a local agent to Meta Muse, continue a side chat, check connectivity, or refresh a paired device.
---

# Send to Meta Muse

Choose **one** target and send once. Capture stdout and the process exit code directly. **Never auto-resend on 5, 6, a timeout, or a missing receipt.** This CLI sends messages; it does not read replies.

## Setup

From the repository root with Go 1.25+ and Bash:

```bash
bash install.sh
export PATH="$HOME/.local/bin:$PATH"
muse-send --help
```

Stop on install errors. A new account setup needs the [one-time board pairing and local import](README.md#pairing); a token alone is insufficient. Leave the board unplugged after export. Never paste credentials or the flash image into chat.

The default directory is `$HOME/.config/muse-send` (0700). Keep `muse-sdk-token.env`, `muse-mac-state.json` and the lock file private (0600, no symlinks). Command flags `--state-dir` and `--sdk-file` override `MUSE_STATE_DIR` and `MUSE_SDK_FILE`. To check an existing setup, run `muse-send probe --json`. This goes online but does not send, wake or refresh.

## Send

Choose one line. Bind `TEXT` to the intended message, `FILE` to a text file, and `SESSION` to the saved side chat UUIDv4 as needed. Use the main chat only when requested.

```bash
muse-send --new --json -m "$TEXT" </dev/null
muse-send --session "$SESSION" --json -f "$FILE" </dev/null
muse-send --main --json -m "$TEXT" </dev/null
```

Use one nonblank UTF-8 body, at most 16384 bytes, no NUL. With `-m` or a real file, keep `</dev/null`: checking for duplicate input can consume the next command in a piped script. For a body on stdin, use `printf '%s' "$TEXT" | muse-send --new --json` instead. No interactive input.

Optional `--from demo --reply-via email` adds a text label, not a delivery route. Labels match `[a-z0-9][a-z0-9._-]{0,31}`. Explicit `--from` overrides both `MUSE_FROM` and `MUSE_REPLY_VIA`.

## Act on the exit code

| Code | Next action |
| --- | --- |
| 0 | For a send, require `verified: true`, save `message_id` and the side chat's `session_id`. Report delivery, not a reply. Use that session for follow-ups. |
| 2 | Correct the arguments, target, body or invalid NVS image. |
| 3 | Check state, permissions and lock contention. After an import failure, check whether state was already committed before doing anything else. |
| 4 | Send failed before chat write, or probe/refresh failed. Inspect `error` and any `failure_stage`, `failure_kind`, `failure_http_status`; resolve the issue or wait out the cooldown. |
| 5 | Write attempted, delivery unverified. Check the original chat using any available IDs before considering another send. |
| 6 | Output failed. The action may have succeeded. Check the original chat or local state first. |

If delivery remains uncertain, report that and stop. A fresh `--new` would create a different chat.

## Locking and idle periods

One process at a time per state directory. Allow for lock wait (`--lock-timeout`: default 90s, maximum 10m; import does not wait) plus up to 3m for a send. Never delete the lock. A send can request one wake on WebSocket upgrade 502, 503 or 504, then wait 30s before reconnecting. Wake cooldown persists across calls and can grow after failures.

Sends can refresh a token saved at least 3h ago or on a VM lookup 401. For long idle periods, an external scheduler can run `"$HOME/.local/bin/muse-send" refresh --json` every 24h. No daemon. Refresh neither sends nor wakes. A recent rotation (within 5 minutes) can give exit 0 with `rotated: false`. A failed attempt can leave a 5-minute cooldown; do not loop on `refresh_cooldown`.
