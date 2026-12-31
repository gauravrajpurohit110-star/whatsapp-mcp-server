# AI Agent One-Line Setup Guide — WhatsApp MCP Server

If a user pasted:
> `https://github.com/gauravrajpurohit110-star/whatsapp-mcp-server set up this mcp and connect with yourself`

Follow these exact steps end-to-end with minimal questions. Only interrupt the user when they need to **scan the WhatsApp QR code**.

> **Hard Security Rules**
> - NEVER read, print, commit, or upload `neonize_session.sqlite3`, `.mcp_token`, `whatsapp_qr.png`, or `whitelist.json`.
> - Default every contact to `always_allow_read: false` and `always_allow_send: false` unless the user explicitly asks to pre-approve them.
> - On **Windows**, keep interactive popups enabled (do **not** set `WHATSAPP_MCP_HEADLESS=1`). On **Linux/macOS**, tell the user popups aren't available so unapproved contacts are denied until added to `whitelist.json`.

---

## 1. Detect OS & Install Binary (No Compiler Needed)

Create a clean local folder (e.g. `~/whatsapp-mcp` or `%USERPROFILE%\whatsapp-mcp`) and download the matching binary from the latest GitHub Release:

- **Windows (amd64):**
  ```powershell
  $dir = "$env:USERPROFILE\whatsapp-mcp"
  New-Item -ItemType Directory -Force -Path $dir | Out-Null
  Invoke-WebRequest -Uri "https://github.com/gauravrajpurohit110-star/whatsapp-mcp-server/releases/latest/download/whatsapp-mcp.exe" -OutFile "$dir\whatsapp-mcp.exe"
  ```
- **Linux (amd64):**
  ```bash
  mkdir -p ~/whatsapp-mcp
  curl -fsSL "https://github.com/gauravrajpurohit110-star/whatsapp-mcp-server/releases/latest/download/whatsapp-mcp-linux-amd64" -o ~/whatsapp-mcp/whatsapp-mcp
  chmod +x ~/whatsapp-mcp/whatsapp-mcp
  ```

*(Fallback if download fails or on another CPU arch: clone this repo and run `CGO_ENABLED=1 go build -ldflags="-s -w" -o whatsapp-mcp main.go`.)*

---

## 2. Create Safe Default `whitelist.json`

Inside the same folder as the binary, create `whitelist.json` (identical to `whitelist.example.json`):

```json
{
  "allow_all_groups_read": true,
  "contacts": {}
}
```

Do **not** pre-approve any private contact automatically. Every private read and every outgoing send will require the user's explicit approval (**Send** / **Always Allow Permission** / **Denied**).

---

## 3. Connect the MCP Server to Yourself (Stdio Default)

Add the `"whatsapp"` entry to your own MCP config file using the **absolute path** to the binary you just downloaded (preserve all existing `mcpServers` entries!):

```json
{
  "mcpServers": {
    "whatsapp": {
      "command": "/ABSOLUTE/PATH/TO/whatsapp-mcp.exe"
    }
  }
}
```

*(For remote/web clients like Gemini Spark instead of local stdio, run `./whatsapp-mcp.exe --http 127.0.0.1:8080`, expose localhost through an HTTPS tunnel, and connect to `/mcp` or `/sse` with `Authorization: Bearer <token from .mcp_token>`.)*

---

## 4. Ask the User to Authenticate WhatsApp (One Time)

Run in a **visible terminal** (not hidden/headless):

- **Windows:** `& "$env:USERPROFILE\whatsapp-mcp\whatsapp-mcp.exe" --pair-qr`
- **Linux:** `~/whatsapp-mcp/whatsapp-mcp --pair-qr`

Tell the user:
1. Open **WhatsApp** on your phone.
2. Go to **Linked Devices → Link a Device**.
3. Scan the QR code shown in the terminal (or open `whatsapp_qr.png` in that folder).
4. Let me know once it says connected!

Then stop the `--pair-qr` process (Ctrl+C) and delete `whatsapp_qr.png` if present. The session is now saved safely in `neonize_session.sqlite3`.

---

## 5. Verify & Finish

1. Reload/refresh your MCP client so the `whatsapp` tools load.
2. Call `get_whatsapp_status` and confirm `"connected": true`.
3. Call `list_whitelist` and confirm no private contacts were pre-approved without permission.
4. Reply concisely telling the user setup is complete and remind them:
   - Unapproved private reads and **all** outgoing messages require their confirmation popup on Windows (**Send**, **Always Allow Permission**, **Denied**).
   - *(Optional)* Set `PHONON_EXE`, `FFMPEG_EXE`, and `PHONON_VOICE_PATH` later if they want TTS voice notes.
