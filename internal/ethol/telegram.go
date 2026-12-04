package ethol

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

type TelegramNotifier struct {
	client          *http.Client
	pollClient      *http.Client
	baseURL         string
	token           string
	chatID          string
	chatIDInt       int64
	commandThreadID int64
	notifThreadID   int64
	rateLimiter     *chatRateLimiter
	unauthMu        sync.Mutex
	lastUnauthLog   time.Time
	activeMu        sync.Mutex
	activeMsgID     int64
	extraMsgIDs     []int64
	deleteWg        sync.WaitGroup
	markupMu        sync.RWMutex
	replyMarkup     any
	authMu          sync.RWMutex
	allowedUsers    map[int64]struct{}
	groupDenyAll    bool
	offsetPath      string
}

func NewTelegramNotifier(client *http.Client, baseURL, token, chatID string) *TelegramNotifier {
	if baseURL == "" {
		baseURL = "https://api.telegram.org"
	}
	pollClient := &http.Client{
		Timeout: 45 * time.Second,
	}
	if client != nil {
		pollClient.Transport = client.Transport
	}
	cid, _ := strconv.ParseInt(strings.TrimSpace(chatID), 10, 64)
	return &TelegramNotifier{
		client:       client,
		pollClient:   pollClient,
		baseURL:      strings.TrimRight(baseURL, "/"),
		token:        token,
		chatID:       chatID,
		chatIDInt:    cid,
		rateLimiter:  newChatRateLimiter(3, 1.0),
		allowedUsers: make(map[int64]struct{}),
	}
}

func (tn *TelegramNotifier) SetAllowedUsers(ids []int64) {
	tn.authMu.Lock()
	defer tn.authMu.Unlock()
	tn.allowedUsers = make(map[int64]struct{}, len(ids))
	for _, id := range ids {
		tn.allowedUsers[id] = struct{}{}
	}
	tn.groupDenyAll = tn.chatIDInt < 0 && len(tn.allowedUsers) == 0
}

func (tn *TelegramNotifier) SetUpdateOffsetPath(path string) { tn.offsetPath = path }

func (tn *TelegramNotifier) loadUpdateOffset() int64 {
	if tn.offsetPath == "" {
		return 0
	}
	data, err := os.ReadFile(tn.offsetPath)
	if err != nil {
		return 0
	}
	offset, err := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
	if err != nil || offset < 0 {
		return 0
	}
	return offset
}

func (tn *TelegramNotifier) saveUpdateOffset(offset int64) error {
	if tn.offsetPath == "" {
		return nil
	}
	dir := filepath.Dir(tn.offsetPath)
	tmp, err := os.CreateTemp(dir, ".telegram-offset-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if _, err := fmt.Fprintf(tmp, "%d\n", offset); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, tn.offsetPath)
}

func (tn *TelegramNotifier) authorizedUser(id int64) bool {
	tn.authMu.RLock()
	defer tn.authMu.RUnlock()
	if tn.groupDenyAll {
		return false
	}
	if len(tn.allowedUsers) == 0 {
		return true
	}
	_, ok := tn.allowedUsers[id]
	return ok
}

func (tn *TelegramNotifier) SetThreadIDs(commandThreadID, notifThreadID int64) {
	tn.commandThreadID = commandThreadID
	tn.notifThreadID = notifThreadID
}

type InlineButton struct {
	Text string `json:"text"`
	Data string `json:"callback_data"`
}

type tgInlineKeyboardMarkup struct {
	InlineKeyboard [][]InlineButton `json:"inline_keyboard"`
}

type tgSendMessagePayload struct {
	ChatID          string `json:"chat_id"`
	MessageThreadID int64  `json:"message_thread_id,omitempty"`
	Text            string `json:"text"`
	ParseMode       string `json:"parse_mode"`
	ReplyMarkup     any    `json:"reply_markup,omitempty"`
}

func (tn *TelegramNotifier) SetInlineKeyboard(buttons [][]InlineButton) {
	tn.markupMu.Lock()
	defer tn.markupMu.Unlock()
	if len(buttons) == 0 {
		tn.replyMarkup = nil
		return
	}
	tn.replyMarkup = &tgInlineKeyboardMarkup{
		InlineKeyboard: buttons,
	}
}

const maxTelegramMessageLen = 4000

func (tn *TelegramNotifier) sanitizeError(err error) error {
	if err == nil || tn.token == "" {
		return err
	}
	return errors.New(strings.ReplaceAll(err.Error(), tn.token, "[REDACTED]"))
}

// ponytail: splits plain lines by newline boundary. upgrade path: html entity aware tree splitting if rich markup spans lines.
func splitMessage(text string, maxLen int) []string {
	if len(text) <= maxLen {
		return []string{text}
	}

	chunks := make([]string, 0, len(text)/maxLen+1)
	var current strings.Builder
	current.Grow(maxLen)

	rem := text
	for len(rem) > 0 {
		var line string
		if idx := strings.IndexByte(rem, '\n'); idx >= 0 {
			line = rem[:idx]
			rem = rem[idx+1:]
		} else {
			line = rem
			rem = ""
		}

		needed := len(line)
		if current.Len() > 0 {
			needed++ // for '\n'
		}

		if current.Len() > 0 && current.Len()+needed > maxLen {
			chunks = append(chunks, current.String())
			current.Reset()
			current.Grow(maxLen)
		}

		for len(line) > maxLen {
			if current.Len() > 0 {
				chunks = append(chunks, current.String())
				current.Reset()
				current.Grow(maxLen)
			}
			head, tail := splitAtSafeBoundary(line, maxLen)
			chunks = append(chunks, head)
			line = tail
		}

		if current.Len() > 0 {
			current.WriteByte('\n')
		}
		current.WriteString(line)
	}

	if current.Len() > 0 {
		chunks = append(chunks, current.String())
	}
	return chunks
}

// splitAtSafeBoundary cuts s at or before maxLen without splitting an HTML tag,
// an HTML entity, or a UTF-8 rune. Both returned parts stay valid for Telegram.
func splitAtSafeBoundary(s string, maxLen int) (string, string) {
	cut := maxLen
	if cut >= len(s) {
		return s, ""
	}
	if lt := strings.LastIndexByte(s[:cut], '<'); lt >= 0 {
		if gt := strings.LastIndexByte(s[:cut], '>'); gt < lt {
			cut = lt
		}
	}
	if amp := strings.LastIndexByte(s[:cut], '&'); amp >= 0 {
		if semi := strings.LastIndexByte(s[:cut], ';'); semi < amp {
			cut = amp
		}
	}
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	if cut <= 0 {
		cut = maxLen
	}
	return s[:cut], s[cut:]
}

func (tn *TelegramNotifier) SendMessage(ctx context.Context, text string) error {
	_, err := tn.SendMessageIDs(ctx, text)
	return err
}

func (tn *TelegramNotifier) SendMessageToThread(ctx context.Context, text string, threadID int64) error {
	_, err := tn.SendMessageIDsToThread(ctx, text, threadID)
	return err
}

func (tn *TelegramNotifier) SendMessageIDs(ctx context.Context, text string) ([]int64, error) {
	return tn.SendMessageIDsWithMarkupToThread(ctx, text, nil, tn.notifThreadID)
}

func (tn *TelegramNotifier) SendMessageIDsToThread(ctx context.Context, text string, threadID int64) ([]int64, error) {
	return tn.SendMessageIDsWithMarkupToThread(ctx, text, nil, threadID)
}

func (tn *TelegramNotifier) SendMessageIDsWithMarkupToThread(ctx context.Context, text string, markup any, threadID int64) ([]int64, error) {
	if tn.token == "" || tn.chatID == "" {
		slog.Debug("Telegram notification skipped: token or chat_id empty")
		return nil, nil
	}

	chunks := splitMessage(text, maxTelegramMessageLen)
	var msgIDs []int64
	for i, chunk := range chunks {
		if i > 0 {
			timer := time.NewTimer(100 * time.Millisecond)
			select {
			case <-ctx.Done():
				timer.Stop()
				return msgIDs, ctx.Err()
			case <-timer.C:
			}
		}
		var msgMarkup any
		if i == len(chunks)-1 {
			msgMarkup = markup
		}
		msgID, err := tn.sendSingleMessage(ctx, chunk, msgMarkup, threadID)
		if err != nil {
			return msgIDs, err
		}
		if msgID > 0 {
			msgIDs = append(msgIDs, msgID)
		}
	}
	return msgIDs, nil
}

type tgErrorParameters struct {
	RetryAfter int `json:"retry_after"`
}

type tgErrorBody struct {
	Ok          bool              `json:"ok"`
	Description string            `json:"description"`
	Parameters  tgErrorParameters `json:"parameters"`
}

type tgSendResponse struct {
	Ok     bool `json:"ok"`
	Result *struct {
		MessageID int64 `json:"message_id"`
	} `json:"result"`
}

func extractRetryAfter(body []byte) int {
	var eb tgErrorBody
	if err := json.Unmarshal(body, &eb); err == nil && eb.Parameters.RetryAfter > 0 {
		return eb.Parameters.RetryAfter
	}
	return 0
}

func (tn *TelegramNotifier) sendSingleMessage(ctx context.Context, text string, markup any, threadID int64) (int64, error) {
	payload := tgSendMessagePayload{
		ChatID:          tn.chatID,
		MessageThreadID: threadID,
		Text:            text,
		ParseMode:       "HTML",
		ReplyMarkup:     markup,
	}

	data, err := json.Marshal(payload)
	if err != nil {
		return 0, fmt.Errorf("marshal telegram payload: %w", err)
	}

	endpoint := fmt.Sprintf("%s/bot%s/sendMessage", tn.baseURL, tn.token)

	client := tn.client
	if client == nil {
		client = http.DefaultClient
	}

	for attempt := 0; attempt < 2; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(data))
		if err != nil {
			return 0, tn.sanitizeError(fmt.Errorf("create telegram req: %w", err))
		}
		req.Header.Set("Content-Type", "application/json")

		resp, err := client.Do(req)
		if err != nil {
			return 0, tn.sanitizeError(fmt.Errorf("send telegram request: %w", err))
		}

		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
		resp.Body.Close()

		if resp.StatusCode == http.StatusOK {
			var sr tgSendResponse
			if err := json.Unmarshal(respBody, &sr); err != nil {
				return 0, tn.sanitizeError(fmt.Errorf("decode sendMessage response: %w", err))
			}
			if sr.Result != nil {
				return sr.Result.MessageID, nil
			}
			return 0, nil
		}

		if resp.StatusCode == http.StatusTooManyRequests && attempt == 0 {
			waitSec := extractRetryAfter(respBody)
			if waitSec <= 0 || waitSec > 5 {
				waitSec = 1
			}
			timer := time.NewTimer(time.Duration(waitSec) * time.Second)
			select {
			case <-ctx.Done():
				timer.Stop()
				return 0, ctx.Err()
			case <-timer.C:
				continue
			}
		}

		errText := strings.TrimSpace(string(respBody))
		if errText != "" {
			return 0, tn.sanitizeError(fmt.Errorf("telegram api error: HTTP %d: %s", resp.StatusCode, errText))
		}
		return 0, fmt.Errorf("telegram api error: HTTP %d", resp.StatusCode)
	}

	return 0, fmt.Errorf("telegram api error: rate limit exceeded")
}

type tgEditMessagePayload struct {
	ChatID      string `json:"chat_id"`
	MessageID   int64  `json:"message_id"`
	Text        string `json:"text"`
	ParseMode   string `json:"parse_mode"`
	ReplyMarkup any    `json:"reply_markup,omitempty"`
}

func (tn *TelegramNotifier) EditMessageText(ctx context.Context, messageID int64, text string, markup any) error {
	if tn.token == "" || tn.chatID == "" || messageID <= 0 {
		return nil
	}

	payload := tgEditMessagePayload{
		ChatID:      tn.chatID,
		MessageID:   messageID,
		Text:        text,
		ParseMode:   "HTML",
		ReplyMarkup: markup,
	}

	data, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal editMessageText payload: %w", err)
	}

	endpoint := fmt.Sprintf("%s/bot%s/editMessageText", tn.baseURL, tn.token)

	client := tn.client
	if client == nil {
		client = http.DefaultClient
	}

	for attempt := 0; attempt < 2; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(data))
		if err != nil {
			return tn.sanitizeError(fmt.Errorf("create editMessageText req: %w", err))
		}
		req.Header.Set("Content-Type", "application/json")

		resp, err := client.Do(req)
		if err != nil {
			return tn.sanitizeError(fmt.Errorf("send editMessageText request: %w", err))
		}

		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
		resp.Body.Close()

		if resp.StatusCode == http.StatusOK {
			return nil
		}

		if resp.StatusCode == http.StatusTooManyRequests && attempt == 0 {
			waitSec := extractRetryAfter(respBody)
			if waitSec <= 0 || waitSec > 5 {
				waitSec = 1
			}
			timer := time.NewTimer(time.Duration(waitSec) * time.Second)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
				continue
			}
		}

		errText := strings.TrimSpace(string(respBody))
		if strings.Contains(errText, "message is not modified") {
			return nil
		}

		if errText != "" {
			return tn.sanitizeError(fmt.Errorf("telegram editMessageText api error: HTTP %d: %s", resp.StatusCode, errText))
		}
		return fmt.Errorf("telegram editMessageText api error: HTTP %d", resp.StatusCode)
	}

	return fmt.Errorf("telegram editMessageText api error: rate limit exceeded")
}

func (tn *TelegramNotifier) sendNotification(ctx context.Context, msg, kind string) error {
	c, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	if err := tn.SendMessage(c, msg); err != nil {
		slog.Error("Failed to send Telegram notification", "kind", kind, "error", err)
		return err
	}
	return nil
}

func (tn *TelegramNotifier) NotifyPresenceSuccess(ctx context.Context, mkName, dosen, key, respMsg string) error {
	return tn.sendNotification(ctx, formatPresenceSuccessHTML(mkName, dosen, key, respMsg), "presence")
}

func (tn *TelegramNotifier) NotifyServerError(ctx context.Context, err error) error {
	return tn.sendNotification(ctx, formatServerErrorHTML(err), "server error")
}

func (tn *TelegramNotifier) NotifyServerRecovery(ctx context.Context) error {
	return tn.sendNotification(ctx, formatServerRecoveryHTML(), "recovery")
}

func (tn *TelegramNotifier) NotifyAuthFailure(ctx context.Context, err error) error {
	return tn.sendNotification(ctx, formatAuthFailureHTML(err), "auth failure")
}

type StartupInfo struct {
	Version      string
	User         *UserInfo
	AutoPresence bool
	WorkerCount  int
	TotalRecords int
	TodayRecords int
	ScanInterval time.Duration
	InScanWindow bool
}

func (tn *TelegramNotifier) NotifyStartup(ctx context.Context, info StartupInfo) error {
	setupTag := "[Direct Chat]"
	if tn.commandThreadID != 0 || tn.notifThreadID != 0 {
		setupTag = "[Forum Topics]"
	}
	return tn.sendNotification(ctx, formatStartupHTML(info, setupTag), "startup")
}

type tgDeleteMessagesPayload struct {
	ChatID     string  `json:"chat_id"`
	MessageIDs []int64 `json:"message_ids"`
}

func (tn *TelegramNotifier) DeleteMessages(ctx context.Context, messageIDs []int64) error {
	if tn.token == "" || tn.chatID == "" || len(messageIDs) == 0 {
		return nil
	}

	client := tn.client
	if client == nil {
		client = http.DefaultClient
	}

	endpoint := fmt.Sprintf("%s/bot%s/deleteMessages", tn.baseURL, tn.token)

	for len(messageIDs) > 0 {
		chunkSize := len(messageIDs)
		if chunkSize > 100 {
			chunkSize = 100
		}
		chunk := messageIDs[:chunkSize]
		messageIDs = messageIDs[chunkSize:]

		payload := tgDeleteMessagesPayload{
			ChatID:     tn.chatID,
			MessageIDs: chunk,
		}
		data, err := json.Marshal(payload)
		if err != nil {
			return fmt.Errorf("marshal deleteMessages payload: %w", err)
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(data))
		if err != nil {
			return tn.sanitizeError(fmt.Errorf("create deleteMessages req: %w", err))
		}
		req.Header.Set("Content-Type", "application/json")

		resp, err := client.Do(req)
		if err != nil {
			return tn.sanitizeError(fmt.Errorf("send deleteMessages request: %w", err))
		}
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		resp.Body.Close()

		if resp.StatusCode != http.StatusOK {
			errText := strings.TrimSpace(string(respBody))
			if errText != "" {
				return tn.sanitizeError(fmt.Errorf("telegram deleteMessages api error: HTTP %d: %s", resp.StatusCode, errText))
			}
			return fmt.Errorf("telegram deleteMessages api error: HTTP %d", resp.StatusCode)
		}
	}
	return nil
}

type tgSendChatActionPayload struct {
	ChatID          string `json:"chat_id"`
	Action          string `json:"action"`
	MessageThreadID int64  `json:"message_thread_id,omitempty"`
}

func (tn *TelegramNotifier) SendChatAction(ctx context.Context, action string, threadID int64) error {
	if tn.token == "" || tn.chatID == "" {
		return nil
	}
	if action == "" {
		action = "typing"
	}

	payload := tgSendChatActionPayload{
		ChatID:          tn.chatID,
		Action:          action,
		MessageThreadID: threadID,
	}

	data, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal sendChatAction payload: %w", err)
	}

	endpoint := fmt.Sprintf("%s/bot%s/sendChatAction", tn.baseURL, tn.token)

	client := tn.client
	if client == nil {
		client = http.DefaultClient
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(data))
	if err != nil {
		return tn.sanitizeError(fmt.Errorf("create sendChatAction req: %w", err))
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return tn.sanitizeError(fmt.Errorf("send sendChatAction request: %w", err))
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		errText := strings.TrimSpace(string(respBody))
		if errText != "" {
			return tn.sanitizeError(fmt.Errorf("telegram sendChatAction api error: HTTP %d: %s", resp.StatusCode, errText))
		}
		return fmt.Errorf("telegram sendChatAction api error: HTTP %d", resp.StatusCode)
	}
	return nil
}

// SendCommandDocument uploads a command-triggered document to the configured command thread.
func (tn *TelegramNotifier) SendCommandDocument(ctx context.Context, filename string, content []byte, caption string) error {
	return tn.SendDocument(ctx, filename, content, caption, tn.commandThreadID)
}

// SendDocument uploads content as a document via sendDocument (multipart).
func (tn *TelegramNotifier) SendDocument(ctx context.Context, filename string, content []byte, caption string, threadID int64) error {
	if tn.token == "" || tn.chatID == "" {
		return nil
	}

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("chat_id", tn.chatID)
	if threadID != 0 {
		_ = mw.WriteField("message_thread_id", strconv.FormatInt(threadID, 10))
	}
	if caption != "" {
		_ = mw.WriteField("caption", caption)
		_ = mw.WriteField("parse_mode", "HTML")
	}
	part, err := mw.CreateFormFile("document", filename)
	if err != nil {
		return fmt.Errorf("create document part: %w", err)
	}
	if _, err := part.Write(content); err != nil {
		return fmt.Errorf("write document content: %w", err)
	}
	if err := mw.Close(); err != nil {
		return fmt.Errorf("close multipart writer: %w", err)
	}

	endpoint := fmt.Sprintf("%s/bot%s/sendDocument", tn.baseURL, tn.token)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, &buf)
	if err != nil {
		return tn.sanitizeError(fmt.Errorf("create sendDocument req: %w", err))
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())

	client := tn.client
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return tn.sanitizeError(fmt.Errorf("send document request: %w", err))
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		errText := strings.TrimSpace(string(respBody))
		if errText != "" {
			return tn.sanitizeError(fmt.Errorf("telegram sendDocument api error: HTTP %d: %s", resp.StatusCode, errText))
		}
		return fmt.Errorf("telegram sendDocument api error: HTTP %d", resp.StatusCode)
	}
	return nil
}

var commandTextAliases = map[string]string{
	// Keyboard buttons & friendly text
	"📅 jadwal":         "/jadwal",
	"jadwal":           "/jadwal",
	"schedule":         "/jadwal",
	"📝 tugas":          "/tugas",
	"tugas":            "/tugas",
	"tasks":            "/tugas",
	"task":             "/tugas",
	"👥 presensi kelas": "/presensi_kelas",
	"presensi kelas":   "/presensi_kelas",
	"presensi_kelas":   "/presensi_kelas",
	"roster":           "/presensi_kelas",
	"📊 rekap":          "/rekap",
	"rekap":            "/rekap",
	"rekapitulasi":     "/rekap",
	"⚡ scan presensi":  "/check",
	"scan presensi":    "/check",
	"scan":             "/check",
	"check":            "/check",
	"📌 hari ini":       "/today",
	"hari ini":         "/today",
	"today":            "/today",
	"📚 materi":         "/materi",
	"materi":           "/materi",
	"materials":        "/materi",
	"📢 pengumuman":     "/pengumuman",
	"pengumuman":       "/pengumuman",
	"announcements":    "/pengumuman",
	"announcement":     "/pengumuman",
	"ℹ️ status":        "/status",
	"status":           "/status",
	"❓ bantuan":        "/help",
	"bantuan":          "/help",
	"help":             "/help",
	"start":            "/start",
	// Secondary commands
	"🎓 ujian":       "/ujian",
	"ujian":         "/ujian",
	"exams":         "/ujian",
	"exam":          "/ujian",
	"📤 export":      "/export",
	"export":        "/export",
	"ekspor":        "/export",
	"csv":           "/export",
	"📖 mata kuliah": "/courses",
	"mata kuliah":   "/courses",
	"matkul":        "/courses",
	"courses":       "/courses",
	"👤 profil":      "/whoami",
	"profil":        "/whoami",
	"profile":       "/whoami",
	"whoami":        "/whoami",
	"🔄 relogin":     "/relogin",
	"relogin":       "/relogin",
	"⏸️ pause":      "/pause",
	"pause":         "/pause",
	"jeda":          "/pause",
	"▶️ resume":     "/resume",
	"resume":        "/resume",
	"lanjut":        "/resume",
	"🛠️ debug":      "/debug",
	"debug":         "/debug",
	"🏓 ping":        "/ping",
	"ping":          "/ping",
}

type tgAnswerCallbackPayload struct {
	CallbackQueryID string `json:"callback_query_id"`
	Text            string `json:"text,omitempty"`
}

func (tn *TelegramNotifier) answerCallbackQuery(ctx context.Context, queryID, text string) error {
	if tn.token == "" || queryID == "" {
		return nil
	}
	endpoint := fmt.Sprintf("%s/bot%s/answerCallbackQuery", tn.baseURL, tn.token)
	payload := tgAnswerCallbackPayload{
		CallbackQueryID: queryID,
		Text:            text,
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return tn.sanitizeError(err)
	}
	req.Header.Set("Content-Type", "application/json")
	hc := tn.client
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(req)
	if err != nil {
		return tn.sanitizeError(err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return nil
}

func (tn *TelegramNotifier) fetchUpdates(ctx context.Context, offset int64) ([]tgUpdate, error) {
	if tn.token == "" || tn.chatID == "" {
		return nil, nil
	}

	endpoint := fmt.Sprintf("%s/bot%s/getUpdates?offset=%d&timeout=20", tn.baseURL, tn.token, offset)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, tn.sanitizeError(fmt.Errorf("create getUpdates req: %w", err))
	}

	resp, err := tn.pollClient.Do(req)
	if err != nil {
		return nil, tn.sanitizeError(fmt.Errorf("getUpdates request: %w", err))
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		errText := strings.TrimSpace(string(respBody))
		if errText != "" {
			return nil, tn.sanitizeError(fmt.Errorf("getUpdates http %d: %s", resp.StatusCode, errText))
		}
		return nil, fmt.Errorf("getUpdates http %d", resp.StatusCode)
	}

	var updatesResp tgUpdatesResponse
	if err := json.NewDecoder(resp.Body).Decode(&updatesResp); err != nil {
		return nil, tn.sanitizeError(fmt.Errorf("decode getUpdates: %w", err))
	}
	return updatesResp.Result, nil
}

// processUpdate handles a single Telegram update: authorization, topic and rate
// filtering, command execution, and reply rendering. It is safe to call from a
// dedicated worker so the getUpdates loop is never blocked by slow commands.
func (tn *TelegramNotifier) processUpdate(ctx context.Context, u tgUpdate, handler func(ctx context.Context, cmd string) string) {
	var (
		rawChatID   int64
		rawThreadID int64
		rawText     string
		userMsgID   int64
		callbackID  string
	)

	if u.Message != nil {
		rawChatID = u.Message.Chat.ID
		rawThreadID = u.Message.MessageThreadID
		rawText = u.Message.Text
		userMsgID = u.Message.MessageID
		if !tn.authorizedUser(u.Message.From.ID) {
			return
		}
	} else if u.CallbackQuery != nil {
		if u.CallbackQuery.Message != nil {
			rawChatID = u.CallbackQuery.Message.Chat.ID
			rawThreadID = u.CallbackQuery.Message.MessageThreadID
		} else {
			rawChatID = u.CallbackQuery.From.ID
		}
		rawText = u.CallbackQuery.Data
		callbackID = u.CallbackQuery.ID
		if !tn.authorizedUser(u.CallbackQuery.From.ID) {
			return
		}
	} else {
		return
	}

	if (tn.chatIDInt != 0 && rawChatID != tn.chatIDInt) || (tn.chatIDInt == 0 && strconv.FormatInt(rawChatID, 10) != tn.chatID) {
		now := time.Now()
		tn.unauthMu.Lock()
		shouldLog := tn.lastUnauthLog.IsZero() || now.Sub(tn.lastUnauthLog) >= 5*time.Second
		if shouldLog {
			tn.lastUnauthLog = now
		}
		tn.unauthMu.Unlock()
		if shouldLog {
			slog.Warn("Ignoring Telegram command from unauthorized chat", "chat_id", rawChatID)
		}
		devLog("Telegram message from unauthorized chat", "chat_id", rawChatID)
		return
	}

	cmd := parseCommand(rawText)
	if cmd == "" {
		if callbackID != "" {
			ackCtx, ackCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			_ = tn.answerCallbackQuery(ackCtx, callbackID, "")
			ackCancel()
		}
		return
	}

	if tn.notifThreadID != 0 && rawThreadID == tn.notifThreadID {
		slog.Debug("Ignoring Telegram command in notification topic", "cmd", cmd, "thread_id", rawThreadID)
		devLog("Telegram command in notification topic", "cmd", cmd, "thread_id", rawThreadID)
		if callbackID != "" {
			ackCtx, ackCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			_ = tn.answerCallbackQuery(ackCtx, callbackID, "⚠️ Perintah tidak dapat digunakan di topik notifikasi.")
			ackCancel()
		}
		return
	}

	if tn.commandThreadID != 0 && rawThreadID != tn.commandThreadID {
		slog.Debug("Ignoring Telegram command outside command topic", "cmd", cmd, "thread_id", rawThreadID, "expected", tn.commandThreadID)
		devLog("Telegram command outside command topic", "cmd", cmd, "thread_id", rawThreadID, "expected", tn.commandThreadID)
		if callbackID != "" {
			ackCtx, ackCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			_ = tn.answerCallbackQuery(ackCtx, callbackID, "⚠️ Perintah hanya dapat digunakan di topik perintah.")
			ackCancel()
		}
		return
	}

	targetThreadID := rawThreadID
	if targetThreadID == 0 && tn.commandThreadID != 0 {
		targetThreadID = tn.commandThreadID
	}

	if tn.rateLimiter != nil {
		allowed, warnAllowed := tn.rateLimiter.Allow(time.Now(), 5*time.Second)
		if !allowed {
			slog.Warn("Telegram command rate limited", "cmd", cmd)
			devLog("Telegram command rate limited", "chat_id", rawChatID, "cmd", cmd)
			if callbackID != "" {
				ackCtx, ackCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
				if warnAllowed {
					_ = tn.answerCallbackQuery(ackCtx, callbackID, "⏳ Terlalu banyak perintah. Harap tunggu.")
				} else {
					_ = tn.answerCallbackQuery(ackCtx, callbackID, "")
				}
				ackCancel()
			} else if warnAllowed {
				_ = tn.SendMessageToThread(ctx, "⏳ <b>Terlalu banyak perintah.</b> Harap tunggu beberapa detik.", targetThreadID)
			}
			if userMsgID > 0 {
				tn.deleteWg.Add(1)
				go func(mid int64) {
					defer tn.deleteWg.Done()
					delCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
					defer cancel()
					_ = tn.DeleteMessages(delCtx, []int64{mid})
				}(userMsgID)
			}
			return
		}
	}

	if callbackID != "" {
		ackCtx, ackCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		_ = tn.answerCallbackQuery(ackCtx, callbackID, "")
		ackCancel()
	}

	if userMsgID > 0 {
		tn.deleteWg.Add(1)
		go func(mid int64) {
			defer tn.deleteWg.Done()
			delCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			if err := tn.DeleteMessages(delCtx, []int64{mid}); err != nil {
				slog.Warn("Failed to delete Telegram user command message", "msg_id", mid, "error", err)
				devLog("Failed to delete Telegram user command message", "error", err)
			}
		}(userMsgID)
	}

	tn.deleteWg.Add(1)
	go func(threadID int64) {
		defer tn.deleteWg.Done()
		actionCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = tn.SendChatAction(actionCtx, "typing", threadID)
	}(targetThreadID)

	cmdStart := time.Now()
	cmdCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	cmdCtx = withDocumentSender(cmdCtx, func(sendCtx context.Context, filename string, content []byte, caption string) error {
		return tn.SendDocument(sendCtx, filename, content, caption, targetThreadID)
	})

	reply := handler(cmdCtx, cmd)
	cancel()
	var sendErr error
	if reply != "" {
		tn.markupMu.RLock()
		markup := tn.replyMarkup
		tn.markupMu.RUnlock()

		var toDelete []int64

		targetEditID := int64(0)
		if u.CallbackQuery != nil && u.CallbackQuery.Message != nil {
			targetEditID = u.CallbackQuery.Message.MessageID
		} else {
			tn.activeMu.Lock()
			targetEditID = tn.activeMsgID
			tn.activeMu.Unlock()
		}

		tn.activeMu.Lock()
		if targetEditID > 0 {
			toDelete = append(toDelete, tn.extraMsgIDs...)
			tn.extraMsgIDs = nil
			if tn.activeMsgID > 0 && tn.activeMsgID != targetEditID {
				toDelete = append(toDelete, tn.activeMsgID)
			}
		} else {
			if tn.activeMsgID > 0 {
				toDelete = append(toDelete, tn.activeMsgID)
				tn.activeMsgID = 0
			}
			toDelete = append(toDelete, tn.extraMsgIDs...)
			tn.extraMsgIDs = nil
		}
		tn.activeMu.Unlock()

		chunks := splitMessage(reply, maxTelegramMessageLen)
		edited := false

		if targetEditID > 0 && len(chunks) > 0 {
			editErr := tn.EditMessageText(ctx, targetEditID, chunks[0], markup)
			if editErr == nil {
				edited = true
				tn.activeMu.Lock()
				tn.activeMsgID = targetEditID
				tn.activeMu.Unlock()

				if len(chunks) > 1 {
					for _, chunk := range chunks[1:] {
						mid, err := tn.sendSingleMessage(ctx, chunk, nil, targetThreadID)
						if err != nil {
							sendErr = err
							break
						}
						if mid > 0 {
							tn.activeMu.Lock()
							tn.extraMsgIDs = append(tn.extraMsgIDs, mid)
							tn.activeMu.Unlock()
						}
					}
				}
			} else {
				slog.Warn("Failed to edit Telegram message, falling back to send", "msg_id", targetEditID, "error", editErr)
				toDelete = append(toDelete, targetEditID)
			}
		}

		if !edited {
			var newIDs []int64
			newIDs, sendErr = tn.SendMessageIDsWithMarkupToThread(ctx, reply, markup, targetThreadID)
			if sendErr != nil {
				slog.Error("Failed to reply to Telegram command", "cmd", cmd, "error", sendErr)
			} else if len(newIDs) > 0 {
				tn.activeMu.Lock()
				tn.activeMsgID = newIDs[0]
				if len(newIDs) > 1 {
					tn.extraMsgIDs = append(tn.extraMsgIDs, newIDs[1:]...)
				}
				tn.activeMu.Unlock()
			}
		}

		if len(toDelete) > 0 {
			tn.deleteWg.Add(1)
			go func(ids []int64) {
				defer tn.deleteWg.Done()
				delCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
				defer cancel()
				if err := tn.DeleteMessages(delCtx, ids); err != nil {
					slog.Warn("Failed to delete previous Telegram messages", "count", len(ids), "error", err)
					devLog("Failed to delete previous Telegram messages", "error", err)
				}
			}(toDelete)
		}
	}

	devLogTelegramCommand(rawChatID, cmd, time.Since(cmdStart), len(reply), sendErr)
}

func (tn *TelegramNotifier) StartCommandPoller(ctx context.Context, handler func(ctx context.Context, cmd string) string) {
	if tn.token == "" || tn.chatID == "" {
		return
	}
	slog.Info("Starting Telegram command poller")
	offset := tn.loadUpdateOffset()

	// Commands run on a single worker so long handlers never block getUpdates
	// while still executing in order.
	queue := make(chan tgUpdate, 16)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case u := <-queue:
				tn.processUpdate(ctx, u, handler)
			}
		}
	}()

	for {
		select {
		case <-ctx.Done():
			tn.deleteWg.Wait()
			return
		default:
		}

		updates, err := tn.fetchUpdates(ctx, offset)
		if err != nil {
			if ctx.Err() != nil {
				tn.deleteWg.Wait()
				return
			}
			slog.Warn("Telegram poller error", "error", err)
			timer := time.NewTimer(3 * time.Second)
			select {
			case <-ctx.Done():
				timer.Stop()
				tn.deleteWg.Wait()
				return
			case <-timer.C:
			}
			continue
		}

		for _, u := range updates {
			if u.UpdateID >= offset {
				offset = u.UpdateID + 1
			}
			select {
			case queue <- u:
			case <-ctx.Done():
				tn.deleteWg.Wait()
				return
			}
		}

		if err := tn.saveUpdateOffset(offset); err != nil {
			slog.Warn("Failed to persist Telegram update offset", "error", err)
		}
	}
}
