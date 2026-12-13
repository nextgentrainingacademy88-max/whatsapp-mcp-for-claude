# WhatsApp for Claude (local MCP server)

Let Claude read your WhatsApp messages, open the files people send you, listen to voice notes for you,
and send messages for you. Everything runs on **your own computer**. Nothing is uploaded to a server.

Based on [lharries/whatsapp-mcp](https://github.com/lharries/whatsapp-mcp) (MIT licence, thank you Luke
Harries). This version adds file reading, transcripts and a more reliable bridge.

![Example](./example-use.png)

## What it can do

From the original project:

- Search your chats and contacts, and read messages (one-to-one and groups).
- Send text messages, pictures, files and voice messages.

New in this version:

- **Open received files.** Claude can download a photo, video, voice note or document from a message.
  Photos are shown to Claude directly. PDF, Word, PowerPoint, Excel and text files are turned into text
  (scanned PDF pages are shown as pictures).
- **Voice notes and videos become text** (optional). A free speech model (Whisper) runs on your computer.
  No cloud service, no cost.
- **Old files.** Files whose download link has expired give a clear message. An experimental setting (`WA_MEDIA_REUPLOAD`, off by default) can ask your phone to upload them again.
- **Safer by default.** The bridge only listens on your own computer, needs a secret token that is made
  for you on the first start, and turns away anything that looks like a web page talking to it (requests
  with an `Origin` header, the wrong `Host` or the wrong content type). It refuses to send its own session
  and database files. Files are opened in a separate, time-limited process. Everything Claude reads from a
  message or file is marked as untrusted.
- Newer WhatsApp library, so contacts that WhatsApp hides behind an anonymous ID are matched to their
  phone number where possible.

## What you need

| Thing | Why | Windows | Mac |
|---|---|---|---|
| Go 1.26 or newer | runs the bridge | `winget install GoLang.Go` | `brew install go` |
| uv | runs the Python part (it fetches Python for you) | `winget install astral-sh.uv` | `brew install uv` |
| A C compiler | the bridge's database library needs one | `winget install BrechtSanders.WinLibs.POSIX.UCRT` (or MSYS2 / MinGW) | `xcode-select --install` |
| ffmpeg (optional) | only for sending voice messages from audio files | `winget install Gyan.FFmpeg` | `brew install ffmpeg` |
| Claude Desktop or Claude Code | the app you talk to | | |

Close and reopen your terminal after installing, so the new programs are found. Transcripts do **not** need
ffmpeg.

## Install

1. Get this folder onto your computer (download the zip from GitHub and unzip, or `git clone`).
   Put it somewhere permanent, for example `C:\Users\you\whatsapp-mcp` or `~/whatsapp-mcp`.
2. Install the Python parts. Open a terminal in the folder and run:

   ```
   cd whatsapp-mcp-server
   uv sync
   ```

   Want voice note and video transcripts too? Use this instead (a bigger download, about 1 GB):

   ```
   uv sync --extra transcribe
   ```

   You can add it later by running that command again.

### Start the bridge and link your phone

The bridge is the small program that stays connected to WhatsApp. Start it by double-clicking
`start-bridge.bat` (Windows) or running `bash start-bridge.sh` in a terminal (Mac). The very first start downloads and
builds things and can take a few minutes. (Or by hand: `cd whatsapp-bridge`, then `go run .`. On Windows
set `CGO_ENABLED=1` first.)

1. A **QR code** appears in the window.
2. On your phone: WhatsApp > Settings > **Linked devices** > **Link a device**, then scan the QR code.
3. Wait for "Successfully connected". Your messages start to download. Big accounts take a while.
4. **Keep this window open** whenever you want Claude to use WhatsApp.

Next time you start the bridge it connects without a QR code. WhatsApp may ask you to link again after
about 20 days; if the bridge says it was logged out, delete the file `whatsapp-bridge/store/whatsapp.db`
and start the bridge again to scan a new QR code.

Prefer a code over a QR? Set `WA_PAIR_PHONE` to your number with country code, digits only (for example
`15551234567`), before starting. The window then prints an 8-letter code to type in WhatsApp > Linked
devices > Link a device > Link with phone number instead.

### Connect Claude

**Claude Desktop.** Open Settings > Developer > Edit Config (the file is `claude_desktop_config.json`).
Add this, with the real path to the `whatsapp-mcp-server` folder (on Windows use double backslashes):

```json
{
  "mcpServers": {
    "whatsapp": {
      "command": "uv",
      "args": [
        "--directory",
        "C:\\Users\\you\\whatsapp-mcp\\whatsapp-mcp-server",
        "run",
        "main.py"
      ]
    }
  }
}
```

Mac example path: `/Users/you/whatsapp-mcp/whatsapp-mcp-server`. If Claude cannot find `uv`, give the full
path to it as the command (`where uv` on Windows, `which uv` on Mac). Restart Claude Desktop.

**Claude Code.** One command (replace `<path>` with the real folder, and keep the quotes if it has spaces):

```
claude mcp add --scope user whatsapp -- uv --directory "<path>/whatsapp-mcp-server" run main.py
```

Then ask: "Is WhatsApp connected?" Claude calls `whatsapp_status` and tells you.

## Things to ask Claude

- "What did Sam send me today?"
- "Open the PDF Maria sent yesterday and summarise it."
- "Listen to the last voice note from the family group."
- "Send Alex a message: I'm running 10 minutes late." (Claude should show you the text and ask first.)

## Tools

| Tool | What it does |
|---|---|
| `whatsapp_status` | Is the bridge running and linked? |
| `search_contacts` | Find a contact by name or number |
| `list_chats`, `get_chat`, `get_direct_chat_by_contact`, `get_contact_chats` | Browse chats |
| `list_messages` | Search and read messages (filters for chat, sender, dates, words) |
| `get_message_context` | Messages around one message |
| `get_last_interaction` | Latest message with a contact |
| `download_media` | Open a photo, document, voice note or video from a message (`pages` optional, e.g. `3-12`) |
| `send_message` | Send text |
| `send_file` | Send a picture, video or document from a file path |
| `send_audio_message` | Send an audio file as a voice message (needs ffmpeg) |

## Limits to know about

- Files older than about **30 days** often cannot be downloaded any more. WhatsApp deletes them. Ask the
  sender to resend, or open them on your phone.
- Transcripts can get **names and numbers wrong**, especially for mixed languages. Voice notes up to
  10 minutes, one at a time. The first transcript downloads the speech model (about 460 MB, one time):
  Claude will tell you to try again in a few minutes.
- Documents: up to 64 MB, up to 50 pages or slides per request, about 40,000 characters of text per request.
- Only messages that arrive **after** you link (plus the history WhatsApp sends at linking) are on your
  computer.
- Linked devices see messages only while the bridge is running. Keep your phone online now and then.

## Privacy and safety

- Your messages, session, API token and downloaded files stay in the `whatsapp-bridge/store` folder on your
  computer (downloads in `store/media`). Never share that folder, and never put it on GitHub (it is already
  in `.gitignore`).
- The only thing that leaves your computer is what Claude reads, which goes to Claude as part of your
  chat, like anything else you ask it about. Do not connect this if that is not acceptable for your chats.
- The bridge listens only on `127.0.0.1` (your own computer). Every call needs the token from
  `store/bridge-token` (or `WA_BRIDGE_TOKEN`); the MCP server reads it for you. Calls from a web page are
  turned away (they carry an `Origin` header, the wrong `Host`, or a content type other than JSON), and
  `send_file` refuses relative paths and the bridge's own database, session and token files.
- Messages and files come from other people. A message can contain text that tries to give Claude
  orders. The tools tell Claude to treat it as data, and your Claude app asks before sending. Keep that
  confirmation turned on and read what you approve.
- Downloaded files are cleaned from `store/media` after 30 days by default (messages are kept). Nothing
  else in `store` is ever deleted by that clean-up.

## Settings (all optional)

Set these as environment variables before starting the bridge or in the `env` section of the Claude
config. Nothing is needed for a normal install.

| Variable | Default | Meaning |
|---|---|---|
| `WA_STORE_DIR` | `store` (inside `whatsapp-bridge`) | Where the session, messages, token and files are kept. Set it on both the bridge and the MCP server, as an absolute path |
| `WA_BRIDGE_HOST` | `127.0.0.1` | Address the bridge listens on (the bridge only answers requests addressed to `127.0.0.1`, `localhost` or `[::1]` on its port) |
| `WA_BRIDGE_PORT` | `8080` | Port of the bridge |
| `WA_BRIDGE_URL` | `http://127.0.0.1:8080/api` | Where the Python part finds the bridge (set it if you change the port) |
| `WA_BRIDGE_TOKEN` | made for you | Secret the bridge requires on every call. Left empty, the bridge creates one in `store/bridge-token` and the MCP server reads it from there |
| `WA_MESSAGES_DB` | `<WA_STORE_DIR>/messages.db` | Python side: path to the message database (follows `WA_STORE_DIR`; set both to an absolute path if you change the store folder) |
| `WA_PAIR_PHONE` | empty | Link with a code instead of a QR, e.g. `15551234567` |
| `WA_RETENTION_DAYS` | `0` (keep messages forever) | Delete messages older than this many days |
| `WA_MEDIA_CACHE_DAYS` | `30` | Delete downloaded files after this many days (`0` keeps them) |
| `WA_MEDIA_REUPLOAD` | off | Set to `1` to let the bridge ask your phone to re-upload expired files (experimental) |
| `WA_QR_FILE` | empty | Also write the QR text to this file |
| `WA_OUTBOX_DIR` | empty | If set, the bridge only sends files from this folder (an absolute path) |
| `WHISPER_MODEL_DIR` | `whatsapp-mcp-server/whisper-models` | Where the speech model is stored |

## Troubleshooting

- **QR code looks broken.** Make the terminal window bigger or use a smaller font, or use `WA_PAIR_PHONE`.
- **`cgo: C compiler "gcc" not found` / `go-sqlite3 requires cgo`.** Install the C compiler from the table above,
  reopen the terminal, and make sure `CGO_ENABLED=1` (the start scripts set it).
- **Claude says the bridge is not reachable.** The bridge window is closed, still starting, or uses another
  port. Start it and ask again.
- **Claude says "message database not found".** The bridge has not started or linked yet, so nothing is
  stored. Start the bridge, link your phone and wait a minute. If you changed `WA_STORE_DIR`, set it for the MCP
  server too (in the `env` section of the Claude config).
- **Claude says the bridge is unauthorized (HTTP 401).** The MCP server and the bridge use different tokens or
  store folders. Set the same `WA_STORE_DIR` (or `WA_BRIDGE_TOKEN`) for both.
- **"Logged out".** Delete `whatsapp-bridge/store/whatsapp.db`, start the bridge, scan the QR code again.
- **Sending a voice message fails.** Install ffmpeg, or use `send_file`.
- **Transcript says "install the transcribe extra".** Run `uv sync --extra transcribe` in `whatsapp-mcp-server`
  and restart Claude.
- **Messages are out of date after a break.** Start the bridge; it catches up.
- **Claude Desktop does not list the server.** Check the JSON (commas, double backslashes), use the full path to
  `uv`, restart the app completely.

## For developers

Run these from the folder that holds `whatsapp-bridge` and `whatsapp-mcp-server`. The brackets keep each
group in its own folder, so you can paste all four lines at once:

```
(cd whatsapp-bridge && CGO_ENABLED=1 go vet ./... && CGO_ENABLED=1 go test ./...)
(cd whatsapp-mcp-server && uv sync --extra transcribe)
(cd whatsapp-mcp-server && uv run python -m unittest discover -s tests)
```

On Windows PowerShell, set `$env:CGO_ENABLED = "1"` first and run the groups one by one with `cd`, or use Git Bash.

## Licence

MIT. Original work (c) 2025 Luke Harries. Modifications (c) 2026 the contributors. See `LICENSE`.
