package ethol

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
)

type Config struct {
	Username                string
	Password                string
	TelegramToken           string
	TelegramChatID          string
	TelegramCommandThreadID int64
	TelegramNotifThreadID   int64
	AutoPresence            bool
	TelegramAllowedUserIDs  []int64
	DiscordToken            string
	DiscordChannelID        string
	DiscordAllowedUserIDs   []string
	DiscordPrefix           string
	WhatsAppEnabled         bool
	WhatsAppChatJID         string
	WhatsAppAllowedUsers    []string
	WhatsAppPhone           string
	WhatsAppPrefix          string
	WhatsAppDBPath          string
	WhatsAppPrivacyMode     bool
	WhatsAppAllowAllChats   bool
	HealthAddr              string
}

func parseBool(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "true", "1", "yes":
		return true
	default:
		return false
	}
}

func parseEnv(data []byte) map[string]string {
	env := make(map[string]string)
	scanner := bufio.NewScanner(bytes.NewReader(data))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		parts := strings.SplitN(line, "=", 2)
		if len(parts) != 2 {
			continue
		}
		key := strings.TrimSpace(parts[0])
		env[key] = parseEnvValue(strings.TrimSpace(parts[1]))
	}
	return env
}

// parseEnvValue handles quoted values with escaped characters and strips inline
// comments from unquoted values.
func parseEnvValue(raw string) string {
	if raw == "" {
		return ""
	}
	if raw[0] == '"' || raw[0] == '\'' {
		quote := raw[0]
		// Fast path: quoted value with no escape sequence returns a substring.
		if end := strings.IndexByte(raw[1:], quote); end >= 0 && !strings.ContainsRune(raw[1:1+end], '\\') {
			return raw[1 : 1+end]
		}
		var b strings.Builder
		for i := 1; i < len(raw); i++ {
			if raw[i] == '\\' && i+1 < len(raw) {
				b.WriteByte(raw[i+1])
				i++
				continue
			}
			if raw[i] == quote {
				return b.String()
			}
			b.WriteByte(raw[i])
		}
		return b.String()
	}
	for i := 1; i < len(raw); i++ {
		if raw[i] == '#' && (raw[i-1] == ' ' || raw[i-1] == '\t') {
			raw = raw[:i]
			break
		}
	}
	return strings.TrimSpace(raw)
}

func resolveValue(override, key string, fileEnv map[string]string) string {
	if override != "" {
		return override
	}
	if val := os.Getenv(key); val != "" {
		return val
	}
	return fileEnv[key]
}

func parseConfigInt64(s, key string) (int64, error) {
	v, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	if err != nil || v < 0 {
		return 0, fmt.Errorf("%s must be a non-negative integer", key)
	}
	return v, nil
}

func LoadConfig(path string, overrides ...Config) (*Config, error) {
	env := make(map[string]string)
	if path != "" {
		data, err := os.ReadFile(path)
		if err != nil && !os.IsNotExist(err) {
			return nil, fmt.Errorf("read config file: %w", err)
		}
		if err == nil {
			env = parseEnv(data)
		}
	}

	var override Config
	if len(overrides) > 0 {
		override = overrides[0]
	}
	commandThread, err := resolveConfigInt64(override.TelegramCommandThreadID, "TELEGRAM_COMMAND_THREAD_ID", env)
	if err != nil {
		return nil, err
	}
	notifThread, err := resolveConfigInt64(override.TelegramNotifThreadID, "TELEGRAM_NOTIF_THREAD_ID", env)
	if err != nil {
		return nil, err
	}
	allowedUsers, err := resolveUserIDs("TELEGRAM_ALLOWED_USER_IDS", env)
	if err != nil {
		return nil, err
	}
	discordAllowedUsers, err := resolveSnowflakeIDs("DISCORD_ALLOWED_USER_IDS", env)
	if err != nil {
		return nil, err
	}
	discordPrefix := resolveCommandPrefix(override.DiscordPrefix, "DISCORD_PREFIX", env)

	whatsappAllowedUsers, err := resolveWhatsAppAllowedUsers("WHATSAPP_ALLOWED_USERS", env)
	if err != nil {
		return nil, err
	}
	whatsappChatJID := strings.TrimSpace(resolveValue(override.WhatsAppChatJID, "WHATSAPP_CHAT_JID", env))
	whatsappPhone := strings.TrimSpace(resolveValue(override.WhatsAppPhone, "WHATSAPP_PHONE", env))
	whatsappEnabled := override.WhatsAppEnabled || parseBool(resolveValue("", "WHATSAPP_ENABLED", env)) || whatsappChatJID != "" || whatsappPhone != ""
	whatsappPrefix := resolveCommandPrefix(override.WhatsAppPrefix, "WHATSAPP_PREFIX", env)
	whatsappPrivacyMode := true
	if rawPrivacy := strings.TrimSpace(resolveValue("", "WHATSAPP_PRIVACY_MODE", env)); rawPrivacy != "" {
		whatsappPrivacyMode = parseBool(rawPrivacy)
	}
	whatsappAllowAllChats := whatsappPrivacyMode || override.WhatsAppAllowAllChats
	if rawAllowAll := strings.TrimSpace(resolveValue("", "WHATSAPP_ALLOW_ALL_CHATS", env)); rawAllowAll != "" {
		whatsappAllowAllChats = override.WhatsAppAllowAllChats || parseBool(rawAllowAll)
	}

	cfg := &Config{
		Username:                resolveValue(override.Username, "ETHOL_EMAIL", env),
		Password:                resolveValue(override.Password, "ETHOL_PASSWORD", env),
		TelegramToken:           resolveValue(override.TelegramToken, "TELEGRAM_TOKEN", env),
		TelegramChatID:          resolveValue(override.TelegramChatID, "TELEGRAM_CHAT_ID", env),
		TelegramCommandThreadID: commandThread,
		TelegramNotifThreadID:   notifThread,
		AutoPresence:            override.AutoPresence || parseBool(resolveValue("", "ETHOL_AUTO_PRESENCE", env)),
		TelegramAllowedUserIDs:  allowedUsers,
		DiscordToken:            resolveValue(override.DiscordToken, "DISCORD_TOKEN", env),
		DiscordChannelID:        strings.TrimSpace(resolveValue(override.DiscordChannelID, "DISCORD_CHANNEL_ID", env)),
		DiscordAllowedUserIDs:   discordAllowedUsers,
		DiscordPrefix:           discordPrefix,
		WhatsAppEnabled:         whatsappEnabled,
		WhatsAppChatJID:         whatsappChatJID,
		WhatsAppAllowedUsers:    whatsappAllowedUsers,
		WhatsAppPhone:           whatsappPhone,
		WhatsAppPrefix:          whatsappPrefix,
		WhatsAppDBPath:          strings.TrimSpace(resolveValue(override.WhatsAppDBPath, "WHATSAPP_DB_PATH", env)),
		WhatsAppPrivacyMode:     whatsappPrivacyMode,
		WhatsAppAllowAllChats:   whatsappAllowAllChats,
		HealthAddr:              resolveValue(override.HealthAddr, "ETHOL_HEALTH_ADDR", env),
	}

	if cfg.Username == "" || cfg.Password == "" {
		return nil, errors.New("ETHOL_EMAIL and ETHOL_PASSWORD are required in config")
	}
	if (cfg.TelegramToken == "") != (cfg.TelegramChatID == "") {
		return nil, errors.New("TELEGRAM_TOKEN and TELEGRAM_CHAT_ID must be configured together")
	}
	if cfg.TelegramChatID != "" {
		if _, err := strconv.ParseInt(strings.TrimSpace(cfg.TelegramChatID), 10, 64); err != nil {
			return nil, errors.New("TELEGRAM_CHAT_ID must be an integer")
		}
	}
	if strings.HasPrefix(strings.TrimSpace(cfg.TelegramChatID), "-") && len(allowedUsers) == 0 {
		return nil, errors.New("TELEGRAM_ALLOWED_USER_IDS is required for group chats")
	}
	if (cfg.DiscordToken == "") != (cfg.DiscordChannelID == "") {
		return nil, errors.New("DISCORD_TOKEN and DISCORD_CHANNEL_ID must be configured together")
	}
	if cfg.DiscordChannelID != "" {
		if v, err := strconv.ParseUint(cfg.DiscordChannelID, 10, 64); err != nil || v == 0 {
			return nil, errors.New("DISCORD_CHANNEL_ID must be a positive snowflake integer")
		}
	}
	if cfg.WhatsAppEnabled {
		if cfg.WhatsAppChatJID == "" || strings.EqualFold(cfg.WhatsAppChatJID, "self") {
			cfg.WhatsAppChatJID = "self"
		} else {
			jid, err := parseWhatsAppJID(cfg.WhatsAppChatJID)
			if err != nil {
				return nil, fmt.Errorf("WHATSAPP_CHAT_JID is invalid: %w", err)
			}
			cfg.WhatsAppChatJID = jid.String()
		}
		if cfg.WhatsAppPhone != "" {
			digits, err := normalizeWhatsAppDigits(cfg.WhatsAppPhone)
			if err != nil {
				return nil, fmt.Errorf("WHATSAPP_PHONE is invalid: %w", err)
			}
			cfg.WhatsAppPhone = digits
		}
		if !cfg.WhatsAppPrivacyMode && strings.HasSuffix(cfg.WhatsAppChatJID, "@g.us") && len(cfg.WhatsAppAllowedUsers) == 0 {
			return nil, errors.New("WHATSAPP_ALLOWED_USERS is required when WHATSAPP_PRIVACY_MODE=false in group chats")
		}
		if cfg.WhatsAppAllowAllChats && !cfg.WhatsAppPrivacyMode && len(cfg.WhatsAppAllowedUsers) == 0 {
			return nil, errors.New("WHATSAPP_ALLOW_ALL_CHATS requires WHATSAPP_PRIVACY_MODE=true or WHATSAPP_ALLOWED_USERS")
		}
	}
	if cfg.HealthAddr != "" {
		if _, _, err := net.SplitHostPort(cfg.HealthAddr); err != nil {
			return nil, fmt.Errorf("ETHOL_HEALTH_ADDR must be host:port: %w", err)
		}
	}

	return cfg, nil
}

func resolveCommandPrefix(override, key string, fileEnv map[string]string) string {
	prefix := strings.TrimSpace(resolveValue(override, key, fileEnv))
	if prefix == "" {
		return "!"
	}
	return prefix
}

func resolveWhatsAppAllowedUsers(key string, fileEnv map[string]string) ([]string, error) {
	value := resolveValue("", key, fileEnv)
	if strings.TrimSpace(value) == "" {
		return nil, nil
	}
	parts := strings.Split(value, ",")
	jids := make([]string, 0, len(parts))
	for _, part := range parts {
		trimmed := strings.TrimSpace(part)
		if trimmed == "" {
			continue
		}
		jid, err := parseWhatsAppJID(trimmed)
		if err != nil {
			return nil, fmt.Errorf("%s contains invalid entry %q: %w", key, trimmed, err)
		}
		jids = append(jids, jid.String())
	}
	return jids, nil
}

func resolveSnowflakeIDs(key string, fileEnv map[string]string) ([]string, error) {
	value := os.Getenv(key)
	if value == "" {
		value = fileEnv[key]
	}
	if strings.TrimSpace(value) == "" {
		return nil, nil
	}
	parts := strings.Split(value, ",")
	ids := make([]string, 0, len(parts))
	for _, part := range parts {
		trimmed := strings.TrimSpace(part)
		v, err := strconv.ParseUint(trimmed, 10, 64)
		if err != nil || v == 0 {
			return nil, fmt.Errorf("%s contains invalid user ID", key)
		}
		ids = append(ids, trimmed)
	}
	return ids, nil
}

func resolveUserIDs(key string, fileEnv map[string]string) ([]int64, error) {
	value := os.Getenv(key)
	if value == "" {
		value = fileEnv[key]
	}
	if strings.TrimSpace(value) == "" {
		return nil, nil
	}
	parts := strings.Split(value, ",")
	ids := make([]int64, 0, len(parts))
	for _, part := range parts {
		id, err := parseConfigInt64(part, key)
		if err != nil || id == 0 {
			return nil, fmt.Errorf("%s contains invalid user ID", key)
		}
		ids = append(ids, id)
	}
	return ids, nil
}

func resolveConfigInt64(override int64, key string, fileEnv map[string]string) (int64, error) {
	if override != 0 {
		return override, nil
	}
	value := os.Getenv(key)
	if value == "" {
		value = fileEnv[key]
	}
	if value == "" {
		return 0, nil
	}
	return parseConfigInt64(value, key)
}
