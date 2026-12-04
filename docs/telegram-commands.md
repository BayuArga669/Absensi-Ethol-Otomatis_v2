# Telegram Bot Commands

This document describes all interactive commands available through the Telegram bot.

## Authorization

The bot only processes commands sent from the configured `TELEGRAM_CHAT_ID`.
The bot ignores messages from unauthorized users.
When configured with `TELEGRAM_COMMAND_THREAD_ID`, the bot only accepts and replies to commands within the specified forum topic thread. Commands or button presses sent outside that topic are ignored or rejected. When configured with `TELEGRAM_NOTIF_THREAD_ID`, commands and button presses sent within the notification topic thread are rejected.
Commands can include bot mention suffixes (for example, `/status@my_bot`).
The command parser removes these suffixes before execution.
Incoming commands are throttled via a token bucket (burst: 3, refill: 1 token/second, with a 5-second warning cooldown). Outgoing messages are automatically split across multiple messages if exceeding 4,000 characters.
The bot operates as a single-message interface to keep the chat clutter-free. Tapping inline keyboard buttons or submitting typed commands seamlessly updates the active message in-place via Telegram's `editMessageText` API without producing new message clutter or redundant alerts. When commands are typed manually, the user's prompt is removed immediately in the background upon receipt, and a typing indicator is broadcast while the response is generated.

For group chats, set `TELEGRAM_ALLOWED_USER_IDS`. Empty allowlist rejects all group users. Direct chats retain existing chat ID authorization.
Command replies automatically attach an interactive inline keyboard (`InlineKeyboardMarkup`) containing clean action buttons (e.g. `📅 Jadwal`, `📝 Tugas`, `👥 Presensi Kelas`, `📊 Rekap`, `⚡ Scan Presensi`, `📌 Hari Ini`, `ℹ️ Status`, `❓ Bantuan`) that transmit slash commands via background `callback_query` without posting user message bubbles into the chat.
Additionally, all bot commands support human-friendly text aliases (with or without emoji, plain lowercase words, case-insensitive, e.g. `jadwal`, `tugas`, `ujian`, `matkul`, `whoami`, `relogin`).

---

## Command Reference

### Service Control Commands

#### `/ping`
- **Description:** Checks if the service is online.
- **Response:** `🏓 Pong!`

#### `/help` or `/start`
- **Description:** Returns the complete menu of available commands.

#### `/status`
- **Description:** Returns a detailed report of system status.
- **Included Details:**
  - Service uptime.
  - Active schedule mode and interval.
  - Scan counts and success rates.
  - Last scan time and duration.
  - Paused state.
  - Go runtime memory usage and goroutine count.

#### `/debug`
- **Description:** Returns full runtime diagnostics for troubleshooting.
- **Included Details:**
  - Go version, OS, architecture, PID, CPU count, goroutine count.
  - Memory statistics: heap allocation, GC cycle count.
  - Daemon configuration: worker count, min/max delay and stagger ranges, current scan mode, last scan timestamp.
  - Storage: state file path, recorded key count, course and academic cache entry counts.
  - CAS session: authenticated user name and NRP.

#### `/pause`
- **Description:** Pauses automatic background attendance scanning (requires `ETHOL_AUTO_PRESENCE=true`).
- **Response:** Confirms that automatic scanning is suspended.

#### `/resume`
- **Description:** Resumes automatic background scanning (requires `ETHOL_AUTO_PRESENCE=true`).
- **Response:** Confirms that automatic scanning is active.

---

## Information Commands

#### `/whoami`
- **Description:** Displays the identity of the authenticated student.
- **Included Details:** Student name, NRP, and internal student ID number.

#### `/courses`
- **Description:** Lists all enrolled courses for the active academic semester.

#### `/today`
- **Description:** Displays recorded attendance for the current day (requires `ETHOL_AUTO_PRESENCE=true`).

#### `/jadwal`
- **Description:** Shows the complete weekly class timetable grouped by day.

#### `/ujian`
- **Description:** Displays scheduled midterm (UTS) and final (UAS) online exam timetables with time windows, room, and lecturer.

#### `/tugas`
- **Description:** Lists open and pending assignments across all enrolled courses with sorted deadlines and urgency indicators.

#### `/materi`
- **Description:** Lists uploaded lecture materials and recorded video links.

#### `/pengumuman`
- **Description:** Displays active campus announcements and important administrative bulletins.

#### `/presensi_kelas`
- **Description:** Shows the student attendee list, yet-to-present student list, and attendance count for the currently active class session (requires `ETHOL_AUTO_PRESENCE=true`).
- **Note:** Responses are cached for 20 seconds to prevent hammering the ETHOL roster API.

#### `/rekap`
- **Description:** Displays overall attendance percentages and a course-by-course breakdown for the semester.

#### `/export`
- **Description:** Sends the semester attendance recap as a CSV document.
- **Response:** Uploads `rekap_presensi_<date>.csv` and confirms delivery.

---

## Action Commands

#### `/check`
- **Description:** Manually triggers an immediate scan of all courses for active presence sessions (requires `ETHOL_AUTO_PRESENCE=true`).
- **Response:** Reports whether any open attendance sessions were found or submitted.
- **Note:** Enforces a 15-second cooldown between scan invocations.

#### `/relogin`
- **Description:** Forces a session re-authentication against the PENS CAS server.
- **Response:** Confirms successful authentication or reports an error message.
- **Note:** Enforces a 30-second cooldown between invocations to prevent rapid re-authentication loops.

---

## Proactive Reminders

When Telegram, Discord, and/or WhatsApp is configured, the daemon polls the schedule and task list every 5 minutes and pushes reminders automatically:

- **Class start:** sent when a class begins within 15 minutes.
- **Task deadline:** sent when a pending assignment is due within 24 hours.

Each reminder is delivered once; sent keys are deduplicated in memory and expire after 48 hours.

---

## Discord Bot Support

All commands above (including CSV `/export`) and proactive alerts also work in Discord when `DISCORD_TOKEN` and `DISCORD_CHANNEL_ID` are set:

- **Invocation styles:** Prefix commands (default `!status`, `!jadwal`, `!export`), bot mentions (`@Bot status`, `@Bot !jadwal`), slash-prefixed text (`/status`), or plain aliases (`jadwal`, `tugas`, `rekap`, `ping`).
- **Privacy & channel alerts:** Discord replies omit personal student identity (`Pengguna`, `/whoami`, CAS user info) and hide internal auto-presence controls (`/check`, `/today`, `/pause`, `/resume`, scan statistics) while keeping background attendance functioning silently; `!presensi_kelas` displays only students who have not attended yet (`Belum Presensi`), and active-presence notifications ping `@everyone`.
- **Channel & user authorization:** Server channel commands require matching `DISCORD_CHANNEL_ID`; when `DISCORD_ALLOWED_USER_IDS` is set, only listed Discord user IDs are accepted (both in the channel and via DM).
- **Formatting:** ETHOL HTML responses are automatically converted to Discord Markdown and split into chunks under 2,000 characters.
- **Developer Portal requirement:** Enable **Message Content Intent** under Bot settings so the bot can read prefix and alias messages in server channels.

---

## WhatsApp Bot Support

All commands above (including CSV `/export` attachments) and proactive alerts also work natively over WhatsApp via `whatsmeow` when `WHATSAPP_ENABLED=true` or `WHATSAPP_CHAT_JID` is configured:

- **First-run pairing:** Scan the QR code printed to the terminal using **WhatsApp > Linked Devices > Link a Device**, or set `WHATSAPP_PHONE` to generate an 8-digit phone pairing code. The session persists in SQLite (`<state>.whatsapp.db` or `WHATSAPP_DB_PATH`) and automatically re-prompts a fresh QR code if unlinked/logged out (`401`).
- **Invocation styles:** Prefix commands (default `!status`, `!jadwal`, `!export`), `@bot` mentions in groups, `/command`, or plain aliases (`jadwal`, `tugas`, `rekap`, `ping`).
- **Privacy mode, absentees-only roster & tag-all alerts:** `WHATSAPP_PRIVACY_MODE` defaults to `true` matching Discord—replies omit personal student info/auto-presence commands, `!presensi_kelas` displays only students who have not attended yet (`Belum Presensi`), and active-presence notifications tag `@all` across group participants via WhatsApp mentions.
- **Multi-user chat support:** When `WHATSAPP_PRIVACY_MODE=true`, `WHATSAPP_ALLOW_ALL_CHATS` defaults to `true`, allowing any user or group to send commands directly to the bot (while proactive alerts go to `WHATSAPP_CHAT_JID`, and `WHATSAPP_ALLOWED_USERS` can still restrict senders if desired).
- **Group discovery:** Connecting with `WHATSAPP_CHAT_JID=self` logs joined group names and `@g.us` JIDs on startup so you can copy a class group JID easily.
