//go:build dev

package ethol

import (
	"log/slog"
	"strings"
	"time"
)

const isDevBuild = true

// DefaultLogLevel returns slog.LevelDebug in dev builds.
func DefaultLogLevel(_ bool) slog.Level {
	return slog.LevelDebug
}

func devLog(msg string, args ...any) {
	//nolint:sloglint // dynamic message forwarding in dev logger
	slog.Debug(msg, args...)
}

func devLogHTTP(method, rawURL string, status int, dur time.Duration, err error) {
	rawURL = redactDevURL(rawURL)
	if err != nil {
		slog.Debug("dev: http request error", "method", method, "url", rawURL, "duration", dur, "error", err)
		return
	}
	slog.Debug("dev: http request", "method", method, "url", rawURL, "status", status, "duration", dur)
}

func devLogTelegramCommand(chatID int64, cmd string, dur time.Duration, replyLen int, err error) {
	if err != nil {
		slog.Debug("dev: telegram command failed", "chat_id", chatID, "cmd", cmd, "duration", dur, "error", err)
		return
	}
	slog.Debug("dev: telegram command handled", "chat_id", chatID, "cmd", cmd, "duration", dur, "reply_len", replyLen)
}

func devLogDiscordCommand(channelID string, cmd string, dur time.Duration, replyLen int, err error) {
	if err != nil {
		slog.Debug("dev: discord command failed", "channel_id", channelID, "cmd", cmd, "duration", dur, "error", err)
		return
	}
	slog.Debug("dev: discord command handled", "channel_id", channelID, "cmd", cmd, "duration", dur, "reply_len", replyLen)
}

func devLogWhatsAppCommand(chatJID string, cmd string, dur time.Duration, replyLen int, err error) {
	if err != nil {
		slog.Debug("dev: whatsapp command failed", "chat_jid", chatJID, "cmd", cmd, "duration", dur, "error", err)
		return
	}
	slog.Debug("dev: whatsapp command handled", "chat_jid", chatJID, "cmd", cmd, "duration", dur, "reply_len", replyLen)
}

func redactDevURL(rawURL string) string {
	for _, key := range []string{"token", "key", "password", "secret"} {
		if i := strings.Index(rawURL, key+"="); i >= 0 {
			if end := strings.IndexByte(rawURL[i:], '&'); end >= 0 {
				rawURL = rawURL[:i] + key + "=[REDACTED]" + rawURL[i+end:]
			} else {
				rawURL = rawURL[:i] + key + "=[REDACTED]"
			}
		}
	}
	return rawURL
}
