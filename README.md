# WhatsApp MCP Server

Most WhatsApp automation setups either spin up a heavy headless browser (500 MB–1 GB of RAM) or hand your private chat history over to a cloud service with zero per-contact safety checks.

**WhatsApp MCP Server** is a lightweight, native Go [Model Context Protocol (MCP)](https://modelcontextprotocol.io) server powered by `whatsmeow`. It runs directly against WhatsApp's Multi-Device WebSocket protocol (~30 MB RAM, near-zero idle CPU), stores messages locally in SQLite, and enforces strict per-contact permission guardrails before any AI assistant reads private chats or sends messages.

---

## Key Capabilities

- **Local & Lightweight:** Native Go binary with no Chromium/Puppeteer required. Your WhatsApp session and message database never leave your machine.
- **Strict Permission Guardrails:**
  - Group message reading can be enabled freely (`allow_all_groups_read`).
  - Private 1-on-1 reads and **all** outgoing messages require either explicit whitelist approval or interactive confirmation via a Windows popup (**Allow Once**, **Always Allow**, or **Deny**) with a 45-second timeout.
  - Search results and recent chat previews automatically filter/redact unapproved private chats.
- **On-Demand History & Media:**
  - Pull older messages for a single specific chat on demand (`sync_chat_history`) without bloating your database.
  - Track unread incoming messages (`unread_only` filter and `get_unread_messages`).
  - Download and decrypt attached images, PDFs, videos, and audio on demand (`download_media`).
- **Two Secure Transport Modes:**
  - **Stdio Mode** (default) for local desktop clients such as Claude Desktop, Cursor, or Antigravity.
  - **HTTP/SSE & Streamable HTTP Mode** (`--http 127.0.0.1:8080`) with constant-time Bearer token auth for remote/tunnelled clients.
- **Rich Messaging:** Send text messages, documents (`send_whatsapp_document`), and optional voice notes (`send_whatsapp_voice_message` via Gradium Phonon + `ffmpeg`).

---

## Quick Start

1. **Get the binary** from the [Releases](https://github.com/gauravrajpurohit110-star/whatsapp-mcp-server/releases) page (or build via the included GitHub Actions workflow).
2. **Create your local whitelist** from the template:
   ```bash
   cp whitelist.example.json whitelist.json
   ```
   Edit `whitelist.json` with the contacts you want to pre-approve.
3. **Pair WhatsApp once** (QR code):
   ```bash
   ./whatsapp-mcp.exe --pair-qr
   ```
   Open WhatsApp on your phone → **Linked Devices** → **Link a Device** and scan the QR code. The session is saved locally in `neonize_session.sqlite3`.
4. **Connect your MCP client:**
   - **Local (Stdio):**
     ```json
     {
       "mcpServers": {
         "whatsapp": {
           "command": "/path/to/whatsapp-mcp.exe"
         }
       }
     }
     ```
   - **Remote / HTTPS Tunnel (Bearer Auth):**
     ```bash
     ./whatsapp-mcp.exe --http 127.0.0.1:8080
     ```
     The server prints and persists a random Bearer token in `.mcp_token`. Connect your client to `/mcp` (Streamable HTTP) or `/sse` (SSE) with:
     ```text
     Authorization: Bearer <token>
     ```

For a step-by-step setup guide designed for AI coding assistants, see [`SETUP_AGENT.md`](./SETUP_AGENT.md).

---

## Available MCP Tools

| Tool | Description |
| :--- | :--- |
| `get_whatsapp_status` | Session connection health, DB stats, and unread count |
| `list_recent_chats` | Recent chats with unread counts (`unread_only` supported, private previews redacted) |
| `get_unread_messages` | Unread incoming messages across groups and approved private chats |
| `read_chat_messages` | Messages for a chat/contact/group (`unread_only`, `@lid` & name resolution) |
| `search_messages` | Keyword search across groups and approved private chats |
| `sync_chat_history` | On-demand older history sync for a single chat |
| `download_media` | Decrypt and save an attached image/file/audio/video locally |
| `send_whatsapp_message` | Send a text message (guardrail-protected) |
| `send_whatsapp_document` | Upload and send a local file (guardrail-protected) |
| `send_whatsapp_voice_message` | Optional TTS voice note (requires `PHONON_EXE` + `FFMPEG_EXE`) |
| `list_whatsapp_groups` | List joined groups with JIDs, names, and topics |
| `get_group_participants` | List members and admins for a group |
| `list_whitelist` | View current contact permissions |
| `update_whitelist_contact` | Add or update contact/group permissions in `whitelist.json` |

---

## Tech Stack

- **Language:** Go 1.23+
- **WhatsApp Protocol:** `go.mau.fi/whatsmeow`
- **MCP Framework:** `github.com/mark3labs/mcp-go`
- **Database:** SQLite (`github.com/mattn/go-sqlite3`, WAL mode)
- **QR & Pairing:** `github.com/mdp/qrterminal/v3`, `github.com/skip2/go-qrcode`
- **Optional Voice Notes:** Gradium Phonon (`PHONON_EXE`) + `ffmpeg` (`FFMPEG_EXE`)

---

## Credits

Developed by **Gaurav Rajpurohit** · [GitHub](https://github.com/gauravrajpurohit110-star) · [LinkedIn](https://www.linkedin.com/in/gaurav-rajpurohit-2795a53b7)
