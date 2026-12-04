package ethol

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"mime/multipart"
	"net"
	"net/http"
	"net/textproto"
	"net/url"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/net/html"
	"golang.org/x/net/websocket"
)

const (
	defaultDiscordAPIBase = "https://discord.com/api/v10"
	discordUserAgent      = "DiscordBot (https://github.com/repinger/ethold, 1.0)"
	maxDiscordMessageLen  = 1950

	discordIntentGuilds         = 1 << 0
	discordIntentGuildMessages  = 1 << 9
	discordIntentDirectMessages = 1 << 12
	discordIntentMessageContent = 1 << 15
	discordDefaultIntents       = discordIntentGuilds | discordIntentGuildMessages | discordIntentDirectMessages | discordIntentMessageContent

	discordOpDispatch            = 0
	discordOpHeartbeat           = 1
	discordOpIdentify            = 2
	discordOpResume              = 6
	discordOpReconnect           = 7
	discordOpInvalidSession      = 9
	discordOpHello               = 10
	discordOpHeartbeatAck        = 11
	discordCommandTimeout        = 45 * time.Second
	discordGatewayReconnectBase  = 2 * time.Second
	discordGatewayReconnectMax   = 30 * time.Second
	discordTokenRedactedReplacer = "[REDACTED]"
)

// DiscordNotifier sends ETHOL alerts via Discord REST API and listens for
// prefix, mention, and alias commands over the Discord Gateway WebSocket.
type DiscordNotifier struct {
	client     *http.Client
	apiBaseURL string
	gatewayURL string
	token      string
	channelID  string
	prefix     string

	rateLimiter   *chatRateLimiter
	unauthMu      sync.Mutex
	lastUnauthLog time.Time

	authMu       sync.RWMutex
	allowedUsers map[string]struct{}

	stateMu   sync.RWMutex
	botUserID string
	sessionID string
	resumeURL string

	seq         atomic.Int64
	ackReceived atomic.Bool
	wg          sync.WaitGroup
}

func NewDiscordNotifier(client *http.Client, apiBaseURL, gatewayURL, token, channelID, prefix string) *DiscordNotifier {
	if apiBaseURL == "" {
		apiBaseURL = defaultDiscordAPIBase
	}
	prefix = strings.TrimSpace(prefix)
	if prefix == "" {
		prefix = "!"
	}
	return &DiscordNotifier{
		client:       client,
		apiBaseURL:   strings.TrimRight(apiBaseURL, "/"),
		gatewayURL:   strings.TrimRight(gatewayURL, "/"),
		token:        token,
		channelID:    strings.TrimSpace(channelID),
		prefix:       prefix,
		rateLimiter:  newChatRateLimiter(3, 1.0),
		allowedUsers: make(map[string]struct{}),
	}
}

func (dn *DiscordNotifier) SetAllowedUsers(ids []string) {
	dn.authMu.Lock()
	defer dn.authMu.Unlock()
	dn.allowedUsers = make(map[string]struct{}, len(ids))
	for _, id := range ids {
		if trimmed := strings.TrimSpace(id); trimmed != "" {
			dn.allowedUsers[trimmed] = struct{}{}
		}
	}
}

func (dn *DiscordNotifier) hasAllowedUsers() bool {
	dn.authMu.RLock()
	defer dn.authMu.RUnlock()
	return len(dn.allowedUsers) > 0
}

func (dn *DiscordNotifier) authorizedUser(userID string) bool {
	dn.authMu.RLock()
	defer dn.authMu.RUnlock()
	if len(dn.allowedUsers) == 0 {
		return true
	}
	_, ok := dn.allowedUsers[userID]
	return ok
}

func (dn *DiscordNotifier) sanitizeError(err error) error {
	if err == nil || dn.token == "" {
		return err
	}
	return errors.New(strings.ReplaceAll(err.Error(), dn.token, discordTokenRedactedReplacer))
}

func (dn *DiscordNotifier) httpClient() *http.Client {
	if dn.client != nil {
		return dn.client
	}
	return http.DefaultClient
}

func (dn *DiscordNotifier) setDiscordHeaders(req *http.Request) {
	req.Header.Set("Authorization", "Bot "+dn.token)
	req.Header.Set("User-Agent", discordUserAgent)
}

func (dn *DiscordNotifier) SendMessage(ctx context.Context, text string) error {
	return dn.sendMarkdownToChannel(ctx, dn.channelID, htmlToDiscordMarkdown(text), "", false)
}

func (dn *DiscordNotifier) SendCommandDocument(ctx context.Context, filename string, content []byte, caption string) error {
	return dn.SendDocumentToChannel(ctx, dn.channelID, filename, content, caption)
}

func (dn *DiscordNotifier) NotifyPresenceSuccess(ctx context.Context, mkName, dosen, _, _ string) error {
	c, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	msg := formatDiscordPresenceActiveHTML(mkName, dosen)
	if err := dn.sendMarkdownToChannel(c, dn.channelID, htmlToDiscordMarkdown(msg), "", true); err != nil {
		slog.Error("Failed to send Discord notification", "kind", "presence", "error", err)
		return err
	}
	return nil
}

func (dn *DiscordNotifier) NotifyServerError(ctx context.Context, err error) error {
	return dn.sendNotification(ctx, formatServerErrorHTML(err), "server error")
}

func (dn *DiscordNotifier) NotifyServerRecovery(ctx context.Context) error {
	return dn.sendNotification(ctx, formatServerRecoveryHTML(), "recovery")
}

func (dn *DiscordNotifier) NotifyAuthFailure(ctx context.Context, err error) error {
	c, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	md := formatDiscordCommandReply(formatAuthFailureHTML(err), dn.prefix)
	if sendErr := dn.sendMarkdownToChannel(c, dn.channelID, md, "", false); sendErr != nil {
		slog.Error("Failed to send Discord notification", "kind", "auth failure", "error", sendErr)
		return sendErr
	}
	return nil
}

func (dn *DiscordNotifier) NotifyStartup(ctx context.Context, info StartupInfo) error {
	return dn.sendNotification(ctx, formatDiscordStartupHTML(info), "startup")
}

func (dn *DiscordNotifier) sendNotification(ctx context.Context, htmlText, kind string) error {
	c, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	if err := dn.SendMessage(c, htmlText); err != nil {
		slog.Error("Failed to send Discord notification", "kind", kind, "error", err)
		return err
	}
	return nil
}

func (dn *DiscordNotifier) sendMarkdownToChannel(ctx context.Context, channelID, markdownText, replyToMsgID string, allowEveryone bool) error {
	if dn.token == "" || channelID == "" {
		slog.Debug("Discord notification skipped: token or channel_id empty")
		return nil
	}
	if strings.TrimSpace(markdownText) == "" {
		return nil
	}

	chunks := splitMessage(markdownText, maxDiscordMessageLen)
	for i, chunk := range chunks {
		if i > 0 {
			timer := time.NewTimer(150 * time.Millisecond)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
		}
		var refID string
		if i == 0 {
			refID = replyToMsgID
		}
		if err := dn.sendSingleMessage(ctx, channelID, chunk, refID, allowEveryone && i == 0); err != nil {
			return err
		}
	}
	return nil
}

func extractDiscordRetryAfter(body []byte, header string) time.Duration {
	var rb dcRateLimitBody
	if err := json.Unmarshal(body, &rb); err == nil && rb.RetryAfter > 0 {
		d := time.Duration(rb.RetryAfter * float64(time.Second))
		if d > 10*time.Second {
			return 10 * time.Second
		}
		return d
	}
	if sec, err := strconv.ParseFloat(strings.TrimSpace(header), 64); err == nil && sec > 0 {
		d := time.Duration(sec * float64(time.Second))
		if d > 10*time.Second {
			return 10 * time.Second
		}
		return d
	}
	return time.Second
}

func (dn *DiscordNotifier) postWithRetry(ctx context.Context, endpoint, contentType string, rawBody []byte, opName string) error {
	client := dn.httpClient()

	for attempt := 0; attempt < 2; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(rawBody))
		if err != nil {
			return dn.sanitizeError(fmt.Errorf("create discord %s req: %w", opName, err))
		}
		dn.setDiscordHeaders(req)
		req.Header.Set("Content-Type", contentType)

		resp, err := client.Do(req)
		if err != nil {
			return dn.sanitizeError(fmt.Errorf("send discord %s request: %w", opName, err))
		}

		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
		resp.Body.Close()

		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return nil
		}

		if resp.StatusCode == http.StatusTooManyRequests && attempt == 0 {
			wait := extractDiscordRetryAfter(respBody, resp.Header.Get("Retry-After"))
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
				continue
			}
		}

		errText := strings.TrimSpace(string(respBody))
		if errText != "" {
			return dn.sanitizeError(fmt.Errorf("discord %s error: HTTP %d: %s", opName, resp.StatusCode, errText))
		}
		return fmt.Errorf("discord %s error: HTTP %d", opName, resp.StatusCode)
	}

	return fmt.Errorf("discord %s error: rate limit exceeded", opName)
}

func (dn *DiscordNotifier) sendSingleMessage(ctx context.Context, channelID, content, replyToMsgID string, allowEveryone bool) error {
	parseMentions := []string{}
	if allowEveryone {
		parseMentions = []string{"everyone"}
	}
	payload := dcSendMessagePayload{
		Content:         content,
		AllowedMentions: &dcAllowedMentions{Parse: parseMentions},
	}
	if replyToMsgID != "" {
		payload.MessageReference = &dcMessageReference{
			MessageID:       replyToMsgID,
			FailIfNotExists: false,
		}
	}

	data, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal discord payload: %w", err)
	}

	endpoint := fmt.Sprintf("%s/channels/%s/messages", dn.apiBaseURL, url.PathEscape(channelID))
	return dn.postWithRetry(ctx, endpoint, "application/json", data, "api")
}

func (dn *DiscordNotifier) SendDocumentToChannel(ctx context.Context, channelID, filename string, content []byte, caption string) error {
	if dn.token == "" || channelID == "" {
		return errors.New("discord not configured")
	}

	metaJSON, err := json.Marshal(dcSendMessagePayload{Content: htmlToDiscordMarkdown(caption)})
	if err != nil {
		return fmt.Errorf("marshal discord file metadata: %w", err)
	}

	var body bytes.Buffer
	mw := multipart.NewWriter(&body)

	metaHeader := make(textproto.MIMEHeader)
	metaHeader.Set("Content-Disposition", `form-data; name="payload_json"`)
	metaHeader.Set("Content-Type", "application/json")
	metaPart, err := mw.CreatePart(metaHeader)
	if err != nil {
		return fmt.Errorf("create discord payload_json part: %w", err)
	}
	if _, err := metaPart.Write(metaJSON); err != nil {
		return fmt.Errorf("write discord payload_json part: %w", err)
	}

	safeName := strings.NewReplacer(`"`, "_", `\`, "_", "\r", "", "\n", "").Replace(filename)
	fileHeader := make(textproto.MIMEHeader)
	fileHeader.Set("Content-Disposition", fmt.Sprintf(`form-data; name="files[0]"; filename=%q`, safeName))
	fileHeader.Set("Content-Type", "text/csv; charset=utf-8")
	filePart, err := mw.CreatePart(fileHeader)
	if err != nil {
		return fmt.Errorf("create discord file part: %w", err)
	}
	if _, err := filePart.Write(content); err != nil {
		return fmt.Errorf("write discord file part: %w", err)
	}
	if err := mw.Close(); err != nil {
		return fmt.Errorf("close discord multipart body: %w", err)
	}

	endpoint := fmt.Sprintf("%s/channels/%s/messages", dn.apiBaseURL, url.PathEscape(channelID))
	return dn.postWithRetry(ctx, endpoint, mw.FormDataContentType(), body.Bytes(), "upload")
}

func (dn *DiscordNotifier) SendTyping(ctx context.Context, channelID string) error {
	if dn.token == "" || channelID == "" {
		return nil
	}
	endpoint := fmt.Sprintf("%s/channels/%s/typing", dn.apiBaseURL, url.PathEscape(channelID))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, nil)
	if err != nil {
		return dn.sanitizeError(err)
	}
	dn.setDiscordHeaders(req)

	resp, err := dn.httpClient().Do(req)
	if err != nil {
		return dn.sanitizeError(err)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("discord typing error: HTTP %d", resp.StatusCode)
	}
	return nil
}

func (dn *DiscordNotifier) fetchGatewayURL(ctx context.Context) (string, error) {
	if dn.gatewayURL != "" {
		return dn.gatewayURL, nil
	}
	endpoint := dn.apiBaseURL + "/gateway/bot"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", dn.sanitizeError(fmt.Errorf("create gateway request: %w", err))
	}
	dn.setDiscordHeaders(req)

	resp, err := dn.httpClient().Do(req)
	if err != nil {
		return "", dn.sanitizeError(fmt.Errorf("fetch discord gateway: %w", err))
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized {
		return "", errors.New("invalid Discord bot token (HTTP 401)")
	}
	if resp.StatusCode != http.StatusOK {
		return "", dn.sanitizeError(fmt.Errorf("discord gateway error: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body))))
	}

	var gw dcGatewayBotResponse
	if err := json.Unmarshal(body, &gw); err != nil {
		return "", fmt.Errorf("decode discord gateway response: %w", err)
	}
	if strings.TrimSpace(gw.URL) == "" {
		return "", errors.New("discord gateway returned empty url")
	}
	return strings.TrimRight(gw.URL, "/"), nil
}

func appendGatewayQuery(base string) (string, error) {
	u, err := url.Parse(base)
	if err != nil {
		return "", err
	}
	q := u.Query()
	if q.Get("v") == "" {
		q.Set("v", "10")
	}
	if q.Get("encoding") == "" {
		q.Set("encoding", "json")
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

type bufferedConn struct {
	net.Conn
	r *bufio.Reader
}

func (b *bufferedConn) Read(p []byte) (int, error) {
	return b.r.Read(p)
}

func dialWebSocket(ctx context.Context, rawWSURL string) (*websocket.Conn, error) {
	u, err := url.Parse(rawWSURL)
	if err != nil {
		return nil, fmt.Errorf("parse websocket url: %w", err)
	}
	host := u.Hostname()
	port := u.Port()
	if port == "" {
		if u.Scheme == "wss" {
			port = "443"
		} else {
			port = "80"
		}
	}
	targetAddr := net.JoinHostPort(host, port)

	httpScheme := "http"
	if u.Scheme == "wss" {
		httpScheme = "https"
	}
	proxyReq := &http.Request{URL: &url.URL{Scheme: httpScheme, Host: targetAddr}}
	proxyURL, err := http.ProxyFromEnvironment(proxyReq)
	if err != nil {
		return nil, fmt.Errorf("resolve websocket proxy: %w", err)
	}

	dialer := &net.Dialer{Timeout: 15 * time.Second}
	var conn net.Conn
	if proxyURL != nil {
		proxyConn, dialErr := dialer.DialContext(ctx, "tcp", proxyURL.Host)
		if dialErr != nil {
			return nil, fmt.Errorf("dial websocket proxy: %w", dialErr)
		}
		connectReq := &http.Request{
			Method: http.MethodConnect,
			URL:    &url.URL{Opaque: targetAddr},
			Host:   targetAddr,
			Header: make(http.Header),
		}
		connectReq.Header.Set("User-Agent", discordUserAgent)
		if writeErr := connectReq.Write(proxyConn); writeErr != nil {
			_ = proxyConn.Close()
			return nil, fmt.Errorf("write proxy CONNECT: %w", writeErr)
		}
		br := bufio.NewReader(proxyConn)
		proxyResp, respErr := http.ReadResponse(br, connectReq)
		if respErr != nil {
			_ = proxyConn.Close()
			return nil, fmt.Errorf("read proxy CONNECT response: %w", respErr)
		}
		_ = proxyResp.Body.Close()
		if proxyResp.StatusCode != http.StatusOK {
			_ = proxyConn.Close()
			return nil, fmt.Errorf("proxy CONNECT failed: HTTP %d", proxyResp.StatusCode)
		}
		if br.Buffered() > 0 {
			conn = &bufferedConn{Conn: proxyConn, r: br}
		} else {
			conn = proxyConn
		}
	} else {
		rawConn, dialErr := dialer.DialContext(ctx, "tcp", targetAddr)
		if dialErr != nil {
			return nil, fmt.Errorf("dial websocket: %w", dialErr)
		}
		conn = rawConn
	}

	if u.Scheme == "wss" {
		tlsConn := tls.Client(conn, &tls.Config{
			ServerName: host,
			MinVersion: tls.VersionTLS12,
		})
		if hsErr := tlsConn.HandshakeContext(ctx); hsErr != nil {
			_ = tlsConn.Close()
			return nil, fmt.Errorf("websocket TLS handshake: %w", hsErr)
		}
		conn = tlsConn
	}

	wsCfg, err := websocket.NewConfig(rawWSURL, "https://discord.com")
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("build websocket config: %w", err)
	}
	wsCfg.Header = http.Header{
		"User-Agent": []string{discordUserAgent},
	}
	ws, err := websocket.NewClient(wsCfg, conn)
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("create websocket client: %w", err)
	}
	return ws, nil
}

// StartGateway connects to the Discord Gateway WebSocket, maintains heartbeats
// and session resumes, and dispatches authorized commands sequentially.
func (dn *DiscordNotifier) StartGateway(ctx context.Context, handler func(ctx context.Context, cmd string) string) {
	if dn.token == "" || dn.channelID == "" {
		return
	}
	slog.Info("Starting Discord gateway bot")
	if !dn.hasAllowedUsers() {
		slog.Warn("DISCORD_ALLOWED_USER_IDS is empty; any user in the configured Discord channel can run commands")
	}

	queue := make(chan dcMessageCreate, 16)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case msg := <-queue:
				dn.processMessage(ctx, msg, handler)
			}
		}
	}()

	backoff := discordGatewayReconnectBase
	consecutiveEarlyCloses := 0

	for {
		if ctx.Err() != nil {
			dn.wg.Wait()
			return
		}

		sessionStart := time.Now()
		readyReceived, err := dn.runGatewaySession(ctx, queue)
		if ctx.Err() != nil {
			dn.wg.Wait()
			return
		}

		if readyReceived {
			backoff = discordGatewayReconnectBase
			consecutiveEarlyCloses = 0
		} else {
			consecutiveEarlyCloses++
		}

		if err != nil {
			slog.Warn("Discord gateway disconnected", "error", dn.sanitizeError(err))
			if !readyReceived && consecutiveEarlyCloses >= 3 && time.Since(sessionStart) < 5*time.Second {
				slog.Error("Discord gateway repeatedly failed before READY; verify DISCORD_TOKEN and Message Content Intent in Discord Developer Portal")
			}
		}

		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			dn.wg.Wait()
			return
		case <-timer.C:
		}

		backoff *= 2
		if backoff > discordGatewayReconnectMax {
			backoff = discordGatewayReconnectMax
		}
	}
}

func (dn *DiscordNotifier) sendGatewayJSON(ws *websocket.Conn, writeMu *sync.Mutex, payload dcGatewayOutbound) error {
	writeMu.Lock()
	defer writeMu.Unlock()
	_ = ws.SetWriteDeadline(time.Now().Add(10 * time.Second))
	return websocket.JSON.Send(ws, payload)
}

func (dn *DiscordNotifier) sendHeartbeat(ws *websocket.Conn, writeMu *sync.Mutex) error {
	var seqVal any
	if s := dn.seq.Load(); s > 0 {
		seqVal = s
	}
	dn.ackReceived.Store(false)
	return dn.sendGatewayJSON(ws, writeMu, dcGatewayOutbound{
		Op: discordOpHeartbeat,
		D:  seqVal,
	})
}

func (dn *DiscordNotifier) runGatewaySession(ctx context.Context, queue chan<- dcMessageCreate) (bool, error) {
	dn.stateMu.RLock()
	resumeBase := dn.resumeURL
	sessionID := dn.sessionID
	dn.stateMu.RUnlock()

	lastSeq := dn.seq.Load()
	canResume := sessionID != "" && resumeBase != "" && lastSeq > 0

	baseURL := resumeBase
	if !canResume {
		fetched, err := dn.fetchGatewayURL(ctx)
		if err != nil {
			return false, err
		}
		baseURL = fetched
	}

	wsURL, err := appendGatewayQuery(baseURL)
	if err != nil {
		return false, err
	}

	ws, err := dialWebSocket(ctx, wsURL)
	if err != nil {
		if canResume {
			dn.clearResumeState()
		}
		return false, err
	}

	sessionCtx, sessionCancel := context.WithCancel(ctx)
	defer sessionCancel()

	go func() {
		<-sessionCtx.Done()
		_ = ws.Close()
	}()

	var writeMu sync.Mutex

	// First frame from Discord Gateway must be OP 10 Hello.
	var hello dcGatewayPayload
	_ = ws.SetReadDeadline(time.Now().Add(15 * time.Second))
	if err := websocket.JSON.Receive(ws, &hello); err != nil {
		return false, fmt.Errorf("read gateway hello: %w", err)
	}
	_ = ws.SetReadDeadline(time.Time{})

	if hello.Op != discordOpHello {
		return false, fmt.Errorf("unexpected initial gateway opcode %d", hello.Op)
	}
	var helloData dcHelloData
	if err := json.Unmarshal(hello.D, &helloData); err != nil {
		return false, fmt.Errorf("decode gateway hello: %w", err)
	}
	if helloData.HeartbeatInterval <= 0 {
		helloData.HeartbeatInterval = 41250
	}
	hbInterval := time.Duration(helloData.HeartbeatInterval) * time.Millisecond
	dn.ackReceived.Store(true)

	var hbWg sync.WaitGroup
	hbWg.Add(1)
	go func() {
		defer hbWg.Done()
		initialDelay := time.Duration(rand.Float64() * float64(hbInterval))
		if initialDelay < 5*time.Millisecond {
			initialDelay = 5 * time.Millisecond
		}
		timer := time.NewTimer(initialDelay)
		select {
		case <-sessionCtx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}

		if err := dn.sendHeartbeat(ws, &writeMu); err != nil {
			sessionCancel()
			return
		}

		ticker := time.NewTicker(hbInterval)
		defer ticker.Stop()
		for {
			select {
			case <-sessionCtx.Done():
				return
			case <-ticker.C:
				if !dn.ackReceived.Load() {
					slog.Warn("Discord gateway heartbeat ACK missed, reconnecting")
					sessionCancel()
					return
				}
				if err := dn.sendHeartbeat(ws, &writeMu); err != nil {
					sessionCancel()
					return
				}
			}
		}
	}()
	defer hbWg.Wait()

	if canResume {
		if err := dn.sendGatewayJSON(ws, &writeMu, dcGatewayOutbound{
			Op: discordOpResume,
			D: dcResumeData{
				Token:     dn.token,
				SessionID: sessionID,
				Seq:       lastSeq,
			},
		}); err != nil {
			return false, fmt.Errorf("send gateway resume: %w", err)
		}
	} else {
		if err := dn.sendGatewayJSON(ws, &writeMu, dcGatewayOutbound{
			Op: discordOpIdentify,
			D: dcIdentifyData{
				Token:   dn.token,
				Intents: discordDefaultIntents,
				Properties: dcIdentifyProperties{
					OS:      runtime.GOOS,
					Browser: "ethold",
					Device:  "ethold",
				},
			},
		}); err != nil {
			return false, fmt.Errorf("send gateway identify: %w", err)
		}
	}

	readyReceived := canResume
	for {
		var frame dcGatewayPayload
		if err := websocket.JSON.Receive(ws, &frame); err != nil {
			return readyReceived, fmt.Errorf("receive gateway frame: %w", err)
		}
		if frame.S != nil && *frame.S > 0 {
			dn.seq.Store(*frame.S)
		}

		switch frame.Op {
		case discordOpHeartbeatAck:
			dn.ackReceived.Store(true)

		case discordOpHeartbeat:
			if err := dn.sendHeartbeat(ws, &writeMu); err != nil {
				return readyReceived, fmt.Errorf("respond to heartbeat request: %w", err)
			}

		case discordOpReconnect:
			return readyReceived, errors.New("discord requested reconnect")

		case discordOpInvalidSession:
			var resumable bool
			_ = json.Unmarshal(frame.D, &resumable)
			if !resumable {
				dn.clearResumeState()
			}
			return readyReceived, errors.New("discord invalid session")

		case discordOpDispatch:
			switch frame.T {
			case "READY":
				var ready dcReadyData
				if err := json.Unmarshal(frame.D, &ready); err == nil {
					dn.stateMu.Lock()
					dn.botUserID = ready.User.ID
					dn.sessionID = ready.SessionID
					dn.resumeURL = strings.TrimRight(ready.ResumeGatewayURL, "/")
					dn.stateMu.Unlock()
					readyReceived = true
					slog.Info("Discord gateway connected", "bot_user", ready.User.Username, "bot_id", ready.User.ID)
				}

			case "RESUMED":
				readyReceived = true
				devLog("Discord gateway session resumed")

			case "MESSAGE_CREATE":
				var msg dcMessageCreate
				if err := json.Unmarshal(frame.D, &msg); err != nil {
					continue
				}
				select {
				case queue <- msg:
				case <-sessionCtx.Done():
					return readyReceived, nil
				}
			}
		}
	}
}

func (dn *DiscordNotifier) clearResumeState() {
	dn.stateMu.Lock()
	dn.sessionID = ""
	dn.resumeURL = ""
	dn.stateMu.Unlock()
	dn.seq.Store(0)
}

func (dn *DiscordNotifier) isAuthorizedMessage(msg dcMessageCreate) bool {
	if msg.Author.Bot || msg.Author.ID == "" {
		return false
	}
	dn.stateMu.RLock()
	botID := dn.botUserID
	dn.stateMu.RUnlock()
	if botID != "" && msg.Author.ID == botID {
		return false
	}

	if msg.GuildID == "" {
		if msg.ChannelID == dn.channelID {
			return dn.authorizedUser(msg.Author.ID)
		}
		return dn.hasAllowedUsers() && dn.authorizedUser(msg.Author.ID)
	}

	if msg.ChannelID != dn.channelID {
		return false
	}
	return dn.authorizedUser(msg.Author.ID)
}

func (dn *DiscordNotifier) processMessage(ctx context.Context, msg dcMessageCreate, handler func(ctx context.Context, cmd string) string) {
	if !dn.isAuthorizedMessage(msg) {
		if !msg.Author.Bot && msg.ChannelID != "" && msg.ChannelID == dn.channelID && !dn.authorizedUser(msg.Author.ID) {
			now := time.Now()
			dn.unauthMu.Lock()
			shouldLog := dn.lastUnauthLog.IsZero() || now.Sub(dn.lastUnauthLog) >= 5*time.Second
			if shouldLog {
				dn.lastUnauthLog = now
			}
			dn.unauthMu.Unlock()
			if shouldLog {
				slog.Warn("Ignoring Discord command from unauthorized user", "user_id", msg.Author.ID, "channel_id", msg.ChannelID)
			}
		}
		return
	}

	dn.stateMu.RLock()
	botID := dn.botUserID
	dn.stateMu.RUnlock()

	cmd := parseDiscordCommand(msg.Content, dn.prefix, botID)
	if cmd == "" {
		return
	}

	if dn.rateLimiter != nil {
		allowed, warnAllowed := dn.rateLimiter.Allow(time.Now(), 5*time.Second)
		if !allowed {
			slog.Warn("Discord command rate limited", "cmd", cmd, "user_id", msg.Author.ID)
			if warnAllowed {
				_ = dn.sendMarkdownToChannel(ctx, msg.ChannelID, "⏳ **Terlalu banyak perintah.** Harap tunggu beberapa detik.", msg.ID, false)
			}
			return
		}
	}

	dn.wg.Add(1)
	go func(channelID string) {
		defer dn.wg.Done()
		typingCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = dn.SendTyping(typingCtx, channelID)
	}(msg.ChannelID)

	cmdStart := time.Now()
	cmdCtx, cancel := context.WithTimeout(ctx, discordCommandTimeout)
	cmdCtx = withDiscordMode(cmdCtx)
	cmdCtx = withDocumentSender(cmdCtx, func(sendCtx context.Context, filename string, content []byte, caption string) error {
		return dn.SendDocumentToChannel(sendCtx, msg.ChannelID, filename, content, caption)
	})

	reply := handler(cmdCtx, cmd)
	cancel()

	var sendErr error
	if reply != "" {
		mdReply := formatDiscordCommandReply(reply, dn.prefix)
		if sendErr = dn.sendMarkdownToChannel(ctx, msg.ChannelID, mdReply, msg.ID, false); sendErr != nil {
			slog.Error("Failed to reply to Discord command", "cmd", cmd, "error", sendErr)
		}
	}

	devLogDiscordCommand(msg.ChannelID, cmd, time.Since(cmdStart), len(reply), sendErr)
}

func parseDiscordCommand(content, prefix, botUserID string) string {
	text := strings.TrimSpace(content)
	if text == "" {
		return ""
	}

	mentioned := false
	if botUserID != "" {
		for _, mention := range []string{"<@" + botUserID + ">", "<@!" + botUserID + ">"} {
			if strings.HasPrefix(text, mention) {
				rest := text[len(mention):]
				if rest == "" || rest[0] == ' ' || rest[0] == '\t' || rest[0] == '\n' || rest[0] == '\r' {
					mentioned = true
					text = strings.TrimSpace(rest)
					break
				}
			}
		}
	}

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

func formatDiscordCommandReply(rawHTML, prefix string) string {
	md := htmlToDiscordMarkdown(rawHTML)
	if prefix == "" || prefix == "/" {
		return md
	}
	replacer := strings.NewReplacer(
		"\n• /", "\n• "+prefix,
		"Ketik /", "Ketik "+prefix,
		"Gunakan /", "Gunakan "+prefix,
		"lakukan /relogin", "lakukan "+prefix+"relogin",
	)
	return replacer.Replace(md)
}

// htmlToDiscordMarkdown converts ETHOL's Telegram-flavored HTML subset into
// Discord Markdown, preserving emphasis, code spans, links, and blockquotes.
func htmlToDiscordMarkdown(raw string) string {
	if raw == "" || !strings.ContainsAny(raw, "<&") {
		return raw
	}

	z := html.NewTokenizer(strings.NewReader(raw))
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
		case html.ErrorToken:
			if inLink {
				label := strings.TrimSpace(linkBuf.String())
				if linkHref != "" && label != "" && label != linkHref {
					writeText("[" + label + "](" + linkHref + ")")
				} else if linkHref != "" {
					writeText(linkHref)
				} else {
					writeText(label)
				}
			}
			return out.String()

		case html.TextToken:
			txt := string(z.Text())
			if inLink {
				linkBuf.WriteString(txt)
			} else {
				writeText(txt)
			}

		case html.StartTagToken, html.SelfClosingTagToken:
			tagBytes, hasAttr := z.TagName()
			tag := string(tagBytes)
			switch tag {
			case "b", "strong":
				if !inLink {
					writeText("**")
				}
			case "i", "em":
				if !inLink {
					writeText("*")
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

		case html.EndTagToken:
			tagBytes, _ := z.TagName()
			tag := string(tagBytes)
			switch tag {
			case "b", "strong":
				if !inLink {
					writeText("**")
				}
			case "i", "em":
				if !inLink {
					writeText("*")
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
					switch {
					case linkHref == "":
						writeText(label)
					case label == "" || label == linkHref:
						writeText(linkHref)
					default:
						writeText("[" + label + "](" + linkHref + ")")
					}
					linkHref = ""
					linkBuf.Reset()
				}
			}
		}
	}
}
