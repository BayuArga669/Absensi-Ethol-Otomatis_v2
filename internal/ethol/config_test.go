package ethol

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadEnvConfig(t *testing.T) {
	dir := t.TempDir()
	envPath := filepath.Join(dir, ".env")

	content := `
# Comment line
ETHOL_EMAIL=user@student.pens.ac.id
ETHOL_PASSWORD="secret_password"
TELEGRAM_TOKEN='123456:ABC-DEF'
export TELEGRAM_CHAT_ID=987654321
TELEGRAM_COMMAND_THREAD_ID=101
TELEGRAM_NOTIF_THREAD_ID=202
`
	if err := os.WriteFile(envPath, []byte(content), 0600); err != nil {
		t.Fatalf("write temp env: %v", err)
	}

	cfg, err := LoadConfig(envPath)
	if err != nil {
		t.Fatalf("LoadConfig returned unexpected error: %v", err)
	}

	if cfg.Username != "user@student.pens.ac.id" {
		t.Errorf("expected username 'user@student.pens.ac.id', got '%s'", cfg.Username)
	}
	if cfg.Password != "secret_password" {
		t.Errorf("expected password 'secret_password', got '%s'", cfg.Password)
	}
	if cfg.TelegramToken != "123456:ABC-DEF" {
		t.Errorf("expected telegram_token '123456:ABC-DEF', got '%s'", cfg.TelegramToken)
	}
	if cfg.TelegramChatID != "987654321" {
		t.Errorf("expected telegram_chat_id '987654321', got '%s'", cfg.TelegramChatID)
	}
	if cfg.TelegramCommandThreadID != 101 {
		t.Errorf("expected telegram_command_thread_id 101, got %d", cfg.TelegramCommandThreadID)
	}
	if cfg.TelegramNotifThreadID != 202 {
		t.Errorf("expected telegram_notif_thread_id 202, got %d", cfg.TelegramNotifThreadID)
	}
}

func TestLoadEnvConfigValidation(t *testing.T) {
	dir := t.TempDir()
	envPath := filepath.Join(dir, ".env")

	if err := os.WriteFile(envPath, []byte("TELEGRAM_TOKEN=123\n"), 0600); err != nil {
		t.Fatalf("write temp env: %v", err)
	}

	_, err := LoadConfig(envPath)
	if err == nil {
		t.Fatal("expected error for missing credentials, got nil")
	}
}

func TestLoadConfigFromEnv(t *testing.T) {
	t.Setenv("ETHOL_EMAIL", "env_user@student.pens.ac.id")
	t.Setenv("ETHOL_PASSWORD", "env_secret")
	t.Setenv("TELEGRAM_TOKEN", "env_token")
	t.Setenv("TELEGRAM_CHAT_ID", "112233")

	// Missing .env file should not fail if env vars provide required credentials
	cfg, err := LoadConfig("nonexistent.env")
	if err != nil {
		t.Fatalf("unexpected error when loading from env: %v", err)
	}

	if cfg.Username != "env_user@student.pens.ac.id" {
		t.Errorf("expected username 'env_user@student.pens.ac.id', got '%s'", cfg.Username)
	}
	if cfg.Password != "env_secret" {
		t.Errorf("expected password 'env_secret', got '%s'", cfg.Password)
	}
	if cfg.TelegramToken != "env_token" {
		t.Errorf("expected token 'env_token', got '%s'", cfg.TelegramToken)
	}
	if cfg.TelegramChatID != "112233" {
		t.Errorf("expected chat id '112233', got '%s'", cfg.TelegramChatID)
	}
}

func TestLoadConfigPrecedence(t *testing.T) {
	dir := t.TempDir()
	envPath := filepath.Join(dir, ".env")
	content := `
ETHOL_EMAIL=file_user
ETHOL_PASSWORD=file_pass
TELEGRAM_TOKEN=file_token
TELEGRAM_CHAT_ID=998877
`
	if err := os.WriteFile(envPath, []byte(content), 0600); err != nil {
		t.Fatalf("write temp env: %v", err)
	}

	// Env overrides file
	t.Setenv("ETHOL_PASSWORD", "env_pass")
	t.Setenv("TELEGRAM_TOKEN", "env_token")
	t.Setenv("TELEGRAM_NOTIF_THREAD_ID", "333")

	// Flag override overrides env and file
	flagOverride := Config{
		Username:                "flag_user",
		TelegramCommandThreadID: 444,
	}

	cfg, err := LoadConfig(envPath, flagOverride)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if cfg.Username != "flag_user" {
		t.Errorf("expected username 'flag_user' (flag override), got '%s'", cfg.Username)
	}
	if cfg.Password != "env_pass" {
		t.Errorf("expected password 'env_pass' (env override), got '%s'", cfg.Password)
	}
	if cfg.TelegramToken != "env_token" {
		t.Errorf("expected token 'env_token' (env override), got '%s'", cfg.TelegramToken)
	}
	if cfg.TelegramChatID != "998877" {
		t.Errorf("expected chat id '998877' (file fallback), got '%s'", cfg.TelegramChatID)
	}
	if cfg.TelegramCommandThreadID != 444 {
		t.Errorf("expected command thread 444, got %d", cfg.TelegramCommandThreadID)
	}
	if cfg.TelegramNotifThreadID != 333 {
		t.Errorf("expected notif thread 333, got %d", cfg.TelegramNotifThreadID)
	}
}

func TestLoadConfigAutoPresence(t *testing.T) {
	cases := []struct {
		envVal   string
		expected bool
	}{
		{"", false},
		{"false", false},
		{"0", false},
		{"no", false},
		{"true", true},
		{"TRUE", true},
		{"1", true},
		{"yes", true},
		{"YES", true},
	}

	for _, tc := range cases {
		t.Run(tc.envVal, func(t *testing.T) {
			t.Setenv("ETHOL_EMAIL", "dummy_user")
			t.Setenv("ETHOL_PASSWORD", "dummy_pass")
			t.Setenv("ETHOL_AUTO_PRESENCE", tc.envVal)

			cfg, err := LoadConfig("")
			if err != nil {
				t.Fatalf("LoadConfig unexpected error: %v", err)
			}
			if cfg.AutoPresence != tc.expected {
				t.Errorf("ETHOL_AUTO_PRESENCE=%q: expected %v, got %v", tc.envVal, tc.expected, cfg.AutoPresence)
			}
		})
	}
}

func TestLoadConfigRejectsInvalidThreadID(t *testing.T) {
	t.Setenv("ETHOL_EMAIL", "user")
	t.Setenv("ETHOL_PASSWORD", "pass")
	t.Setenv("TELEGRAM_COMMAND_THREAD_ID", "not-a-number")
	if _, err := LoadConfig(""); err == nil {
		t.Fatal("expected invalid thread ID error")
	}
}

func TestLoadConfigUserIDs(t *testing.T) {
	t.Setenv("ETHOL_EMAIL", "user")
	t.Setenv("ETHOL_PASSWORD", "pass")
	t.Setenv("TELEGRAM_ALLOWED_USER_IDS", "10,20")
	cfg, err := LoadConfig("")
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.TelegramAllowedUserIDs) != 2 || cfg.TelegramAllowedUserIDs[1] != 20 {
		t.Fatalf("unexpected allowed users: %v", cfg.TelegramAllowedUserIDs)
	}
}

func TestLoadConfigRejectsPartialTelegramConfig(t *testing.T) {
	t.Setenv("ETHOL_EMAIL", "user")
	t.Setenv("ETHOL_PASSWORD", "pass")
	t.Setenv("TELEGRAM_TOKEN", "token")
	if _, err := LoadConfig(""); err == nil {
		t.Fatal("expected partial Telegram config error")
	}
}

func TestLoadConfigRejectsGroupWithoutUsers(t *testing.T) {
	t.Setenv("ETHOL_EMAIL", "user")
	t.Setenv("ETHOL_PASSWORD", "pass")
	t.Setenv("TELEGRAM_TOKEN", "token")
	t.Setenv("TELEGRAM_CHAT_ID", "-100123")
	if _, err := LoadConfig(""); err == nil {
		t.Fatal("expected group allowlist error")
	}
}

func TestLoadConfigRejectsInvalidHealthAddress(t *testing.T) {
	t.Setenv("ETHOL_EMAIL", "user")
	t.Setenv("ETHOL_PASSWORD", "pass")
	t.Setenv("ETHOL_HEALTH_ADDR", "localhost")
	if _, err := LoadConfig(""); err == nil {
		t.Fatal("expected health address error")
	}
}

func TestLoadConfigRejectsInvalidTelegramChatID(t *testing.T) {
	t.Setenv("ETHOL_EMAIL", "user")
	t.Setenv("ETHOL_PASSWORD", "pass")
	t.Setenv("TELEGRAM_TOKEN", "token")
	t.Setenv("TELEGRAM_CHAT_ID", "chat")
	if _, err := LoadConfig(""); err == nil {
		t.Fatal("expected chat ID validation error")
	}
}

func TestLoadConfigDiscord(t *testing.T) {
	t.Setenv("ETHOL_EMAIL", "user")
	t.Setenv("ETHOL_PASSWORD", "pass")
	t.Setenv("DISCORD_TOKEN", "dc-token")
	t.Setenv("DISCORD_CHANNEL_ID", "123456789012345678")
	t.Setenv("DISCORD_ALLOWED_USER_IDS", "111222333, 444555666")
	t.Setenv("DISCORD_PREFIX", ".")

	cfg, err := LoadConfig("")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.DiscordToken != "dc-token" || cfg.DiscordChannelID != "123456789012345678" || cfg.DiscordPrefix != "." {
		t.Fatalf("unexpected discord config: %+v", cfg)
	}
	if len(cfg.DiscordAllowedUserIDs) != 2 || cfg.DiscordAllowedUserIDs[1] != "444555666" {
		t.Fatalf("unexpected discord allowed users: %v", cfg.DiscordAllowedUserIDs)
	}
}

func TestLoadConfigDiscordValidation(t *testing.T) {
	t.Run("partial token", func(t *testing.T) {
		t.Setenv("ETHOL_EMAIL", "user")
		t.Setenv("ETHOL_PASSWORD", "pass")
		t.Setenv("DISCORD_TOKEN", "dc-token")
		if _, err := LoadConfig(""); err == nil {
			t.Fatal("expected partial Discord config error")
		}
	})
	t.Run("invalid channel id", func(t *testing.T) {
		t.Setenv("ETHOL_EMAIL", "user")
		t.Setenv("ETHOL_PASSWORD", "pass")
		t.Setenv("DISCORD_TOKEN", "dc-token")
		t.Setenv("DISCORD_CHANNEL_ID", "general")
		if _, err := LoadConfig(""); err == nil {
			t.Fatal("expected invalid Discord channel ID error")
		}
	})
	t.Run("invalid allowed user id", func(t *testing.T) {
		t.Setenv("ETHOL_EMAIL", "user")
		t.Setenv("ETHOL_PASSWORD", "pass")
		t.Setenv("DISCORD_TOKEN", "dc-token")
		t.Setenv("DISCORD_CHANNEL_ID", "123456")
		t.Setenv("DISCORD_ALLOWED_USER_IDS", "123,bad-id")
		if _, err := LoadConfig(""); err == nil {
			t.Fatal("expected invalid Discord user ID error")
		}
	})
	t.Run("default prefix", func(t *testing.T) {
		t.Setenv("ETHOL_EMAIL", "user")
		t.Setenv("ETHOL_PASSWORD", "pass")
		cfg, err := LoadConfig("")
		if err != nil {
			t.Fatal(err)
		}
		if cfg.DiscordPrefix != "!" {
			t.Fatalf("expected default DiscordPrefix '!', got %q", cfg.DiscordPrefix)
		}
	})
}

func TestParseEnvValue(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"plain", "value", "value"},
		{"double quoted", `"a b"`, "a b"},
		{"single quoted", `'a b'`, "a b"},
		{"inline comment", "value # comment", "value"},
		{"inline tab comment", "value\t# comment", "value"},
		{"hash without space", "va#lue", "va#lue"},
		{"escaped quote", `"a\"b"`, `a"b`},
		{"quoted keeps hash", `"a # b"`, "a # b"},
		{"empty", "", ""},
		{"unterminated quote", `"abc`, "abc"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := parseEnvValue(tt.in); got != tt.want {
				t.Errorf("parseEnvValue(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestParseEnvInlineComment(t *testing.T) {
	env := parseEnv([]byte("KEY=value # note\nQUOTED=\"a # b\"\n"))
	if env["KEY"] != "value" {
		t.Errorf("KEY = %q, want value", env["KEY"])
	}
	if env["QUOTED"] != "a # b" {
		t.Errorf("QUOTED = %q, want 'a # b'", env["QUOTED"])
	}
}

func TestLoadConfigWhatsApp(t *testing.T) {
	t.Run("defaults disabled with safe privacy", func(t *testing.T) {
		t.Setenv("ETHOL_EMAIL", "u@student.pens.ac.id")
		t.Setenv("ETHOL_PASSWORD", "pass")
		cfg, err := LoadConfig("missing.env")
		if err != nil {
			t.Fatalf("LoadConfig error: %v", err)
		}
		if cfg.WhatsAppEnabled {
			t.Fatal("expected WhatsAppEnabled=false by default")
		}
		if !cfg.WhatsAppPrivacyMode {
			t.Fatal("expected WhatsAppPrivacyMode=true by default")
		}
		if !cfg.WhatsAppAllowAllChats {
			t.Fatal("expected WhatsAppAllowAllChats=true by default when privacy mode is enabled")
		}
		if cfg.WhatsAppPrefix != "!" {
			t.Fatalf("WhatsAppPrefix = %q, want !", cfg.WhatsAppPrefix)
		}
	})

	t.Run("self default and phone normalization", func(t *testing.T) {
		t.Setenv("ETHOL_EMAIL", "u@student.pens.ac.id")
		t.Setenv("ETHOL_PASSWORD", "pass")
		t.Setenv("WHATSAPP_ENABLED", "true")
		t.Setenv("WHATSAPP_PHONE", "+62 812-3456-7890")
		t.Setenv("WHATSAPP_ALLOWED_USERS", "08123456789, 12345@lid")
		cfg, err := LoadConfig("missing.env")
		if err != nil {
			t.Fatalf("LoadConfig error: %v", err)
		}
		if !cfg.WhatsAppEnabled || cfg.WhatsAppChatJID != "self" {
			t.Fatalf("unexpected WhatsApp config: enabled=%v target=%q", cfg.WhatsAppEnabled, cfg.WhatsAppChatJID)
		}
		if cfg.WhatsAppPhone != "6281234567890" {
			t.Fatalf("WhatsAppPhone = %q, want 6281234567890", cfg.WhatsAppPhone)
		}
		if len(cfg.WhatsAppAllowedUsers) != 2 || cfg.WhatsAppAllowedUsers[0] != "628123456789@s.whatsapp.net" || cfg.WhatsAppAllowedUsers[1] != "12345@lid" {
			t.Fatalf("unexpected WhatsAppAllowedUsers: %v", cfg.WhatsAppAllowedUsers)
		}
	})

	t.Run("group requires allowlist when privacy disabled", func(t *testing.T) {
		t.Setenv("ETHOL_EMAIL", "u@student.pens.ac.id")
		t.Setenv("ETHOL_PASSWORD", "pass")
		t.Setenv("WHATSAPP_CHAT_JID", "120363012345678901@g.us")
		t.Setenv("WHATSAPP_PRIVACY_MODE", "false")
		if _, err := LoadConfig("missing.env"); err == nil {
			t.Fatal("expected error when privacy mode disabled in group without WHATSAPP_ALLOWED_USERS")
		}

		t.Setenv("WHATSAPP_ALLOWED_USERS", "08123456789")
		cfg, err := LoadConfig("missing.env")
		if err != nil {
			t.Fatalf("expected valid group config with allowlist, got: %v", err)
		}
		if cfg.WhatsAppPrivacyMode {
			t.Fatal("expected WhatsAppPrivacyMode=false when explicitly disabled")
		}
	})

	t.Run("allow all chats requires privacy mode or allowlist", func(t *testing.T) {
		t.Setenv("ETHOL_EMAIL", "u@student.pens.ac.id")
		t.Setenv("ETHOL_PASSWORD", "pass")
		t.Setenv("WHATSAPP_ENABLED", "true")
		t.Setenv("WHATSAPP_PRIVACY_MODE", "false")
		cfg, err := LoadConfig("missing.env")
		if err != nil {
			t.Fatalf("expected non-privacy private default allowAll=false to pass, got: %v", err)
		}
		if cfg.WhatsAppAllowAllChats {
			t.Fatal("expected WhatsAppAllowAllChats=false by default when privacy mode disabled")
		}

		t.Setenv("WHATSAPP_ALLOW_ALL_CHATS", "true")
		if _, err := LoadConfig("missing.env"); err == nil {
			t.Fatal("expected error when WHATSAPP_ALLOW_ALL_CHATS=true without privacy mode or allowlist")
		}

		t.Setenv("WHATSAPP_ALLOWED_USERS", "08123456789")
		if _, err := LoadConfig("missing.env"); err != nil {
			t.Fatalf("expected valid config with allowlist, got: %v", err)
		}
	})

	t.Run("invalid target and phone rejected", func(t *testing.T) {
		t.Setenv("ETHOL_EMAIL", "u@student.pens.ac.id")
		t.Setenv("ETHOL_PASSWORD", "pass")
		t.Setenv("WHATSAPP_CHAT_JID", "invalid-target")
		if _, err := LoadConfig("missing.env"); err == nil {
			t.Fatal("expected error for invalid WHATSAPP_CHAT_JID")
		}

		t.Setenv("WHATSAPP_CHAT_JID", "self")
		t.Setenv("WHATSAPP_PHONE", "abc")
		if _, err := LoadConfig("missing.env"); err == nil {
			t.Fatal("expected error for invalid WHATSAPP_PHONE")
		}
	})
}

func BenchmarkParseEnv(b *testing.B) {
	// ponytail: static 15-line env fixture, add file loader benchmark when env size grows
	raw := []byte(`# Configuration for ethold
ETHOL_EMAIL=3120600001
ETHOL_PASSWORD="secret_password_here"
ETHOL_BASE_URL='https://ethol.pens.ac.id'
ETHOL_CAS_URL=https://cas.pens.ac.id/cas

# Notification
ETHOL_TELEGRAM_BOT_TOKEN=123456:ABC-DEF1234ghIkl-zyx57W2v1u123ew11
ETHOL_TELEGRAM_CHAT_ID="999888777"

# Intervals
ETHOL_POLL_INTERVAL=60s
ETHOL_AUTO_PRESENCE=true
export ETHOL_DEBUG=1
`)
	b.ResetTimer()
	for b.Loop() {
		_ = parseEnv(raw)
	}
}
