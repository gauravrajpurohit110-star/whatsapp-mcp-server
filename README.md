<div align="center">

# WhatsApp MCP Server

**Connect any AI assistant to your personal WhatsApp — lightweight, local-first, and strictly permission-gated.**

[![Go](https://img.shields.io/badge/Go-1.26+-00ADD8?style=flat-square&logo=go&logoColor=white)](https://go.dev/)
[![MCP](https://img.shields.io/badge/Protocol-MCP-6C5CE7?style=flat-square)](https://modelcontextprotocol.io)
[![Platform](https://img.shields.io/badge/Platform-Windows%20%7C%20Linux-2D3436?style=flat-square)](#installation)
[![RAM](https://img.shields.io/badge/RAM-~30%20MB-00B894?style=flat-square)](#why-this-instead-of-browser-bots)
[![Release](https://img.shields.io/github/v/release/gauravrajpurohit110-star/whatsapp-mcp-server?style=flat-square&label=Release&color=0984E3)](https://github.com/gauravrajpurohit110-star/whatsapp-mcp-server/releases)

[One-Line Setup](#one-line-setup-recommended) · [Manual Quick Start](#quick-start) · [Features](#key-features) · [Tools](#available-mcp-tools) · [Security](#security--guardrails)

</div>

---

## One-Line Setup (Recommended)

Don't want to configure anything manually? Paste this single line into your agentic IDE (Antigravity, Cursor, Claude Code, Windsurf, etc.):

```text
https://github.com/gauravrajpurohit110-star/whatsapp-mcp-server set up this mcp and connect with yourself
```

Your AI assistant will follow [`SETUP_AGENT.md`](./SETUP_AGENT.md) to download the right binary, create your local `whitelist.json`, connect the MCP server to itself, and ask you to scan the WhatsApp QR code **once**. Everything else stays locked behind the guardrail popup until you approve it.

---

## The Problem

Connecting an AI assistant to WhatsApp usually forces an uncomfortable trade-off:

- **Heavy browser automation** spins up a headless Chrome/Edge instance that eats **500 MB–1 GB of RAM**, breaks on WhatsApp Web DOM updates, and drains laptop battery.
- **Cloud-hosted bots** store your WhatsApp encryption keys and private conversations on someone else's server.
- **Unrestricted AI access** lets a model freely read private 1-on-1 chats or fire off messages to the wrong contact with no confirmation step.

## The Solution

**WhatsApp MCP Server** is a single, native Go binary built on `whatsmeow` and the **Model Context Protocol (MCP)**. It speaks WhatsApp's Multi-Device WebSocket protocol directly—no browser required—keeps your session and message history strictly in a local SQLite database, and puts **you** in control with per-contact guardrails and on-demand approval popups.

---

## Why This Instead of Browser Bots?

| | WhatsApp MCP Server (Go) | Browser Bots (Puppeteer / Selenium) |
| :--- | :--- | :--- |
| **Memory Usage** | **30.5 MB idle RSS** (34 MB peak) | 500 MB – 1 GB+ RAM |
| **Idle CPU** | **0.00%** (measured over 10s idle) | Continuous background tabs |
| **Dependencies** | Single binary (no browser) | Chromium + Node/Python drivers |
| **Privacy** | 100% local SQLite DB | Often tied to cloud relays |
| **Safety** | Per-contact whitelist + approval popup | Usually all-or-nothing |
| **Transports** | Stdio + authenticated HTTP/SSE | Custom wrappers |

## Benchmarks

Measured on **`v1.6.1`** (Windows 11, AMD Ryzen 5 7520U, 13.8 GB RAM) against a live SQLite database (**4,262 messages · 2,908 contacts · 10.76 MB**):

| Metric | Value | Notes |
| :--- | :---: | :--- |
| **Idle Working Set (RSS)** | **30.5 MB** | Private memory: 56.5 MB |
| **Active Working Set (RSS)** | **33.8 MB** | Peak RSS: **34.0 MB** after 140+ calls + send |
| **Idle CPU (10s window)** | **0.00%** | 0.125s CPU before & after 10s sleep |
| **Cold start → MCP ready** | **1.66 s** | `initialize` + `tools/list` (21 tools: **1.21 ms**) |
| **Cold start → WA connected** | **2.71 s** | Full Multi-Device WebSocket handshake |

### Tool Round-Trip Latency (stdio JSON-RPC)

| Tool | Runs | Min | Median (p50) | p95 | Max |
| :--- | :---: | :---: | :---: | :---: | :---: |
| `list_whitelist` | 20 | 0.23 ms | **0.27 ms** | 0.67 ms | 1.21 ms |
| `list_chat_listeners` | 20 | 0.17 ms | **0.31 ms** | 0.39 ms | 0.44 ms |
| `list_scheduled_messages` | 20 | 0.24 ms | **0.32 ms** | 0.52 ms | 0.64 ms |
| `read_chat_messages` (`limit=20`) | 20 | 3.08 ms | **3.82 ms** | 5.46 ms | 6.31 ms |
| `get_whatsapp_status` | 20 | 6.94 ms | **7.70 ms** | 10.21 ms | 10.93 ms |
| `search_messages` (`limit=10`) | 20 | 9.08 ms | **10.66 ms** | 14.47 ms | 14.53 ms |
| `list_recent_chats` (`limit=15`) | 20 | 13.98 ms | **15.64 ms** | 17.90 ms | 18.76 ms |
| `send_whatsapp_message` (live E2E) | 1 | — | **644.0 ms** | — | — |

---

## How It Works

```mermaid
flowchart LR
    AI["AI Client<br/>(Claude, Cursor, Antigravity, Web)"] -->|Stdio or HTTPS + Bearer Token| MCP["whatsapp-mcp<br/>(Go MCP Server)"]
    MCP --> Guard{"Guardrail Check<br/>(whitelist.json)"}
    Guard -->|Group Read| DB[("Local SQLite<br/>(WAL Mode)")]
    Guard -->|Unapproved Private Read<br/>or Any Send| Popup["Desktop Approval Popup<br/>Allow Once · Always Allow · Deny"]
    Popup -->|Approved| WA["WhatsApp Multi-Device<br/>(whatsmeow WebSocket)"]
    Popup -->|Denied| AI
    DB <--> WA
```

---

## Key Features

- **Native & Ultra-Lightweight** — Single compiled binary speaking WhatsApp Multi-Device directly. Uses ~30 MB RAM and stays silent on stdout so MCP JSON-RPC never breaks.
- **Strict Permission Guardrails** — Reading group chats is configurable (`allow_all_groups_read`). Private 1-on-1 reads and unapproved sends require confirmation via a compact Windows popup (**Send** / **Allow Once**, **Always Allow Permission**, **Denied**) with a 45-second auto-deny countdown. File uploads use a separate `always_allow_send_files` permission (plain-text `always_allow_send` never authorizes local file uploads), custom `download_media` destinations outside `downloads/` always prompt once, auto-reply listeners require both send and read approval, contact renames require approval, and ambiguous names / broadcast / newsletter targets fail closed. On Linux/macOS, interactive popups are not available yet—unapproved actions fail closed until preconfigured in `whitelist.json`.
- **Privacy-Aware Search & Previews** — `search_messages` and `get_unread_messages` exclude unapproved private chats, and `list_recent_chats` automatically redacts their previews.
- **On-Demand Chat History Sync** — Keep your database small. Pull older message history for **one specific chat** whenever you need it via `sync_chat_history`, without mirroring your entire account.
- **Unread Tracking & Smart JID Resolution** — Filter by `unread_only`, check live read receipts, and query chats by phone number, contact name, group name, or `@lid` seamlessly.
- **On-Demand Media Downloads** — Stores encrypted media pointers and decrypts images, PDFs, videos, audio, and stickers locally only when requested (`download_media`).
- **Two Secure Transport Modes** — Run locally over **Stdio** for desktop AI apps, or launch **HTTP/SSE & Streamable HTTP** (`--http 127.0.0.1:8080`) protected by constant-time Bearer token auth.
- **Files & Optional Voice Notes** — Send text messages, upload documents (`send_whatsapp_document`), and optionally synthesize expressive TTS voice notes (`send_whatsapp_voice_message` with Gradium Phonon + `ffmpeg`).
- **Polls, Auto-Reply Listeners & Scheduled Messages** — Create native WhatsApp polls (`send_whatsapp_poll`), actively listen to a chat with optional auto-replies that stop on timeout, reply cap, or your own manual reply (`start_chat_listener`), and schedule persistent future messages stored in SQLite (`schedule_whatsapp_message`). All send-capable actions enforce the same approval guardrails.

---

## Quick Start

### 1. Download or Build

- **Prebuilt Binaries (Windows & Linux):** Download `whatsapp-mcp.exe`, `whatsapp-mcp-linux-amd64`, and `SHA256SUMS.txt` from the [Releases](https://github.com/gauravrajpurohit110-star/whatsapp-mcp-server/releases) page, then verify checksums:
  ```bash
  # Linux
  sha256sum -c SHA256SUMS.txt
  # Windows PowerShell
  Get-FileHash .\whatsapp-mcp.exe -Algorithm SHA256
  ```
- **Build from Source (Windows / Linux):** Requires Go 1.26+ with CGO and a C compiler (`gcc` / MinGW-w64):
  ```bash
  CGO_ENABLED=1 go build -trimpath -ldflags="-s -w" -o whatsapp-mcp.exe main.go
  go vet ./...
  go test -race -v ./...
  ```

### 2. Configure Your Whitelist

Copy the template and customize it with your own contacts:

```bash
cp whitelist.example.json whitelist.json
```

```json
{
  "allow_all_groups_read": true,
  "contacts": {
    "15551234567": {
      "name": "Example Contact",
      "always_allow_read": false,
      "always_allow_send": false
    }
  }
}
```

### 3. Pair WhatsApp (One-Time QR Scan)

```bash
./whatsapp-mcp.exe --pair-qr
```

Open WhatsApp on your phone → **Linked Devices** → **Link a Device** and scan the QR code printed in the terminal (or saved to `whatsapp_qr.png`). Once connected, your session is stored locally in `neonize_session.sqlite3`.

### 4. Connect Your AI Client

#### Option A — Local Desktop (Stdio Mode, Default)

Add to your MCP config (Claude Desktop, Cursor, Antigravity, etc.):

```json
{
  "mcpServers": {
    "whatsapp": {
      "command": "/absolute/path/to/whatsapp-mcp.exe"
    }
  }
}
```

#### Option B — Remote / Web AI Clients (HTTP/SSE + Bearer Auth)

Start the server bound strictly to localhost:

```bash
./whatsapp-mcp.exe --http 127.0.0.1:8080
```

On first run, a random Bearer token (`wmcp_...`) is generated and saved to `.mcp_token`. Expose `http://127.0.0.1:8080` through an encrypted HTTPS tunnel (such as OpenSSH `localhost.run`, Tailscale Funnel, or a named Cloudflare Tunnel), then configure your client with:

- **Streamable HTTP URL:** `https://<your-tunnel-domain>/mcp`
- **SSE URL:** `https://<your-tunnel-domain>/sse`
- **Header:** `Authorization: Bearer <token from .mcp_token>`

> [!TIP]
> Setting up with an AI coding assistant? Point it directly to [`SETUP_AGENT.md`](./SETUP_AGENT.md) for a step-by-step interactive walkthrough.

---

## Available MCP Tools

### Reading & History
| Tool | Purpose | Guardrail |
| :--- | :--- | :--- |
| `get_whatsapp_status` | Connection state, DB size, total & unread counts | Open |
| `list_recent_chats` | Recent chats with unread counts (`unread_only` filter) | Private previews redacted |
| `get_unread_messages` | Unread incoming messages across allowed chats | Filtered by whitelist |
| `read_chat_messages` | Messages by phone, name, group name, or JID (`unread_only`) | Popup for unapproved 1-on-1 |
| `search_messages` | Keyword search across stored messages | Filtered by whitelist |
| `sync_chat_history` | On-demand older message sync for one specific chat | Popup for unapproved 1-on-1 |
| `download_media` | Decrypt & save an attachment locally by `message_id` (default `<db-dir>/downloads`) | Popup for unapproved 1-on-1 + one-time prompt for custom `save_dir` |

### Sending, Polls & Scheduling
| Tool | Purpose | Guardrail |
| :--- | :--- | :--- |
| `send_whatsapp_message` | Send a text message to a contact or group | `always_allow_send` or popup |
| `send_whatsapp_document` | Upload and send a local file/document (symlink-resolved, sensitive paths blocked) | Separate `always_allow_send_files` or popup |
| `send_whatsapp_voice_message` | Optional TTS voice note (`PHONON_EXE` + `FFMPEG_EXE`) | `always_allow_send` or popup |
| `send_whatsapp_poll` | Send a native poll (2–12 options, single or multi-choice) | `always_allow_send` or popup |
| `schedule_whatsapp_message` | Persist a future message (`send_at` or `delay_seconds`) with atomic claim & retry | `always_allow_send` or popup |
| `list_scheduled_messages` | List scheduled messages (`pending`/`sending`/`sent`/`cancelled`/`expired`/`failed`/`all`) | Open |
| `cancel_scheduled_message` | Cancel a pending scheduled message by ID | Open |

### Active Chat Listeners & Auto-Reply
| Tool | Purpose | Guardrail |
| :--- | :--- | :--- |
| `start_chat_listener` | Monitor a chat and optionally auto-reply until timeout, max replies, or manual user reply | Send + read approval (auto-reply) / read approval (listen-only) |
| `list_chat_listeners` | View active/recent listeners, reply counts, and captured events | Unapproved events redacted |
| `stop_chat_listener` | Stop an active listener by ID, JID, phone, or name | Open |

### Groups & Permissions
| Tool | Purpose | Guardrail |
| :--- | :--- | :--- |
| `list_whatsapp_groups` | List joined groups with JIDs, names, and topics | Open |
| `get_group_participants` | List members and admins of a group | Respects `allow_all_groups_read` |
| `list_whitelist` | View current contact permissions | Open |
| `update_whitelist_contact` | Add/update/revoke contact permissions in `whitelist.json` (revokes across aliases) | Approval required to grant or rename |

---

## Optional Configuration

<details>
<summary><b>CLI Flags & Environment Variables</b></summary>

| Flag / Env Var | Default | Description |
| :--- | :--- | :--- |
| `--db` | `<exe-dir>/neonize_session.sqlite3` | Path to SQLite session & message database |
| `--whitelist` | `<exe-dir>/whitelist.json` | Path to whitelist permissions file |
| `--pair-qr` | `false` | Start in one-time QR pairing mode (`whatsapp_qr.png` removed on success) |
| `--version` | `false` | Print version and exit |
| `--http` | *(disabled)* | Run HTTP/SSE & Streamable HTTP on address (e.g. `127.0.0.1:8080`) |
| `--token` / `WHATSAPP_MCP_TOKEN` | `<exe-dir>/.mcp_token` | Bearer token for HTTP mode (never logged in plaintext to stderr) |
| `--list-groups` | `false` | Print joined groups as JSON and exit |
| `--get-group` | `""` | Print participants for a group name/JID and exit |
| `WHATSAPP_DEFAULT_COUNTRY_CODE` | `""` (disabled) | Optional prefix for 10-digit local phone numbers (e.g. `91` or `1`) |
| `WHATSAPP_MCP_HEADLESS` | `false` | Set `1`/`true` to deny all unapproved actions without launching popups |
| `WHATSAPP_MCP_TRUST_PROXY` | `false` | Set `1`/`true` only behind a trusted loopback proxy setting `X-Forwarded-For` |
| `WHATSAPP_INCLUDE_NEWSLETTERS` | `false` | Set `1`/`true` to store `@newsletter` channel messages |
| `WHATSAPP_ALLOW_SENSITIVE_SEND` | `false` | Bypass sensitive-file blocklist for `send_whatsapp_document` (not recommended) |
| `PHONON_EXE` | `PATH` lookup | Optional path to Gradium Phonon `ptts` / `ptts.exe` |
| `FFMPEG_EXE` | `PATH` lookup | Optional path to `ffmpeg` / `ffmpeg.exe` for Opus encoding |
| `PHONON_VOICE_PATH` | built-in voice | Optional `.safetensors` voice model path |

</details>

---

## Security & Guardrails

- **Local-Only Session Storage:** `neonize_session.sqlite3`, `.mcp_token`, `whitelist.json`, `downloads/`, and `whatsapp_qr.png` stay strictly on your machine and are excluded from version control.
- **Constant-Time Auth:** HTTP mode verifies every MCP request with `crypto/subtle.ConstantTimeCompare` and rejects missing/invalid tokens with `401 Unauthorized`.
- **Fail-Closed Defaults:** Unlisted or unapproved private contacts cannot be read or messaged without your explicit confirmation. If a popup is ignored for 45 seconds, the request is automatically denied.
- **Proxy-Safe Host Normalization:** Normalizes the `Host` header *only after* Bearer token authentication succeeds, keeping tunneled HTTPS connections clean without weakening auth.

---

## Troubleshooting

- **On-demand `sync_chat_history` returns no anchor message:** WhatsApp requires at least one message for that chat in your local SQLite DB to anchor an older-history request. Receive or send one message in that chat while connected, then retry.
- **Old media fails to download:** Very old attachments whose CDN link has expired on WhatsApp's servers can no longer be fetched remotely—only your phone's local storage retains them.
- **QR code not needed on restart:** Your session persists inside `neonize_session.sqlite3`. Only re-run `--pair-qr` if you manually unlink the device from your phone.

---

## Tech Stack

- **Language:** Go 1.26+
- **WhatsApp Protocol:** [`go.mau.fi/whatsmeow`](https://github.com/tulir/whatsmeow)
- **MCP SDK:** [`github.com/mark3labs/mcp-go`](https://github.com/mark3labs/mcp-go)
- **Storage:** SQLite via [`github.com/mattn/go-sqlite3`](https://github.com/mattn/go-sqlite3) (WAL mode)
- **QR Pairing:** `github.com/mdp/qrterminal/v3`, `github.com/skip2/go-qrcode`
- **Optional Voice Notes:** Gradium Phonon (`PHONON_EXE`) + `ffmpeg` (`FFMPEG_EXE`)

---

## License

Copyright (c) 2026 **Gaurav Rajpurohit**. All Rights Reserved. See [`LICENSE`](./LICENSE) for details.

<div align="center">

Developed by **Gaurav Rajpurohit** · [GitHub](https://github.com/gauravrajpurohit110-star) · [LinkedIn](https://www.linkedin.com/in/gaurav-rajpurohit-2795a53b7)

</div>
