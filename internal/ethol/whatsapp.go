package ethol

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mdp/qrterminal/v3"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"
	_ "modernc.org/sqlite" // Pure-Go SQLite driver for whatsmeow session storage.
)

const (
	maxWhatsAppMessageLen = 3800
	maxTrackedWASentIDs   = 512
	waConnectWaitTimeout  = 15 * time.Second
)

// WhatsAppConfig configures a WhatsAppNotifier instance backed by whatsmeow.
type WhatsAppConfig struct {
	DBPath        string
	TargetJID     string
	Phone         string
	Prefix        string
	PrivacyMode   bool
	AllowAllChats bool
}

type waBackend interface {
	OwnIDs() (jid, lid types.JID)
	ResolvePN(ctx context.Context, jid types.JID) types.JID
	IsLoggedIn() bool
	WaitForConnection(timeout time.Duration) bool
	GenerateMessageID() types.MessageID
	SendMessage(ctx context.Context, to types.JID, msg *waE2E.Message, extra ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error)
	UploadDocument(ctx context.Context, data []byte) (whatsmeow.UploadResponse, error)
	GetGroupInfo(ctx context.Context, jid types.JID) (*types.GroupInfo, error)
	GetJoinedGroups(ctx context.Context) ([]*types.GroupInfo, error)
	SendTyping(ctx context.Context, to types.JID, composing bool)
	ConnectAndPair(ctx context.Context, phone string, qrOut io.Writer) error
	AddEventHandler(handler func(evt any))
	ResetSession(ctx context.Context) error
	Disconnect()
}

type whatsmeowBackend struct {
	mu        sync.RWMutex
	client    *whatsmeow.Client
	container *sqlstore.Container
	proxyURL  string
	handlers  []func(evt any)
}

func newWhatsmeowClient(ctx context.Context, container *sqlstore.Container, proxyURL string) (*whatsmeow.Client, error) {
	deviceStore, err := container.GetFirstDevice(ctx)
	if err != nil {
		return nil, fmt.Errorf("load whatsapp device store: %w", err)
	}
	cli := whatsmeow.NewClient(deviceStore, &waSlogLogger{module: "client"})
	cli.EnableAutoReconnect = true
	cli.InitialAutoReconnect = true
	cli.AutoTrustIdentity = true
	if proxyURL != "" {
		if err := cli.SetProxyAddress(proxyURL); err != nil {
			slog.Warn("Failed to configure WhatsApp proxy URL", "error", err)
		}
	}
	return cli, nil
}

func (b *whatsmeowBackend) currentClient() *whatsmeow.Client {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.client
}

func (b *whatsmeowBackend) OwnIDs() (types.JID, types.JID) {
	cli := b.currentClient()
	if cli == nil || cli.Store == nil {
		return types.EmptyJID, types.EmptyJID
	}
	return cli.Store.GetJID(), cli.Store.GetLID()
}

func (b *whatsmeowBackend) ResolvePN(ctx context.Context, jid types.JID) types.JID {
	cli := b.currentClient()
	if cli == nil || cli.Store == nil || cli.Store.LIDs == nil || jid.IsEmpty() {
		return types.EmptyJID
	}
	pn, err := cli.Store.LIDs.GetPNForLID(ctx, jid.ToNonAD())
	if err != nil {
		return types.EmptyJID
	}
	return pn.ToNonAD()
}

func (b *whatsmeowBackend) IsLoggedIn() bool {
	cli := b.currentClient()
	return cli != nil && cli.Store != nil && cli.Store.ID != nil
}

func (b *whatsmeowBackend) WaitForConnection(timeout time.Duration) bool {
	cli := b.currentClient()
	return cli != nil && cli.WaitForConnection(timeout)
}

func (b *whatsmeowBackend) GenerateMessageID() types.MessageID {
	return b.currentClient().GenerateMessageID()
}

func (b *whatsmeowBackend) SendMessage(ctx context.Context, to types.JID, msg *waE2E.Message, extra ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
	return b.currentClient().SendMessage(ctx, to, msg, extra...)
}

func (b *whatsmeowBackend) UploadDocument(ctx context.Context, data []byte) (whatsmeow.UploadResponse, error) {
	return b.currentClient().Upload(ctx, data, whatsmeow.MediaDocument)
}

func (b *whatsmeowBackend) GetGroupInfo(ctx context.Context, jid types.JID) (*types.GroupInfo, error) {
	return b.currentClient().GetGroupInfo(ctx, jid)
}

func (b *whatsmeowBackend) GetJoinedGroups(ctx context.Context) ([]*types.GroupInfo, error) {
	return b.currentClient().GetJoinedGroups(ctx)
}

func (b *whatsmeowBackend) SendTyping(ctx context.Context, to types.JID, composing bool) {
	cli := b.currentClient()
	if cli == nil {
		return
	}
	state := types.ChatPresencePaused
	if composing {
		state = types.ChatPresenceComposing
	}
	if err := cli.SendChatPresence(ctx, to, state, types.ChatPresenceMediaText); err != nil {
		slog.Debug("Failed to update WhatsApp chat presence", "chat", to.String(), "error", err)
	}
}

func (b *whatsmeowBackend) ConnectAndPair(ctx context.Context, phone string, qrOut io.Writer) error {
	cli := b.currentClient()
	if cli == nil {
		return errors.New("whatsapp client unavailable")
	}
	if cli.Store.ID != nil {
		return cli.Connect()
	}

	qrChan, err := cli.GetQRChannel(ctx)
	if err != nil {
		return fmt.Errorf("create QR channel: %w", err)
	}
	if err := cli.Connect(); err != nil {
		return fmt.Errorf("connect whatsapp websocket: %w", err)
	}

	pairRequested := false
	for item := range qrChan {
		switch item.Event {
		case "code":
			if phone != "" && !pairRequested {
				pairRequested = true
				code, pairErr := cli.PairPhone(ctx, phone, true, whatsmeow.PairClientChrome, "Chrome (Linux)")
				if pairErr == nil {
					slog.Info("WhatsApp pairing code ready; link via WhatsApp > Linked Devices > Link with phone number")
					_, _ = fmt.Fprintf(qrOut, "\n=== WhatsApp Pairing Code: %s ===\n\n", code)
					continue
				}
				slog.Warn("WhatsApp phone pairing failed, falling back to QR code", "error", pairErr)
			}
			slog.Info("WhatsApp QR code ready; scan via WhatsApp > Linked Devices > Link a Device")
			qrterminal.GenerateHalfBlock(item.Code, qrterminal.L, qrOut)
		case whatsmeow.QRChannelSuccess.Event:
			slog.Info("WhatsApp device paired successfully")
			return nil
		case whatsmeow.QRChannelTimeout.Event:
			return errors.New("whatsapp QR pairing timed out")
		default:
			if item.Error != nil {
				return fmt.Errorf("whatsapp pairing error: %w", item.Error)
			}
			return fmt.Errorf("whatsapp pairing stopped: %s", item.Event)
		}
	}
	return nil
}

func (b *whatsmeowBackend) AddEventHandler(handler func(evt any)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.handlers = append(b.handlers, handler)
	if b.client != nil {
		b.client.AddEventHandler(handler)
	}
}

func (b *whatsmeowBackend) ResetSession(ctx context.Context) error {
	b.mu.Lock()
	old := b.client
	container := b.container
	proxyURL := b.proxyURL
	handlers := make([]func(evt any), len(b.handlers))
	copy(handlers, b.handlers)
	b.mu.Unlock()

	if old != nil {
		old.Disconnect()
		timer := time.NewTimer(250 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
		if old.Store != nil && old.Store.ID != nil && !old.Store.Deleted {
			_ = old.Store.Delete(ctx)
		}
	}
	if container == nil {
		return errors.New("whatsapp sqlite container unavailable")
	}

	cli, err := newWhatsmeowClient(ctx, container, proxyURL)
	if err != nil {
		return err
	}
	for _, h := range handlers {
		cli.AddEventHandler(h)
	}

	b.mu.Lock()
	b.client = cli
	b.mu.Unlock()
	return nil
}

func (b *whatsmeowBackend) Disconnect() {
	if cli := b.currentClient(); cli != nil {
		cli.Disconnect()
	}
}

type waSlogLogger struct {
	module string
}

func (l *waSlogLogger) Warnf(msg string, args ...any) {
	slog.Warn("whatsmeow", "module", l.module, "msg", fmt.Sprintf(msg, args...))
}

func (l *waSlogLogger) Errorf(msg string, args ...any) {
	slog.Error("whatsmeow", "module", l.module, "msg", fmt.Sprintf(msg, args...))
}

func (l *waSlogLogger) Infof(msg string, args ...any) {
	slog.Debug("whatsmeow", "module", l.module, "msg", fmt.Sprintf(msg, args...))
}

func (l *waSlogLogger) Debugf(msg string, args ...any) {
	if slog.Default().Enabled(context.Background(), slog.LevelDebug) {
		slog.Debug("whatsmeow", "module", l.module, "msg", fmt.Sprintf(msg, args...))
	}
}

func (l *waSlogLogger) Sub(module string) waLog.Logger {
	sub := module
	if l.module != "" && module != "" {
		sub = l.module + "/" + module
	}
	return &waSlogLogger{module: sub}
}

// WhatsAppNotifier implements Notifier and handles incoming WhatsApp commands
// using a multi-device whatsmeow session persisted in SQLite.
type WhatsAppNotifier struct {
	backend       waBackend
	container     *sqlstore.Container
	targetRaw     string
	targetJID     types.JID
	phone         string
	prefix        string
	privacyMode   bool
	allowAllChats bool
	qrOut         io.Writer
	allowedUsers  map[string]struct{}
	rateMu        sync.Mutex
	rateLimiters  map[string]*chatRateLimiter
	startedAt     time.Time

	sentMu    sync.Mutex
	sentIDs   map[types.MessageID]struct{}
	sentOrder []types.MessageID

	groupsLogged atomic.Bool
	relinkCh     chan struct{}
}

// NewWhatsAppNotifier initializes SQLite session storage and creates a
// WhatsApp client ready to connect via Start.
func NewWhatsAppNotifier(ctx context.Context, cfg WhatsAppConfig) (*WhatsAppNotifier, error) {
	if strings.TrimSpace(cfg.DBPath) == "" {
		return nil, errors.New("whatsapp database path is required")
	}
	if dir := filepath.Dir(cfg.DBPath); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return nil, fmt.Errorf("create whatsapp db directory: %w", err)
		}
	}

	dsn := "file:" + filepath.ToSlash(cfg.DBPath) + "?_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)"
	container, err := sqlstore.New(ctx, "sqlite", dsn, &waSlogLogger{module: "db"})
	if err != nil {
		return nil, fmt.Errorf("open whatsapp sqlite store: %w", err)
	}

	proxyURL := firstNonEmptyEnv("HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy")
	cli, err := newWhatsmeowClient(ctx, container, proxyURL)
	if err != nil {
		_ = container.Close()
		return nil, err
	}

	backend := &whatsmeowBackend{
		client:    cli,
		container: container,
		proxyURL:  proxyURL,
	}
	wn, err := newWhatsAppNotifierWithBackend(backend, cfg)
	if err != nil {
		_ = container.Close()
		return nil, err
	}
	wn.container = container
	return wn, nil
}

func newWhatsAppNotifierWithBackend(backend waBackend, cfg WhatsAppConfig) (*WhatsAppNotifier, error) {
	prefix := strings.TrimSpace(cfg.Prefix)
	if prefix == "" {
		prefix = "!"
	}
	targetRaw := strings.TrimSpace(cfg.TargetJID)
	if targetRaw == "" {
		targetRaw = "self"
	}

	var parsedTarget types.JID
	if !strings.EqualFold(targetRaw, "self") {
		var err error
		parsedTarget, err = parseWhatsAppJID(targetRaw)
		if err != nil {
			return nil, fmt.Errorf("invalid whatsapp target %q: %w", targetRaw, err)
		}
	}

	return &WhatsAppNotifier{
		backend:       backend,
		targetRaw:     targetRaw,
		targetJID:     parsedTarget,
		phone:         cfg.Phone,
		prefix:        prefix,
		privacyMode:   cfg.PrivacyMode,
		allowAllChats: cfg.AllowAllChats,
		qrOut:         os.Stdout,
		rateLimiters:  make(map[string]*chatRateLimiter),
		startedAt:     time.Now(),
		sentIDs:       make(map[types.MessageID]struct{}, maxTrackedWASentIDs),
		sentOrder:     make([]types.MessageID, 0, maxTrackedWASentIDs),
		relinkCh:      make(chan struct{}, 1),
	}, nil
}

// Close disconnects the WhatsApp client and closes its SQLite session store.
func (wn *WhatsAppNotifier) Close() error {
	if wn == nil {
		return nil
	}
	if wn.backend != nil {
		wn.backend.Disconnect()
	}
	if wn.container != nil {
		return wn.container.Close()
	}
	return nil
}

// SetAllowedUsers restricts incoming commands to the configured phone numbers
// or WhatsApp JIDs. Empty clears the restriction.
func (wn *WhatsAppNotifier) SetAllowedUsers(users []string) {
	if wn == nil {
		return
	}
	if len(users) == 0 {
		wn.allowedUsers = nil
		return
	}
	allowed := make(map[string]struct{}, len(users))
	for _, u := range users {
		trimmed := strings.TrimSpace(u)
		if trimmed == "" {
			continue
		}
		if jid, err := parseWhatsAppJID(trimmed); err == nil {
			allowed[jid.ToNonAD().String()] = struct{}{}
			continue
		}
		allowed[trimmed] = struct{}{}
	}
	wn.allowedUsers = allowed
}

func (wn *WhatsAppNotifier) resolveTargetJID() (types.JID, error) {
	if !strings.EqualFold(wn.targetRaw, "self") {
		return wn.targetJID, nil
	}
	ownID, _ := wn.backend.OwnIDs()
	if ownID.IsEmpty() {
		return types.EmptyJID, errors.New("whatsapp self JID unavailable before device pairing")
	}
	return ownID.ToNonAD(), nil
}

func (wn *WhatsAppNotifier) rememberSentID(id types.MessageID) {
	if id == "" {
		return
	}
	wn.sentMu.Lock()
	defer wn.sentMu.Unlock()
	if _, exists := wn.sentIDs[id]; exists {
		return
	}
	if len(wn.sentOrder) >= maxTrackedWASentIDs {
		oldest := wn.sentOrder[0]
		delete(wn.sentIDs, oldest)
		wn.sentOrder = wn.sentOrder[1:]
	}
	wn.sentIDs[id] = struct{}{}
	wn.sentOrder = append(wn.sentOrder, id)
}

func (wn *WhatsAppNotifier) isSentID(id types.MessageID) bool {
	wn.sentMu.Lock()
	defer wn.sentMu.Unlock()
	_, ok := wn.sentIDs[id]
	return ok
}

// SendMessage converts Telegram-flavored HTML into WhatsApp formatting and sends
// the text to the configured target chat or group.
func (wn *WhatsAppNotifier) SendMessage(ctx context.Context, text string) error {
	if wn == nil || wn.backend == nil {
		return nil
	}
	return wn.sendFormattedMessage(ctx, text, nil)
}

func (wn *WhatsAppNotifier) sendFormattedMessage(ctx context.Context, rawHTML string, mentions []string) error {
	md := htmlToWhatsAppMarkdown(rawHTML)
	if !wn.backend.IsLoggedIn() {
		return errors.New("whatsapp device is not linked yet")
	}
	if !wn.backend.WaitForConnection(waConnectWaitTimeout) {
		return errors.New("whatsapp connection not ready")
	}
	target, err := wn.resolveTargetJID()
	if err != nil {
		return err
	}
	return wn.sendMarkdownChunks(ctx, target, md, mentions)
}

func (wn *WhatsAppNotifier) sendMarkdownChunks(ctx context.Context, to types.JID, md string, mentions []string) error {
	for i, chunk := range splitMessage(md, maxWhatsAppMessageLen) {
		var chunkMentions []string
		if i == 0 && len(mentions) > 0 {
			chunkMentions = mentions
		}
		if err := wn.sendRawText(ctx, to, chunk, chunkMentions); err != nil {
			return err
		}
	}
	return nil
}

func (wn *WhatsAppNotifier) sendRawText(ctx context.Context, to types.JID, text string, mentions []string) error {
	msgID := wn.backend.GenerateMessageID()
	wn.rememberSentID(msgID)

	var msg *waE2E.Message
	if len(mentions) > 0 {
		msg = &waE2E.Message{
			ExtendedTextMessage: &waE2E.ExtendedTextMessage{
				Text:        proto.String(text),
				ContextInfo: &waE2E.ContextInfo{MentionedJID: mentions},
			},
		}
	} else {
		msg = &waE2E.Message{
			Conversation: proto.String(text),
		}
	}

	_, err := wn.backend.SendMessage(ctx, to, msg, whatsmeow.SendRequestExtra{ID: msgID})
	if err != nil {
		return fmt.Errorf("whatsapp send message: %w", err)
	}
	return nil
}

// SendCommandDocument uploads an exported file (such as CSV) as a WhatsApp document.
func (wn *WhatsAppNotifier) SendCommandDocument(ctx context.Context, filename string, content []byte, caption string) error {
	if wn == nil || wn.backend == nil {
		return nil
	}
	target, err := wn.resolveTargetJID()
	if err != nil {
		return err
	}
	return wn.sendDocumentTo(ctx, target, filename, content, caption)
}

func (wn *WhatsAppNotifier) sendDocumentTo(ctx context.Context, to types.JID, filename string, content []byte, caption string) error {
	if !wn.backend.IsLoggedIn() {
		return errors.New("whatsapp device is not linked yet")
	}
	if !wn.backend.WaitForConnection(waConnectWaitTimeout) {
		return errors.New("whatsapp connection not ready")
	}
	resp, err := wn.backend.UploadDocument(ctx, content)
	if err != nil {
		return fmt.Errorf("whatsapp upload document: %w", err)
	}

	mimeType := mime.TypeByExtension(filepath.Ext(filename))
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}

	msgID := wn.backend.GenerateMessageID()
	wn.rememberSentID(msgID)

	docMsg := &waE2E.DocumentMessage{
		URL:           &resp.URL,
		DirectPath:    &resp.DirectPath,
		MediaKey:      resp.MediaKey,
		FileEncSHA256: resp.FileEncSHA256,
		FileSHA256:    resp.FileSHA256,
		FileLength:    &resp.FileLength,
		FileName:      proto.String(filename),
		Title:         proto.String(filename),
		Mimetype:      proto.String(mimeType),
	}
	if caption != "" {
		docMsg.Caption = proto.String(htmlToWhatsAppMarkdown(caption))
	}

	if _, err := wn.backend.SendMessage(ctx, to, &waE2E.Message{DocumentMessage: docMsg}, whatsmeow.SendRequestExtra{ID: msgID}); err != nil {
		return fmt.Errorf("whatsapp send document: %w", err)
	}
	return nil
}

// NotifyPresenceSuccess dispatches either a privacy-safe group tag-all alert
// or a full personal confirmation depending on WHATSAPP_PRIVACY_MODE.
func (wn *WhatsAppNotifier) NotifyPresenceSuccess(ctx context.Context, mkName, dosen, key, respMsg string) error {
	if wn == nil || wn.backend == nil {
		return nil
	}
	if !wn.privacyMode {
		return wn.SendMessage(ctx, formatPresenceSuccessHTML(mkName, dosen, key, respMsg))
	}

	if !wn.backend.IsLoggedIn() {
		return errors.New("whatsapp device is not linked yet")
	}
	if !wn.backend.WaitForConnection(waConnectWaitTimeout) {
		return errors.New("whatsapp connection not ready")
	}
	target, err := wn.resolveTargetJID()
	if err != nil {
		return err
	}

	var (
		mentionToken string
		mentions     []string
	)
	if target.Server == types.GroupServer {
		mentionToken = "@all"
		mentions = wn.collectGroupMentionJIDs(ctx, target)
	}

	msg := formatPrivacyPresenceActiveHTML(mentionToken, mkName, dosen)
	return wn.sendMarkdownChunks(ctx, target, htmlToWhatsAppMarkdown(msg), mentions)
}

func (wn *WhatsAppNotifier) collectGroupMentionJIDs(ctx context.Context, groupJID types.JID) []string {
	info, err := wn.backend.GetGroupInfo(ctx, groupJID)
	if err != nil {
		slog.Warn("Failed to fetch WhatsApp group participants for tag-all", "group", groupJID.String(), "error", err)
		return nil
	}
	ownID, ownLID := wn.backend.OwnIDs()
	ownIDStr := ownID.ToNonAD().String()
	ownLIDStr := ownLID.ToNonAD().String()

	seen := make(map[string]struct{}, len(info.Participants))
	mentions := make([]string, 0, len(info.Participants))
	for _, p := range info.Participants {
		jidStr := p.JID.ToNonAD().String()
		if jidStr == "" || (ownIDStr != "" && jidStr == ownIDStr) || (ownLIDStr != "" && jidStr == ownLIDStr) {
			continue
		}
		if _, ok := seen[jidStr]; ok {
			continue
		}
		seen[jidStr] = struct{}{}
		mentions = append(mentions, jidStr)
	}
	return mentions
}

// NotifyServerError sends an error notice when ETHOL reaches outage state.
func (wn *WhatsAppNotifier) NotifyServerError(ctx context.Context, err error) error {
	return wn.SendMessage(ctx, formatServerErrorHTML(err))
}

// NotifyServerRecovery sends a recovery notice when ETHOL is reachable again.
func (wn *WhatsAppNotifier) NotifyServerRecovery(ctx context.Context) error {
	return wn.SendMessage(ctx, formatServerRecoveryHTML())
}

// NotifyAuthFailure sends a session expiration alert.
func (wn *WhatsAppNotifier) NotifyAuthFailure(ctx context.Context, err error) error {
	if wn == nil || wn.backend == nil {
		return nil
	}
	raw := formatAuthFailureHTML(err)
	if wn.privacyMode {
		return wn.sendFormattedMessage(ctx, rewriteCommandPrefix(raw, wn.prefix), nil)
	}
	return wn.SendMessage(ctx, raw)
}

// NotifyStartup sends an active banner respecting privacy mode.
func (wn *WhatsAppNotifier) NotifyStartup(ctx context.Context, info StartupInfo) error {
	if wn == nil || wn.backend == nil {
		return nil
	}
	if wn.privacyMode {
		return wn.SendMessage(ctx, formatPrivacyStartupHTML(info, "WhatsApp Bot"))
	}
	return wn.SendMessage(ctx, formatStartupHTML(info, "[WhatsApp]"))
}

// Start registers the incoming command handler and maintains the WhatsApp
// connection (pairing via QR or phone code when unlinked) until ctx cancels.
func (wn *WhatsAppNotifier) Start(ctx context.Context, handler func(ctx context.Context, cmd string) string) {
	if wn == nil || wn.backend == nil || handler == nil {
		return
	}

	wn.backend.AddEventHandler(func(rawEvt any) {
		wn.handleEvent(ctx, rawEvt, handler)
	})

	qrOut := wn.qrOut
	if qrOut == nil {
		qrOut = os.Stdout
	}

	for {
		if ctx.Err() != nil {
			return
		}
		if err := wn.backend.ConnectAndPair(ctx, wn.phone, qrOut); err != nil {
			slog.Warn("WhatsApp connection loop error", "error", err)
			timer := time.NewTimer(5 * time.Second)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-wn.relinkCh:
			if err := wn.backend.ResetSession(ctx); err != nil {
				slog.Warn("Failed to reset WhatsApp session for re-linking", "error", err)
			}
			wn.groupsLogged.Store(false)
			select {
			case <-wn.relinkCh:
			default:
			}
		}
	}
}

func (wn *WhatsAppNotifier) handleEvent(ctx context.Context, rawEvt any, handler func(ctx context.Context, cmd string) string) {
	switch evt := rawEvt.(type) {
	case *events.Connected:
		ownID, ownLID := wn.backend.OwnIDs()
		slog.Info("WhatsApp connected",
			"jid", ownID.ToNonAD().String(),
			"lid", ownLID.ToNonAD().String(),
			"target", wn.targetRaw,
			"privacy_mode", wn.privacyMode,
		)
		if wn.groupsLogged.CompareAndSwap(false, true) {
			wn.logJoinedGroups(ctx)
		}
	case *events.LoggedOut:
		slog.Warn("WhatsApp session logged out; resetting session to generate new QR code", "reason", evt.Reason)
		if wn.relinkCh != nil {
			select {
			case wn.relinkCh <- struct{}{}:
			default:
			}
		}
	case *events.Message:
		wn.handleIncomingMessage(ctx, evt, handler)
	}
}

func (wn *WhatsAppNotifier) logJoinedGroups(ctx context.Context) {
	groups, err := wn.backend.GetJoinedGroups(ctx)
	if err != nil {
		slog.Debug("Failed to list joined WhatsApp groups", "error", err)
		return
	}
	for _, g := range groups {
		if strings.EqualFold(wn.targetRaw, "self") {
			slog.Info("WhatsApp joined group available", "name", g.Name, "jid", g.JID.String())
		} else {
			slog.Debug("WhatsApp joined group", "name", g.Name, "jid", g.JID.String())
		}
	}
}

func (wn *WhatsAppNotifier) handleIncomingMessage(ctx context.Context, evt *events.Message, handler func(ctx context.Context, cmd string) string) {
	if evt == nil || evt.Message == nil {
		return
	}
	if evt.Info.Chat.Server == types.BroadcastServer || evt.Info.Chat.Server == types.NewsletterServer {
		return
	}
	if wn.isSentID(evt.Info.ID) {
		return
	}
	if !evt.Info.Timestamp.IsZero() && evt.Info.Timestamp.Before(wn.startedAt.Add(-5*time.Second)) {
		slog.Debug("WhatsApp message skipped: older than startup", "id", evt.Info.ID, "ts", evt.Info.Timestamp)
		return
	}

	ownID, ownLID := wn.backend.OwnIDs()
	if !wn.allowAllChats {
		target, err := wn.resolveTargetJID()
		if err == nil && !wn.matchesTargetChat(ctx, evt.Info, target, ownLID) {
			slog.Debug("WhatsApp message skipped: chat mismatch",
				"chat", evt.Info.Chat.String(),
				"sender", evt.Info.Sender.String(),
				"sender_alt", evt.Info.SenderAlt.String(),
				"recipient_alt", evt.Info.RecipientAlt.String(),
				"from_me", evt.Info.IsFromMe,
				"target", target.String(),
				"own_lid", ownLID.String(),
			)
			return
		}
	}

	if !wn.isAllowedSender(ctx, evt.Info) {
		slog.Debug("WhatsApp message skipped: unauthorized sender", "sender", evt.Info.Sender.String(), "sender_alt", evt.Info.SenderAlt.String())
		return
	}

	text, mentionedJIDs := extractWhatsAppMessageText(evt.Message)
	if strings.TrimSpace(text) == "" {
		slog.Debug("WhatsApp message skipped: empty text", "chat", evt.Info.Chat.String(), "id", evt.Info.ID)
		return
	}

	var botUsers []string
	var mentionedByContext bool
	for _, u := range []types.JID{ownID, ownLID} {
		nonAD := u.ToNonAD()
		if nonAD.IsEmpty() {
			continue
		}
		botUsers = append(botUsers, nonAD.User)
		nonADStr := nonAD.String()
		for _, m := range mentionedJIDs {
			if m == nonADStr {
				mentionedByContext = true
			}
		}
	}

	cmd := parseWhatsAppCommand(text, wn.prefix, botUsers, mentionedByContext)
	if cmd == "" {
		return
	}

	replyTo := evt.Info.Chat.ToNonAD()
	if allowed, shouldWarn := wn.allowCommand(replyTo.String()); !allowed {
		if shouldWarn {
			slog.Warn("WhatsApp command rate limit exceeded", "chat", replyTo.String(), "cmd", cmd)
		}
		return
	}

	slog.Info("WhatsApp command received", "cmd", cmd, "chat", replyTo.String(), "sender", evt.Info.Sender.String())
	wn.backend.SendTyping(ctx, replyTo, true)
	defer wn.backend.SendTyping(ctx, replyTo, false)

	cmdCtx := withDocumentSender(ctx, func(c context.Context, filename string, content []byte, caption string) error {
		return wn.sendDocumentTo(c, replyTo, filename, content, caption)
	})
	if wn.privacyMode {
		cmdCtx = withPrivacyMode(cmdCtx)
	}

	start := time.Now()
	reply := handler(cmdCtx, cmd)
	dur := time.Since(start)
	if reply == "" {
		devLogWhatsAppCommand(replyTo.String(), cmd, dur, 0, nil)
		return
	}

	formatted := formatWhatsAppCommandReply(reply, wn.prefix)
	err := wn.sendMarkdownChunks(ctx, replyTo, formatted, nil)
	devLogWhatsAppCommand(replyTo.String(), cmd, dur, len(formatted), err)
	if err != nil {
		slog.Warn("Failed to send WhatsApp command reply", "cmd", cmd, "chat", replyTo.String(), "error", err)
		return
	}
	slog.Info("WhatsApp command reply sent", "cmd", cmd, "chat", replyTo.String(), "duration", dur.Round(time.Millisecond))
}

func (wn *WhatsAppNotifier) allowCommand(chatKey string) (bool, bool) {
	wn.rateMu.Lock()
	defer wn.rateMu.Unlock()
	if wn.rateLimiters == nil {
		wn.rateLimiters = make(map[string]*chatRateLimiter)
	}
	rl, ok := wn.rateLimiters[chatKey]
	if !ok {
		if len(wn.rateLimiters) >= 256 {
			clear(wn.rateLimiters)
		}
		rl = newChatRateLimiter(5, 1)
		wn.rateLimiters[chatKey] = rl
	}
	return rl.Allow(time.Now(), 10*time.Second)
}

func (wn *WhatsAppNotifier) matchesTargetChat(ctx context.Context, info types.MessageInfo, target, ownLID types.JID) bool {
	if target.IsEmpty() {
		return true
	}
	targetNonAD := target.ToNonAD()
	ownLIDNonAD := ownLID.ToNonAD()
	selfMode := strings.EqualFold(wn.targetRaw, "self")

	matchesJID := func(candidate types.JID) bool {
		if candidate.IsEmpty() {
			return false
		}
		c := candidate.ToNonAD()
		if c == targetNonAD || (selfMode && !ownLIDNonAD.IsEmpty() && c == ownLIDNonAD) {
			return true
		}
		if c.Server == types.HiddenUserServer {
			if pn := wn.backend.ResolvePN(ctx, c); !pn.IsEmpty() && pn.ToNonAD() == targetNonAD {
				return true
			}
		}
		return false
	}

	if matchesJID(info.Chat) {
		return true
	}
	if !info.IsGroup && (matchesJID(info.SenderAlt) || matchesJID(info.RecipientAlt)) {
		return true
	}
	if info.IsFromMe && info.DeviceSentMeta != nil && info.DeviceSentMeta.DestinationJID != "" {
		if destJID, err := types.ParseJID(info.DeviceSentMeta.DestinationJID); err == nil && matchesJID(destJID) {
			return true
		}
	}
	return false
}

func (wn *WhatsAppNotifier) isAllowedSender(ctx context.Context, info types.MessageInfo) bool {
	if len(wn.allowedUsers) == 0 {
		return true
	}
	for _, candidate := range []types.JID{info.Sender, info.SenderAlt} {
		if candidate.IsEmpty() {
			continue
		}
		nonAD := candidate.ToNonAD()
		if _, ok := wn.allowedUsers[nonAD.String()]; ok {
			return true
		}
		if nonAD.Server == types.HiddenUserServer {
			if pn := wn.backend.ResolvePN(ctx, nonAD); !pn.IsEmpty() {
				if _, ok := wn.allowedUsers[pn.ToNonAD().String()]; ok {
					return true
				}
			}
		}
	}
	return false
}

func extractWhatsAppMessageText(msg *waE2E.Message) (string, []string) {
	if msg == nil {
		return "", nil
	}
	if conv := msg.GetConversation(); conv != "" {
		return conv, nil
	}
	if ext := msg.GetExtendedTextMessage(); ext != nil {
		return ext.GetText(), ext.GetContextInfo().GetMentionedJID()
	}
	if img := msg.GetImageMessage(); img != nil {
		return img.GetCaption(), img.GetContextInfo().GetMentionedJID()
	}
	if doc := msg.GetDocumentMessage(); doc != nil {
		return doc.GetCaption(), doc.GetContextInfo().GetMentionedJID()
	}
	return "", nil
}

func parseWhatsAppCommand(content, prefix string, botUsers []string, mentionedByContext bool) string {
	text := strings.TrimSpace(content)
	if text == "" {
		return ""
	}

	mentioned := false
	for _, user := range botUsers {
		if user == "" {
			continue
		}
		mention := "@" + user
		if strings.HasPrefix(text, mention) {
			rest := text[len(mention):]
			if rest == "" || rest[0] == ' ' || rest[0] == '\t' || rest[0] == '\n' || rest[0] == '\r' {
				mentioned = true
				text = strings.TrimSpace(rest)
				break
			}
		}
	}
	if !mentioned && mentionedByContext {
		mentioned = true
	}

	return parsePrefixedCommand(text, prefix, mentioned)
}

func formatWhatsAppCommandReply(rawHTML, prefix string) string {
	return rewriteCommandPrefix(htmlToWhatsAppMarkdown(rawHTML), prefix)
}

// htmlToWhatsAppMarkdown converts ETHOL's Telegram-flavored HTML subset into
// WhatsApp formatting (*bold*, _italic_, `code`, ```pre```, > quote, and readable URLs).
func htmlToWhatsAppMarkdown(raw string) string {
	return htmlToChatMarkdown(raw, "*", "_", false)
}

func normalizeWhatsAppDigits(raw string) (string, error) {
	var b strings.Builder
	for _, r := range strings.TrimSpace(raw) {
		switch {
		case r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == '+' || r == '-' || r == ' ' || r == '(' || r == ')':
		default:
			return "", fmt.Errorf("unexpected character %q in phone number", r)
		}
	}
	digits := b.String()
	if strings.HasPrefix(digits, "0") && len(digits) >= 8 {
		digits = "62" + digits[1:]
	}
	if len(digits) < 7 || len(digits) > 15 {
		return "", fmt.Errorf("phone number must have 7 to 15 digits, got %d", len(digits))
	}
	return digits, nil
}

func parseWhatsAppJID(raw string) (types.JID, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return types.EmptyJID, errors.New("empty WhatsApp JID")
	}
	if strings.Contains(trimmed, "@") {
		jid, err := types.ParseJID(trimmed)
		if err != nil {
			return types.EmptyJID, err
		}
		if jid.User == "" || jid.Server == "" {
			return types.EmptyJID, errors.New("JID must include user and server")
		}
		if jid.Server == types.LegacyUserServer {
			jid.Server = types.DefaultUserServer
		}
		switch jid.Server {
		case types.DefaultUserServer, types.GroupServer, types.HiddenUserServer:
			return jid.ToNonAD(), nil
		default:
			return types.EmptyJID, fmt.Errorf("unsupported WhatsApp JID server %q", jid.Server)
		}
	}
	digits, err := normalizeWhatsAppDigits(trimmed)
	if err != nil {
		return types.EmptyJID, err
	}
	return types.NewJID(digits, types.DefaultUserServer), nil
}

func firstNonEmptyEnv(keys ...string) string {
	for _, key := range keys {
		if val := strings.TrimSpace(os.Getenv(key)); val != "" {
			return val
		}
	}
	return ""
}
