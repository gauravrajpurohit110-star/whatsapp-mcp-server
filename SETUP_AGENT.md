# AI Agent Setup Guide — WhatsApp MCP Server

This guide is written specifically for an AI coding assistant helping a user install, authenticate, customize, and securely connect **WhatsApp MCP Server**.

> **Security Rule:** Never ask the user to paste their `neonize_session.sqlite3`, `.mcp_token`, or personal contacts into public logs, commits, or pull requests. Keep `whitelist.json`, `*.sqlite3*`, and `.mcp_token` strictly local and gitignored.

---

## Step 1: Obtain the Binary

Choose one option based on the user's OS and preferences:

- **Option A — Prebuilt Windows Binary (Recommended, zero local Go required):**
  Download `whatsapp-mcp.exe` from the repository's **Latest Release** on GitHub and place it in a dedicated local folder (e.g. `~/whatsapp-mcp/`).
- **Option B — Cloud Build via GitHub Actions:**
  Fork/clone the repo and trigger `.github/workflows/build.yml` (`workflow_dispatch`) to cross-compile `whatsapp-mcp.exe` in the cloud.
- **Option C — Build Locally (only if Go + CGO + MinGW/GCC are already installed):**
  ```bash
  CGO_ENABLED=1 go build -ldflags="-s -w" -o whatsapp-mcp.exe main.go
  ```

---

## Step 2: Create the User's Whitelist

1. Copy the template:
   ```bash
   cp whitelist.example.json whitelist.json
   ```
2. Ask the user which policy they want:
   - Should group reading be allowed automatically? (`"allow_all_groups_read": true` or `false`)
   - Which contacts (phone numbers with country code, digits only, e.g. `15551234567`) should be pre-approved for `always_allow_read` or `always_allow_send`?
3. Save their answers into `whitelist.json` (leave sensitive contacts as `false` so the interactive guardrail popup asks each time).

---

## Step 3: Authenticate WhatsApp (One-Time Pairing)

Run the binary in pairing mode inside a visible terminal so the user can scan the QR code:

```bash
./whatsapp-mcp.exe --pair-qr
```

Instruct the user:
1. Open **WhatsApp** on your phone.
2. Go to **Settings / Menu → Linked Devices → Link a Device**.
3. Scan the QR code shown in the terminal (or open `whatsapp_qr.png` generated in the same folder).
4. Wait until the terminal prints `WhatsApp connected successfully!`, then press `Ctrl+C`.
5. Delete `whatsapp_qr.png` if desired (it is gitignored).

The session is now persisted in `neonize_session.sqlite3`. Do **not** commit or share this file.

---

## Step 4: Configure the MCP Client

Ask the user whether they want **Local Desktop (Stdio)** or **Remote/Web (HTTP + Bearer Auth)**.

### Mode A: Local Desktop (Stdio — Default)

Add this entry to the user's MCP config file (Claude Desktop, Cursor, Antigravity, etc.):

```json
{
  "mcpServers": {
    "whatsapp": {
      "command": "/ABSOLUTE/PATH/TO/whatsapp-mcp.exe"
    }
  }
}
```

### Mode B: Remote / Web Client (HTTP/SSE + Bearer Auth)

1. Start the server bound strictly to localhost:
   ```bash
   ./whatsapp-mcp.exe --http 127.0.0.1:8080
   ```
   - On first run, it generates a cryptographically random Bearer token (`wmcp_...`) and saves it to `.mcp_token` (or supply your own via `--token` / `WHATSAPP_MCP_TOKEN`).
   - Never bind to `0.0.0.0` without a TLS reverse proxy and firewall.
2. Expose `http://127.0.0.1:8080` over **HTTPS** using a tunnel (e.g. `localhost.run` via OpenSSH, Tailscale Funnel, or a named Cloudflare Tunnel):
   ```bash
   ssh -o StrictHostKeyChecking=no -o ServerAliveInterval=30 -R 80:127.0.0.1:8080 nokey@localhost.run
   ```
3. Configure the remote AI client with:
   - **Streamable HTTP URL:** `https://<tunnel-domain>/mcp`
   - **SSE URL (if required):** `https://<tunnel-domain>/sse`
   - **Header:** `Authorization: Bearer <token from .mcp_token>`

---

## Step 5: Optional Voice Notes Setup

To enable `send_whatsapp_voice_message`, set these environment variables (or add the executables to `PATH`):

- `PHONON_EXE` — path to `ptts.exe` (Gradium Phonon CLI)
- `FFMPEG_EXE` — path to `ffmpeg.exe` (for Opus `.ogg` encoding)
- `PHONON_VOICE_PATH` — *(optional)* path to a custom `.safetensors` voice file

If these are not installed, all other 13 text, media, history, group, and whitelist tools continue to work normally.

---

## Step 6: Verify the Setup

Call these MCP tools after restarting/reloading the client:
1. `get_whatsapp_status` — confirm `"connected": true` and non-zero `contacts_count`.
2. `list_whitelist` — confirm the user's permission rules match what they requested.
3. `list_whatsapp_groups` — confirm groups load cleanly.

If a user wants to pull older messages for a specific chat, call `sync_chat_history(chat_jid, count=50)`. Note that on-demand sync requires at least 1 anchor message for that chat in the local SQLite database.

---

## Safety Checklist Before Finishing

- [ ] `neonize_session.sqlite3`, `.mcp_token`, `whitelist.json`, and `whatsapp_qr.png` are NOT committed to git.
- [ ] HTTP mode (if used) binds to `127.0.0.1`, uses HTTPS, and enforces Bearer token authentication.
- [ ] Unapproved private chats remain `always_allow_read: false` and `always_allow_send: false` unless the user explicitly requested otherwise.
