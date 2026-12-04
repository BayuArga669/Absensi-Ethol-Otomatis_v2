package ethol

import (
	"context"
	"errors"
	"fmt"
	"html"
	"strings"
)

// Notifier dispatches alerts, lifecycle notifications, and exported documents
// to a configured messaging platform (Telegram, Discord, or both).
type Notifier interface {
	SendMessage(ctx context.Context, text string) error
	SendCommandDocument(ctx context.Context, filename string, content []byte, caption string) error
	NotifyPresenceSuccess(ctx context.Context, mkName, dosen, key, respMsg string) error
	NotifyServerError(ctx context.Context, err error) error
	NotifyServerRecovery(ctx context.Context) error
	NotifyAuthFailure(ctx context.Context, err error) error
	NotifyStartup(ctx context.Context, info StartupInfo) error
}

type documentSenderFunc func(ctx context.Context, filename string, content []byte, caption string) error

type documentSenderContextKey struct{}

type discordModeContextKey struct{}

func withDiscordMode(ctx context.Context) context.Context {
	return context.WithValue(ctx, discordModeContextKey{}, true)
}

func isDiscordMode(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(discordModeContextKey{}).(bool)
	return v
}

func withDocumentSender(ctx context.Context, sender documentSenderFunc) context.Context {
	if sender == nil {
		return ctx
	}
	return context.WithValue(ctx, documentSenderContextKey{}, sender)
}

func documentSenderFromContext(ctx context.Context) documentSenderFunc {
	if ctx == nil {
		return nil
	}
	sender, _ := ctx.Value(documentSenderContextKey{}).(documentSenderFunc)
	return sender
}

func normalizeNotifier(n Notifier) Notifier {
	switch v := n.(type) {
	case nil:
		return nil
	case *TelegramNotifier:
		if v == nil {
			return nil
		}
	case *DiscordNotifier:
		if v == nil {
			return nil
		}
	case *MultiNotifier:
		if v == nil || len(v.notifiers) == 0 {
			return nil
		}
	}
	return n
}

// MultiNotifier fans out notifications to multiple configured Notifier backends.
type MultiNotifier struct {
	notifiers []Notifier
}

// CombineNotifiers returns nil when no notifiers are active, the single
// notifier directly when only one is active, or a MultiNotifier for multiple.
func CombineNotifiers(notifiers ...Notifier) Notifier {
	active := make([]Notifier, 0, len(notifiers))
	for _, n := range notifiers {
		if norm := normalizeNotifier(n); norm != nil {
			active = append(active, norm)
		}
	}
	switch len(active) {
	case 0:
		return nil
	case 1:
		return active[0]
	default:
		return &MultiNotifier{notifiers: active}
	}
}

func (mn *MultiNotifier) dispatch(fn func(Notifier) error) error {
	var errs []error
	for _, n := range mn.notifiers {
		if err := fn(n); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (mn *MultiNotifier) SendMessage(ctx context.Context, text string) error {
	return mn.dispatch(func(n Notifier) error {
		return n.SendMessage(ctx, text)
	})
}

func (mn *MultiNotifier) SendCommandDocument(ctx context.Context, filename string, content []byte, caption string) error {
	return mn.dispatch(func(n Notifier) error {
		return n.SendCommandDocument(ctx, filename, content, caption)
	})
}

func (mn *MultiNotifier) NotifyPresenceSuccess(ctx context.Context, mkName, dosen, key, respMsg string) error {
	return mn.dispatch(func(n Notifier) error {
		return n.NotifyPresenceSuccess(ctx, mkName, dosen, key, respMsg)
	})
}

func (mn *MultiNotifier) NotifyServerError(ctx context.Context, err error) error {
	return mn.dispatch(func(n Notifier) error {
		return n.NotifyServerError(ctx, err)
	})
}

func (mn *MultiNotifier) NotifyServerRecovery(ctx context.Context) error {
	return mn.dispatch(func(n Notifier) error {
		return n.NotifyServerRecovery(ctx)
	})
}

func (mn *MultiNotifier) NotifyAuthFailure(ctx context.Context, err error) error {
	return mn.dispatch(func(n Notifier) error {
		return n.NotifyAuthFailure(ctx, err)
	})
}

func (mn *MultiNotifier) NotifyStartup(ctx context.Context, info StartupInfo) error {
	return mn.dispatch(func(n Notifier) error {
		return n.NotifyStartup(ctx, info)
	})
}

func formatPresenceSuccessHTML(mkName, dosen, key, respMsg string) string {
	waktuStr := NowWIB().Format("02-01-2006 15:04:05 WIB")
	return fmt.Sprintf(
		"🎉 <b>PRESENSI BERHASIL DICATAT!</b>\n\n"+
			"📚 <b>Mata Kuliah:</b> %s\n"+
			"👨‍🏫 <b>Dosen:</b> %s\n"+
			"🔑 <b>Key:</b> <code>%s</code>\n"+
			"🕒 <b>Waktu:</b> %s\n"+
			"💬 <b>Respon:</b> %s",
		html.EscapeString(mkName),
		html.EscapeString(dosen),
		html.EscapeString(key),
		waktuStr,
		html.EscapeString(respMsg),
	)
}

func formatServerErrorHTML(err error) string {
	waktuStr := NowWIB().Format("02-01-2006 15:04:05 WIB")
	return fmt.Sprintf(
		"⚠️ <b>GANGGUAN SERVER ETHOL</b>\n\n"+
			"🕒 <b>Waktu:</b> %s\n"+
			"❌ <b>Kendala:</b> %s\n\n"+
			"<i>Bot menunda pengecekan dan akan mencoba kembali secara otomatis.</i>",
		waktuStr,
		html.EscapeString(err.Error()),
	)
}

func formatServerRecoveryHTML() string {
	waktuStr := NowWIB().Format("02-01-2006 15:04:05 WIB")
	return fmt.Sprintf(
		"✅ <b>LAYANAN ETHOL PULIH</b>\n\n"+
			"🕒 <b>Waktu:</b> %s\n"+
			"ℹ️ Layanan ETHOL dan CAS SSO dapat diakses kembali secara normal.",
		waktuStr,
	)
}

func formatAuthFailureHTML(err error) string {
	waktuStr := NowWIB().Format("02-01-2006 15:04:05 WIB")
	return fmt.Sprintf(
		"🚨 <b>GAGAL AUTENTIKASI</b>\n\n"+
			"🕒 <b>Waktu:</b> %s\n"+
			"❌ <b>Kendala:</b> %s\n\n"+
			"<i>Sesi kedaluwarsa atau kredensial tidak valid. Silakan periksa kredensial di .env atau lakukan /relogin.</i>",
		waktuStr,
		html.EscapeString(err.Error()),
	)
}

func formatStartupHTML(info StartupInfo, setupTag string) string {
	waktuStr := NowWIB().Format("02-01-2006 15:04:05 WIB")

	userStr := "Tidak diketahui"
	if info.User != nil {
		userStr = fmt.Sprintf("%s (%s)", html.EscapeString(info.User.Nama), html.EscapeString(info.User.NipNrp))
	}

	verStr := info.Version
	if verStr == "" {
		verStr = "dev"
	}

	var sb strings.Builder
	sb.WriteString("🚀 <b>ETHOLD BOT AKTIF</b>\n\n")
	sb.WriteString(fmt.Sprintf("👤 <b>Pengguna:</b> %s\n", userStr))
	sb.WriteString(fmt.Sprintf("🏷️ <b>Versi:</b> <code>%s</code>\n", html.EscapeString(verStr)))
	sb.WriteString(fmt.Sprintf("🕒 <b>Waktu Mulai:</b> %s\n", waktuStr))

	if info.AutoPresence {
		sb.WriteString(fmt.Sprintf("⚙️ <b>Mode:</b> Auto-Presence (%d workers) %s\n", info.WorkerCount, setupTag))
		if info.ScanInterval > 0 {
			scanMode := "Background Sweep"
			if info.InScanWindow {
				scanMode = "Active Session"
			}
			sb.WriteString(fmt.Sprintf("⚡ <b>Interval Scan:</b> %v (%s)\n", info.ScanInterval, scanMode))
		}
		sb.WriteString(fmt.Sprintf("💾 <b>Presensi Tersimpan:</b> %d entri (%d hari ini)\n", info.TotalRecords, info.TodayRecords))
	} else {
		sb.WriteString(fmt.Sprintf("⚙️ <b>Mode:</b> Akademik Saja (Presensi Manual) %s\n", setupTag))
	}

	sb.WriteString("\n<i>Bot siap menerima perintah dan memantau aktivitas ETHOL.</i>")
	return sb.String()
}

func formatDiscordPresenceActiveHTML(mkName, dosen string) string {
	waktuStr := NowWIB().Format("02-01-2006 15:04:05 WIB")
	return fmt.Sprintf(
		"📢 @everyone <b>PRESENSI SEDANG AKTIF!</b>\n\n"+
			"📚 <b>Mata Kuliah:</b> %s\n"+
			"👨‍🏫 <b>Dosen:</b> %s\n"+
			"🕒 <b>Waktu:</b> %s\n\n"+
			"<i>Silakan cek ETHOL dan lakukan presensi sebelum sesi ditutup.</i>",
		html.EscapeString(mkName),
		html.EscapeString(dosen),
		waktuStr,
	)
}

func formatDiscordStartupHTML(info StartupInfo) string {
	waktuStr := NowWIB().Format("02-01-2006 15:04:05 WIB")
	verStr := info.Version
	if verStr == "" {
		verStr = "dev"
	}
	return fmt.Sprintf(
		"🚀 <b>ETHOL BOT AKTIF</b>\n\n"+
			"🏷️ <b>Versi:</b> <code>%s</code>\n"+
			"🕒 <b>Waktu Mulai:</b> %s\n"+
			"⚙️ <b>Mode:</b> Pantau Jadwal &amp; Info Akademik [Discord Bot]\n\n"+
			"<i>Bot siap menerima perintah dan memantau aktivitas ETHOL.</i>",
		html.EscapeString(verStr),
		waktuStr,
	)
}
