# Beam for AI agents (MCP)

Beam ships a built-in **MCP** (Model Context Protocol) server. Any MCP-capable
AI client can use Beam as its file toolbox on the local machine: the AI
orchestrates, Beam executes every operation on the files it manages.

The AI never gets direct filesystem access. Each tool call is one HTTP request
to the local Beam server, so Beam's single-writer model, path validation,
size caps and audit log all stay in force.

## Quick start

```bash
Beam --mcp        # same as: Beam mcp
```

- If Beam is already running on port `2004`, the MCP server **attaches** to it.
- If not, it **starts the engine in-process** (no browser) and stops it again
  when the AI client disconnects.
- Stdout carries only JSON-RPC; every Beam message goes to stderr.

An AI client spawns this command itself (see below) — you normally never run it
by hand.

## Client setup

### opencode (V2)

```jsonc
{
  "$schema": "https://opencode.ai/config.json",
  "mcp": {
    "servers": {
      "beam": {
        "type": "local",
        "command": ["/path/to/Beam", "--mcp"],
        // Beam speaks the classic MCP handshake; legacy skips the
        // 2026-07-28 probe and connects immediately.
        "protocol": "legacy"
      }
    }
  }
}
```

Or from the CLI:

```bash
opencode mcp add beam --global -- /path/to/Beam --mcp
```

### Claude Desktop

`claude_desktop_config.json`:

```json
{
  "mcpServers": {
    "beam": { "command": "/path/to/Beam", "args": ["--mcp"] }
  }
}
```

### Cursor

`.cursor/mcp.json` (or the global equivalent) uses the same shape:

```json
{
  "mcpServers": {
    "beam": { "command": "/path/to/Beam", "args": ["--mcp"] }
  }
}
```

On Windows use the full `Beam.exe` path with escaped backslashes, for example
`"C:\\Program Files\\Beam\\Beam.exe"`.

## Tools

| Tool | What it does |
|---|---|
| `beam_status` | Server URL, shared folder, version, clients, idle countdown, limits |
| `beam_list` | File/folder tree, filtered by folder prefix or search substring |
| `beam_read` | Ranged file read (UTF-8 text, or base64 for binary) |
| `beam_download` | Save a Beam file to a local path |
| `beam_write` | Write inline content as a new file (verified upload) |
| `beam_upload` | Upload a local file (resumable verified pieces; `extract` unpacks a zip) |
| `beam_discover` | Find other Beam servers on the network (URL, IP, version, phone?) |
| `beam_send_to` | Send a local file/folder directly to another Beam device |
| `beam_delete` | Delete a file or folder |
| `beam_zip` | Zip a folder to disk (or `preflight` to preview files/bytes) |
| `beam_share` | Share a host path and get its LAN download URL |
| `beam_unshare` | Remove one shared entry by id |
| `beam_shares` | List the live shared entries |
| `beam_temp` | Managed folder path, size, warning threshold, quota |
| `beam_clean` | Wipe the managed temp folder |

Tool names are prefixed `beam_` so they stay unique next to other MCP servers
(opencode additionally namespaces them as `beam_beam_*`).

## How it works

- **Owner context without secrets.** The AI client runs on the same device as
  Beam, so its requests come from loopback and Beam already treats them as the
  device owner. The owner token is never exposed to the AI.
- **Verified transfers.** Uploads use Beam's V2 piece protocol: SHA-256 per
  piece, parallel lanes, automatic resume of missing pieces.
- **One audit trail.** Every operation lands in Beam's in-memory log like any
  browser action.

## Send files to another device

`beam_discover` finds Beam servers on the local network (ARP neighbors,
`beam.local`/`beam` name answers, then a concurrent `/health` sweep of the
local `/24` on port 2004), and `beam_send_to` uploads a local file or folder
straight to the chosen device — no chat, cloud, or manual IP typing. The
receiving Beam just sees an ordinary guest upload from this device, and the
files land in *its* managed folder.

Typical flow for an AI agent:

1. `beam_discover` → pick the target (e.g. the entry with `"is_phone": true`).
2. `beam_send_to` with `device` = that entry's `url` (or its IP, `beam.local`,
   the shorthand `"phone"`, or a discovered name), `local_path` = the file or
   folder on this device, and optional `path` for the target location.
   Folders keep their structure; empty/non-regular files are skipped and
   counted.

The target device must run Beam (desktop or the Android app) and be on the
same network — a shared Wi-Fi or one side's hotspot both work. Custom-port
targets are reachable by explicit URL/IP:`port`; the network sweep itself
uses Beam's fixed port 2004. Results are cached in memory for 10 seconds
(`force: true` rescans).

## Limits

| Item | Limit |
|---|---|
| `beam_read` payload | 64 KiB default, 4 MiB max per call |
| `beam_write` inline content | 8 MiB (use `beam_upload` for larger files) |
| Upload size | Unlimited by default (`BEAM_TEMP_QUOTA_BYTES` still applies) |
| Folder zip | Beam's caps: 2000 files / 4 GiB (`BEAM_MAX_ZIP_FILES`, `BEAM_MAX_ZIP_BYTES`) |
| File paths | Beam's normal rules: relative, depth ≤ 10, length ≤ 512, no dot segments |

Files handled by the tools live in Beam's managed folder
(`~/Downloads/Beam-Temp` on desktop). `beam_share` can index any host path Beam
allows (system roots are always blocked).

## Permissions

Tools run with full owner permissions: `beam_delete`, `beam_clean` and
`beam_unshare` execute immediately when the model calls them, with no
confirmation gate. Only connect an AI you trust, and prefer keeping Beam on a
trusted network.

## Troubleshooting

- **"port busy with another program"** on stderr: something that is not Beam
  holds port 2004. Stop it or run Beam on another port (`--port`) and pass the
  same port to the MCP command.
- **No tools in the client:** check the client's MCP logs; the server prints
  `Beam MCP جاهز (15 أدوات) على http://127.0.0.1:2004` to stderr.
- **`beam_discover` finds nothing:** the target must have Beam *running* (a
  stopped app answers nothing) on port 2004, on the same network segment.
  Try `force: true`, and check AP/client isolation on the router (many guest
  Wi-Fi modes block device-to-device traffic).
- **Smoke test by hand:**

  ```bash
  printf '%s\n' '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"smoke","version":"0"}}}' | Beam --mcp
  ```

  Expected: one JSON line with `"serverInfo":{"name":"beam",...}` and nothing
  else on stdout.
- **HTTPS instance:** attaching works too — the loopback self-signed
  certificate is accepted for these local calls.
