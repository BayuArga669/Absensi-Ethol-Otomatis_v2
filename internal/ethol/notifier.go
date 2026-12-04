package ethol

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"html"
	"strings"

	xnethtml "golang.org/x/net/html"
)

// Notifier dispatches alerts, lifecycle notifications, and exported documents
// to a configured messaging platform (Telegram, Discord, WhatsApp, or multiple).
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

type privacyModeContextKey struct{}

func withPrivacyMode(ctx context.Context) context.Context {
	return context.WithValue(ctx, privacyModeContextKey{}, true)
}

func isPrivacyMode(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(privacyModeContextKey{}).(bool)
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
	case *WhatsAppNotifier:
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

func formatPrivacyPresenceActiveHTML(mentionToken, mkName, dosen string) string {
	waktuStr := NowWIB().Format("02-01-2006 15:04:05 WIB")
	mention := ""
	if trimmed := strings.TrimSpace(mentionToken); trimmed != "" {
		mention = trimmed + " "
	}
	return fmt.Sprintf(
		"📢 %s<b>PRESENSI SEDANG AKTIF!</b>\n\n"+
			"📚 <b>Mata Kuliah:</b> %s\n"+
			"👨‍🏫 <b>Dosen:</b> %s\n"+
			"🕒 <b>Waktu:</b> %s\n\n"+
			"<i>Silakan cek ETHOL dan lakukan presensi sebelum sesi ditutup.</i>",
		mention,
		html.EscapeString(mkName),
		html.EscapeString(dosen),
		waktuStr,
	)
}

func formatPrivacyStartupHTML(info StartupInfo, botLabel string) string {
	waktuStr := NowWIB().Format("02-01-2006 15:04:05 WIB")
	verStr := info.Version
	if verStr == "" {
		verStr = "dev"
	}
	return fmt.Sprintf(
		"🚀 <b>ETHOL BOT AKTIF</b>\n\n"+
			"🏷️ <b>Versi:</b> <code>%s</code>\n"+
			"🕒 <b>Waktu Mulai:</b> %s\n"+
			"⚙️ <b>Mode:</b> Pantau Jadwal &amp; Info Akademik [%s]\n\n"+
			"<i>Bot siap menerima perintah dan memantau aktivitas ETHOL.</i>",
		html.EscapeString(verStr),
		waktuStr,
		html.EscapeString(botLabel),
	)
}

func parsePrefixedCommand(text, prefix string, mentioned bool) string {
	if mentioned && text == "" {
		return "/help"
	}

	if prefix != "" && strings.HasPrefix(text, prefix) {
		rest := strings.TrimSpace(text[len(prefix):])
		if rest == "" {
			if mentioned {
				return "/unknown"
			}
			return ""
		}
		fields := strings.Fields(rest)
		word := strings.ToLower(fields[0])
		if alias, ok := commandTextAliases[word]; ok {
			return alias
		}
		return "/" + word
	}

	if strings.HasPrefix(text, "/") {
		fields := strings.Fields(text)
		if len(fields) == 0 {
			return ""
		}
		word := strings.ToLower(fields[0])
		if idx := strings.IndexByte(word, '@'); idx != -1 {
			word = word[:idx]
		}
		if alias, ok := commandTextAliases[strings.TrimPrefix(word, "/")]; ok {
			return alias
		}
		return word
	}

	if alias, ok := commandTextAliases[strings.ToLower(text)]; ok {
		return alias
	}
	if mentioned {
		return "/unknown"
	}
	return ""
}

func rewriteCommandPrefix(text, prefix string) string {
	if prefix == "" || prefix == "/" {
		return text
	}
	replacer := strings.NewReplacer(
		"\n• /", "\n• "+prefix,
		"Ketik /", "Ketik "+prefix,
		"Gunakan /", "Gunakan "+prefix,
		"lakukan /relogin", "lakukan "+prefix+"relogin",
	)
	return replacer.Replace(text)
}

func formatChatLink(label, href string, markdownLinks bool) string {
	switch {
	case href == "":
		return label
	case label == "" || label == href:
		return href
	case markdownLinks:
		return "[" + label + "](" + href + ")"
	default:
		return label + " (" + href + ")"
	}
}

// htmlToChatMarkdown converts ETHOL's Telegram-flavored HTML subset into chat
// markdown using platform-specific bold/italic delimiters and link styling.
func htmlToChatMarkdown(raw, boldDelim, italicDelim string, markdownLinks bool) string {
	if raw == "" || !strings.ContainsAny(raw, "<&") {
		return raw
	}

	z := xnethtml.NewTokenizer(strings.NewReader(raw))
	var (
		out             bytes.Buffer
		linkBuf         strings.Builder
		inLink          bool
		linkHref        string
		inBlockquote    int
		needQuotePrefix bool
	)
	out.Grow(len(raw))

	writeText := func(s string) {
		if s == "" {
			return
		}
		if inBlockquote == 0 {
			out.WriteString(s)
			return
		}
		for i := 0; i < len(s); i++ {
			if needQuotePrefix && s[i] != '\n' {
				out.WriteString("> ")
				needQuotePrefix = false
			}
			out.WriteByte(s[i])
			if s[i] == '\n' {
				needQuotePrefix = true
			}
		}
	}

	trimLineIndent := func() {
		buf := out.Bytes()
		n := len(buf)
		for n > 0 && (buf[n-1] == ' ' || buf[n-1] == '\t') {
			n--
		}
		out.Truncate(n)
	}

	for {
		tt := z.Next()
		switch tt {
		case xnethtml.ErrorToken:
			if inLink {
				writeText(formatChatLink(strings.TrimSpace(linkBuf.String()), linkHref, markdownLinks))
			}
			return out.String()

		case xnethtml.TextToken:
			txt := string(z.Text())
			if inLink {
				linkBuf.WriteString(txt)
			} else {
				writeText(txt)
			}

		case xnethtml.StartTagToken, xnethtml.SelfClosingTagToken:
			tagBytes, hasAttr := z.TagName()
			switch string(tagBytes) {
			case "b", "strong":
				if !inLink {
					writeText(boldDelim)
				}
			case "i", "em":
				if !inLink {
					writeText(italicDelim)
				}
			case "code":
				if !inLink {
					writeText("`")
				}
			case "pre":
				if !inLink {
					writeText("```\n")
				}
			case "br":
				if inLink {
					linkBuf.WriteByte('\n')
				} else {
					writeText("\n")
				}
			case "blockquote":
				if !inLink {
					trimLineIndent()
					inBlockquote++
					needQuotePrefix = true
				}
			case "a":
				href := ""
				for hasAttr {
					k, v, more := z.TagAttr()
					if string(k) == "href" {
						href = string(v)
					}
					hasAttr = more
				}
				inLink = true
				linkHref = href
				linkBuf.Reset()
			}

		case xnethtml.EndTagToken:
			tagBytes, _ := z.TagName()
			switch string(tagBytes) {
			case "b", "strong":
				if !inLink {
					writeText(boldDelim)
				}
			case "i", "em":
				if !inLink {
					writeText(italicDelim)
				}
			case "code":
				if !inLink {
					writeText("`")
				}
			case "pre":
				if !inLink {
					writeText("\n```")
				}
			case "blockquote":
				if !inLink && inBlockquote > 0 {
					inBlockquote--
					needQuotePrefix = false
				}
			case "a":
				if inLink {
					label := strings.TrimSpace(linkBuf.String())
					inLink = false
					writeText(formatChatLink(label, linkHref, markdownLinks))
					linkHref = ""
					linkBuf.Reset()
				}
			}
		}
	}
}
