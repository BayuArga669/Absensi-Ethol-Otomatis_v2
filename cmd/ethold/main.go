package main

import (
	"context"
	"flag"
	"fmt"
	"html"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"runtime/debug"
	"strings"
	"syscall"
	"time"

	"github.com/repinger/ethold/internal/ethol"
)

var version = ""

func formatVersion(tag string, isExact bool, shortSHA string) string {
	if isExact && tag != "" {
		return tag
	}
	if tag != "" {
		if shortSHA != "" {
			return tag + "-dev-" + shortSHA
		}
		return tag + "-dev"
	}
	if shortSHA != "" {
		return "dev-" + shortSHA
	}
	return "dev"
}

func detectGitInfo() (tag string, isExact bool, shortSHA string) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	if out, err := exec.CommandContext(ctx, "git", "describe", "--tags", "--exact-match").Output(); err == nil {
		t := strings.TrimSpace(string(out))
		if t != "" {
			return t, true, ""
		}
	}
	if out, err := exec.CommandContext(ctx, "git", "describe", "--tags", "--abbrev=0").Output(); err == nil {
		tag = strings.TrimSpace(string(out))
	}
	if out, err := exec.CommandContext(ctx, "git", "rev-parse", "--short", "HEAD").Output(); err == nil {
		shortSHA = strings.TrimSpace(string(out))
	}
	return tag, false, shortSHA
}

func detectBuildInfo() (tag string, shortSHA string) {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "", ""
	}
	if info.Main.Version != "" && info.Main.Version != "(devel)" && !strings.Contains(info.Main.Version, "-") {
		tag = info.Main.Version
	}
	for _, s := range info.Settings {
		if s.Key == "vcs.revision" && len(s.Value) >= 7 {
			shortSHA = s.Value[:7]
			break
		}
	}
	return tag, shortSHA
}

func getVersion() string {
	if version != "" {
		return version
	}
	tag, isExact, sha := detectGitInfo()
	if tag != "" || sha != "" {
		return formatVersion(tag, isExact, sha)
	}
	if t, sha := detectBuildInfo(); t != "" || sha != "" {
		return formatVersion(t, t != "", sha)
	}
	return "dev"
}

func main() {
	if err := run(); err != nil {
		os.Exit(1)
	}
}

func run() error {
	configPath := flag.String("config", ".env", "Path to .env config file")
	statePath := flag.String("state", "attended_keys.json", "Path to state file")
	once := flag.Bool("once", false, "Run single scan pass and exit")
	concurrency := flag.Int("concurrency", 4, "Concurrent workers for course checking")
	verbose := flag.Bool("verbose", false, "Enable debug logging")
	showVersion := flag.Bool("version", false, "Print program version and exit")
	username := flag.String("username", "", "ETHOL CAS username or NRP")
	password := flag.String("password", "", "ETHOL CAS password")
	telegramToken := flag.String("telegram-token", "", "Telegram bot token")
	telegramChatID := flag.String("telegram-chat-id", "", "Telegram chat ID")
	telegramCommandThreadID := flag.Int64("telegram-command-thread-id", 0, "Telegram command topic thread ID (forum supergroups)")
	telegramNotifThreadID := flag.Int64("telegram-notif-thread-id", 0, "Telegram notification topic thread ID (forum supergroups)")
	discordToken := flag.String("discord-token", "", "Discord bot token")
	discordChannelID := flag.String("discord-channel-id", "", "Discord channel ID")
	discordPrefix := flag.String("discord-prefix", "", "Discord command prefix (default: !)")
	whatsappEnabled := flag.Bool("whatsapp", false, "Enable WhatsApp bot notifications and commands")
	whatsappChatJID := flag.String("whatsapp-chat-jid", "", "WhatsApp target JID or phone number (or \"self\")")
	whatsappPhone := flag.String("whatsapp-phone", "", "WhatsApp phone number for 8-digit pairing code login")
	whatsappPrefix := flag.String("whatsapp-prefix", "", "WhatsApp command prefix (default: !)")
	whatsappDBPath := flag.String("whatsapp-db", "", "Path to WhatsApp SQLite session database")
	flag.Parse()

	if *showVersion {
		fmt.Printf("Version %s\n", getVersion())
		return nil
	}

	logLevel := ethol.DefaultLogLevel(*verbose)
	slog.SetDefault(slog.New(ethol.NewPrettyHandler(os.Stdout, &ethol.PrettyHandlerOptions{Level: logLevel})))
	slog.Info("Starting ethold", "version", getVersion())

	cfg, err := ethol.LoadConfig(*configPath, ethol.Config{
		Username:                *username,
		Password:                *password,
		TelegramToken:           *telegramToken,
		TelegramChatID:          *telegramChatID,
		TelegramCommandThreadID: *telegramCommandThreadID,
		TelegramNotifThreadID:   *telegramNotifThreadID,
		DiscordToken:            *discordToken,
		DiscordChannelID:        *discordChannelID,
		DiscordPrefix:           *discordPrefix,
		WhatsAppEnabled:         *whatsappEnabled,
		WhatsAppChatJID:         *whatsappChatJID,
		WhatsAppPhone:           *whatsappPhone,
		WhatsAppPrefix:          *whatsappPrefix,
		WhatsAppDBPath:          *whatsappDBPath,
	})
	if err != nil {
		slog.Error("Failed to load configuration", "path", *configPath, "error", err)
		return err
	}

	client, err := ethol.NewHTTPClient()
	if err != nil {
		slog.Error("Failed to create HTTP client", "error", err)
		return err
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	baseURL := "https://ethol.pens.ac.id"
	auth := ethol.NewAuthManager(client, baseURL, cfg.Username, cfg.Password)
	courses := ethol.NewCourseManager(client, baseURL, 10*time.Minute)
	academic := ethol.NewAcademicManager(client, baseURL, 10*time.Minute)

	var (
		notifiers  []ethol.Notifier
		tgNotifier *ethol.TelegramNotifier
		dcNotifier *ethol.DiscordNotifier
		waNotifier *ethol.WhatsAppNotifier
	)
	if cfg.TelegramToken != "" && cfg.TelegramChatID != "" {
		tgNotifier = ethol.NewTelegramNotifier(client, "", cfg.TelegramToken, cfg.TelegramChatID)
		tgNotifier.SetThreadIDs(cfg.TelegramCommandThreadID, cfg.TelegramNotifThreadID)
		tgNotifier.SetAllowedUsers(cfg.TelegramAllowedUserIDs)
		tgNotifier.SetUpdateOffsetPath(*statePath + ".telegram-offset")
		notifiers = append(notifiers, tgNotifier)
	}
	if cfg.DiscordToken != "" && cfg.DiscordChannelID != "" {
		dcNotifier = ethol.NewDiscordNotifier(client, "", "", cfg.DiscordToken, cfg.DiscordChannelID, cfg.DiscordPrefix)
		dcNotifier.SetAllowedUsers(cfg.DiscordAllowedUserIDs)
		notifiers = append(notifiers, dcNotifier)
	}
	if cfg.WhatsAppEnabled {
		waDBPath := cfg.WhatsAppDBPath
		if waDBPath == "" {
			waDBPath = *statePath + ".whatsapp.db"
		}
		waNotifier, err = ethol.NewWhatsAppNotifier(ctx, ethol.WhatsAppConfig{
			DBPath:        waDBPath,
			TargetJID:     cfg.WhatsAppChatJID,
			Phone:         cfg.WhatsAppPhone,
			Prefix:        cfg.WhatsAppPrefix,
			PrivacyMode:   cfg.WhatsAppPrivacyMode,
			AllowAllChats: cfg.WhatsAppAllowAllChats,
		})
		if err != nil {
			slog.Error("Failed to initialize WhatsApp notifier", "error", err)
			return err
		}
		waNotifier.SetAllowedUsers(cfg.WhatsAppAllowedUsers)
		defer func() { _ = waNotifier.Close() }()
		notifiers = append(notifiers, waNotifier)
	}
	notifier := ethol.CombineNotifiers(notifiers...)

	var (
		state    *ethol.StateManager
		presence *ethol.PresenceEngine
	)
	if cfg.AutoPresence {
		state, err = ethol.NewExclusiveStateManager(*statePath)
		if err != nil {
			slog.Error("Failed to initialize state manager", "path", *statePath, "error", err)
			return err
		}
		presence = ethol.NewPresenceEngine(client, baseURL)
		defer func() { _ = state.Close() }()
	} else {
		slog.Info("Auto-presence disabled, running in academic-only mode")
	}

	// Reuse the persisted CAS session when possible, otherwise log in fresh.
	sessionPath := *statePath + ".session"
	sessionURLs := []string{baseURL, baseURL + "/api"}
	if err := ethol.LoadCookies(client.Jar, sessionPath, sessionURLs); err != nil {
		slog.Debug("No persisted session restored", "error", err)
	}
	if _, err := auth.RestoreSession(ctx); err != nil {
		slog.Info("Persisted session unusable, performing CAS SSO login")
		if _, err := auth.Login(ctx); err != nil {
			slog.Error("Initial CAS SSO login failed", "error", err)
			return err
		}
	}
	if err := ethol.SaveCookies(client.Jar, sessionPath, sessionURLs); err != nil {
		slog.Warn("Failed to persist session cookies", "error", err)
	}

	scanner := ethol.NewScanner(auth, courses, presence, academic, state, notifier, *concurrency)
	if err := ethol.StartHealthServer(ctx, cfg.HealthAddr, scanner); err != nil {
		return err
	}

	if tgNotifier != nil {
		if cfg.AutoPresence {
			tgNotifier.SetInlineKeyboard([][]ethol.InlineButton{
				{{Text: "📅 Jadwal", Data: "/jadwal"}, {Text: "📝 Tugas", Data: "/tugas"}},
				{{Text: "👥 Presensi Kelas", Data: "/presensi_kelas"}, {Text: "📊 Rekap", Data: "/rekap"}},
				{{Text: "⚡ Scan Presensi", Data: "/check"}, {Text: "📌 Hari Ini", Data: "/today"}},
				{{Text: "ℹ️ Status", Data: "/status"}, {Text: "❓ Bantuan", Data: "/help"}},
			})
		} else {
			tgNotifier.SetInlineKeyboard([][]ethol.InlineButton{
				{{Text: "📅 Jadwal", Data: "/jadwal"}, {Text: "📝 Tugas", Data: "/tugas"}},
				{{Text: "👥 Presensi Kelas", Data: "/presensi_kelas"}, {Text: "📊 Rekap", Data: "/rekap"}},
				{{Text: "📚 Materi", Data: "/materi"}, {Text: "📢 Pengumuman", Data: "/pengumuman"}},
				{{Text: "ℹ️ Status", Data: "/status"}, {Text: "❓ Bantuan", Data: "/help"}},
			})
		}
		go tgNotifier.StartCommandPoller(ctx, scanner.HandleTelegramCommand)
	}
	if dcNotifier != nil {
		go dcNotifier.StartGateway(ctx, scanner.HandleTelegramCommand)
	}
	if waNotifier != nil {
		go waNotifier.Start(ctx, scanner.HandleTelegramCommand)
	}
	if notifier != nil {
		go academic.StartNotificationPoller(ctx, 30*time.Second, auth.EnsureSession, nil, func(ket string) {
			_ = notifier.SendMessage(ctx, fmt.Sprintf("📝 <b>NOTIFIKASI TUGAS BARU:</b>\n%s", html.EscapeString(ket)))
		}, func(kode, ket string) {
			title := "NOTIFIKASI ETHOL"
			if k := strings.TrimSpace(kode); k != "" {
				title = fmt.Sprintf("NOTIFIKASI %s", html.EscapeString(k))
			}
			_ = notifier.SendMessage(ctx, fmt.Sprintf("🔔 <b>%s:</b>\n%s", title, html.EscapeString(ket)))
		})
		reminders := ethol.NewReminderEngine(auth, courses, academic, notifier)
		go reminders.Run(ctx, 5*time.Minute)
	}

	if *once {
		if !cfg.AutoPresence {
			slog.Info("Auto-presence is disabled, nothing to scan")
			return nil
		}
		slog.Info("Running in single-pass scan mode")
		attended, err := scanner.ScanOnce(ctx)
		if err != nil {
			slog.Error("Scan failed", "error", err)
			return err
		}
		slog.Info("Scan completed", "attended", attended)
		return nil
	}

	if notifier != nil {
		go func() {
			if err := scanner.NotifyStartup(ctx, getVersion()); err != nil {
				slog.Warn("Failed to send startup notification", "error", err)
			}
		}()
	}

	if !cfg.AutoPresence {
		slog.Info("Academic daemon running (auto-presence disabled)")
		<-ctx.Done()
		slog.Info("Daemon stopped")
		return nil
	}

	slog.Info("Starting auto-presence daemon", "concurrency", *concurrency)
	if err := scanner.Run(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "Daemon stopped with error: %v\n", err)
		return err
	}
	return nil
}
