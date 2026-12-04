package ethol

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

type recordedWAMessage struct {
	To  types.JID
	ID  types.MessageID
	Msg *waE2E.Message
}

type mockWABackend struct {
	mu           sync.Mutex
	ownID        types.JID
	ownLID       types.JID
	pnByLID      map[string]types.JID
	loggedIn     bool
	connected    bool
	groupInfo    *types.GroupInfo
	groupInfoErr error
	joinedGroups []*types.GroupInfo
	sent         []recordedWAMessage
	uploads      [][]byte
	typingEvents []bool
	handlers     []func(evt any)
	nextSeq      int
	disconnected bool
	connectCalls int
	resetCalls   int
	onConnect    func(attempt int, m *mockWABackend)
}

func (m *mockWABackend) OwnIDs() (types.JID, types.JID) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.ownID, m.ownLID
}

func (m *mockWABackend) ResolvePN(_ context.Context, jid types.JID) types.JID {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.pnByLID == nil {
		return types.EmptyJID
	}
	return m.pnByLID[jid.ToNonAD().String()]
}

func (m *mockWABackend) IsLoggedIn() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.loggedIn
}

func (m *mockWABackend) WaitForConnection(_ time.Duration) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.connected
}

func (m *mockWABackend) GenerateMessageID() types.MessageID {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.nextSeq++
	return types.MessageID("WA-TEST-ID-" + string(rune('0'+m.nextSeq)))
}

func (m *mockWABackend) SendMessage(_ context.Context, to types.JID, msg *waE2E.Message, extra ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var id types.MessageID
	if len(extra) > 0 {
		id = extra[0].ID
	}
	m.sent = append(m.sent, recordedWAMessage{To: to, ID: id, Msg: msg})
	return whatsmeow.SendResponse{ID: id, Timestamp: time.Now()}, nil
}

func (m *mockWABackend) UploadDocument(_ context.Context, data []byte) (whatsmeow.UploadResponse, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cp := append([]byte(nil), data...)
	m.uploads = append(m.uploads, cp)
	return whatsmeow.UploadResponse{
		URL:           "https://mmg.whatsapp.net/d/f/test.enc",
		DirectPath:    "/d/f/test.enc",
		MediaKey:      []byte{1, 2, 3},
		FileEncSHA256: []byte{4, 5, 6},
		FileSHA256:    []byte{7, 8, 9},
		FileLength:    uint64(len(data)),
	}, nil
}

func (m *mockWABackend) GetGroupInfo(_ context.Context, _ types.JID) (*types.GroupInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.groupInfo, m.groupInfoErr
}

func (m *mockWABackend) GetJoinedGroups(_ context.Context) ([]*types.GroupInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.joinedGroups, nil
}

func (m *mockWABackend) SendTyping(_ context.Context, _ types.JID, composing bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.typingEvents = append(m.typingEvents, composing)
}

func (m *mockWABackend) ConnectAndPair(_ context.Context, _ string, _ io.Writer) error {
	m.mu.Lock()
	m.connectCalls++
	attempt := m.connectCalls
	cb := m.onConnect
	m.mu.Unlock()
	if cb != nil {
		cb(attempt, m)
	}
	return nil
}

func (m *mockWABackend) AddEventHandler(handler func(evt any)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.handlers = append(m.handlers, handler)
}

func (m *mockWABackend) ResetSession(_ context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.resetCalls++
	m.loggedIn = false
	m.connected = false
	return nil
}

func (m *mockWABackend) Disconnect() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.disconnected = true
}

func (m *mockWABackend) snapshotSent() []recordedWAMessage {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]recordedWAMessage(nil), m.sent...)
}

func TestParseWhatsAppJID(t *testing.T) {
	cases := []struct {
		name    string
		in      string
		want    string
		wantErr bool
	}{
		{"international digits", "628123456789", "628123456789@s.whatsapp.net", false},
		{"formatted plus phone", "+62 812-3456-7890", "6281234567890@s.whatsapp.net", false},
		{"indonesian local zero", "08123456789", "628123456789@s.whatsapp.net", false},
		{"group jid", "120363012345678901@g.us", "120363012345678901@g.us", false},
		{"ad user jid stripped", "628123456789:12@s.whatsapp.net", "628123456789@s.whatsapp.net", false},
		{"legacy c.us normalized", "628123456789@c.us", "628123456789@s.whatsapp.net", false},
		{"lid jid", "1234567890123@lid", "1234567890123@lid", false},
		{"empty", "", "", true},
		{"non digits", "hello-world", "", true},
		{"too short", "12345", "", true},
		{"unsupported server", "test@newsletter", "", true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseWhatsAppJID(tc.in)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("parseWhatsAppJID(%q) succeeded (%s), want error", tc.in, got.String())
				}
				return
			}
			if err != nil {
				t.Fatalf("parseWhatsAppJID(%q) unexpected error: %v", tc.in, err)
			}
			if got.String() != tc.want {
				t.Fatalf("parseWhatsAppJID(%q) = %q, want %q", tc.in, got.String(), tc.want)
			}
		})
	}
}

func TestParseWhatsAppCommand(t *testing.T) {
	botUsers := []string{"628111222333", "987654321"}
	cases := []struct {
		name               string
		content            string
		prefix             string
		mentionedByContext bool
		want               string
	}{
		{"prefix status", "!status", "!", false, "/status"},
		{"prefix uppercase", "!STATUS", "!", false, "/status"},
		{"prefix alias matkul", "!matkul", "!", false, "/courses"},
		{"prefix alias scan", "!scan", "!", false, "/check"},
		{"prefix alias csv", "!csv", "!", false, "/export"},
		{"custom prefix", ".jadwal", ".", false, "/jadwal"},
		{"unknown prefix", "!tidaktahu", "!", false, "/tidaktahu"},
		{"mention phone with cmd", "@628111222333 status", "!", true, "/status"},
		{"mention lid with prefix", "@987654321 !tugas", "!", true, "/tugas"},
		{"mention alone", "@628111222333", "!", true, "/help"},
		{"mention unknown phrase", "@628111222333 halo bot", "!", true, "/unknown"},
		{"context mention only", "halo guys", "!", true, "/unknown"},
		{"slash command", "/rekap", "!", false, "/rekap"},
		{"plain alias", "Presensi Kelas", "!", false, "/presensi_kelas"},
		{"normal chat ignored", "hari ini kelas jam berapa?", "!", false, ""},
		{"empty ignored", "   ", "!", false, ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseWhatsAppCommand(tc.content, tc.prefix, botUsers, tc.mentionedByContext); got != tc.want {
				t.Fatalf("parseWhatsAppCommand(%q, %q, %v) = %q, want %q", tc.content, tc.prefix, tc.mentionedByContext, got, tc.want)
			}
		})
	}
}

func TestHTMLToWhatsAppMarkdown(t *testing.T) {
	in := "🎉 <b>PRESENSI &amp; TUGAS</b>\n" +
		"<i>Catatan</i>: <code>key-123</code> &lt;ok&gt;\n" +
		"<pre>line1\nline2</pre>\n" +
		"  <blockquote expandable>Baris 1\nBaris 2</blockquote>\n" +
		"<a href=\"https://ethol.pens.ac.id/tugas\">Buka Tugas</a> | " +
		"<a href=\"https://zoom.us/j/123\">https://zoom.us/j/123</a>"

	got := htmlToWhatsAppMarkdown(in)
	want := "🎉 *PRESENSI & TUGAS*\n" +
		"_Catatan_: `key-123` <ok>\n" +
		"```\nline1\nline2\n```\n" +
		"> Baris 1\n> Baris 2\n" +
		"Buka Tugas (https://ethol.pens.ac.id/tugas) | https://zoom.us/j/123"

	if got != want {
		t.Fatalf("htmlToWhatsAppMarkdown mismatch:\ngot:\n%s\nwant:\n%s", got, want)
	}

	reply := formatWhatsAppCommandReply("🤖 <b>Ethold</b>\n• /status - Cek\nKetik /help", "!")
	if !strings.Contains(reply, "*Ethold*") || !strings.Contains(reply, "\n• !status - Cek") || !strings.Contains(reply, "Ketik !help") {
		t.Fatalf("unexpected formatted command reply:\n%s", reply)
	}
}

func TestWhatsAppNotifier_GroupPrivacyAndTagAll(t *testing.T) {
	ownJID := types.NewJID("628111000111", types.DefaultUserServer)
	ownLID := types.NewJID("999888777", types.HiddenUserServer)
	peer1 := types.NewJID("628222000222", types.DefaultUserServer)
	peer2 := types.NewJID("111222333", types.HiddenUserServer)
	groupJID := types.NewJID("120363012345678901", types.GroupServer)

	backend := &mockWABackend{
		ownID:     ownJID,
		ownLID:    ownLID,
		loggedIn:  true,
		connected: true,
		groupInfo: &types.GroupInfo{
			JID: groupJID,
			Participants: []types.GroupParticipant{
				{JID: ownJID},
				{JID: peer1},
				{JID: peer2},
				{JID: ownLID},
				{JID: peer1}, // duplicate should be deduped
			},
		},
	}

	wn, err := newWhatsAppNotifierWithBackend(backend, WhatsAppConfig{
		TargetJID:   groupJID.String(),
		Prefix:      "!",
		PrivacyMode: true,
	})
	if err != nil {
		t.Fatalf("newWhatsAppNotifierWithBackend error: %v", err)
	}

	if err := wn.NotifyPresenceSuccess(context.Background(), "Algoritma & Struktur Data", "Dr. Budi", "SECRET-KEY", "Berhasil"); err != nil {
		t.Fatalf("NotifyPresenceSuccess error: %v", err)
	}
	if err := wn.NotifyStartup(context.Background(), StartupInfo{Version: "v2.0.0", AutoPresence: true}); err != nil {
		t.Fatalf("NotifyStartup error: %v", err)
	}

	sent := backend.snapshotSent()
	if len(sent) != 2 {
		t.Fatalf("expected 2 sent messages, got %d", len(sent))
	}

	ext := sent[0].Msg.GetExtendedTextMessage()
	if ext == nil {
		t.Fatal("expected ExtendedTextMessage for group tag-all alert")
	}
	text := ext.GetText()
	for _, want := range []string{"@all", "*PRESENSI SEDANG AKTIF!*", "Algoritma & Struktur Data", "Dr. Budi"} {
		if !strings.Contains(text, want) {
			t.Fatalf("presence alert missing %q:\n%s", want, text)
		}
	}
	for _, forbidden := range []string{"SECRET-KEY", "otomatis"} {
		if strings.Contains(strings.ToLower(text), strings.ToLower(forbidden)) {
			t.Fatalf("presence alert leaked %q:\n%s", forbidden, text)
		}
	}
	wantMentions := []string{peer1.String(), peer2.String()}
	if !reflect.DeepEqual(ext.GetContextInfo().GetMentionedJID(), wantMentions) {
		t.Fatalf("MentionedJID = %v, want %v", ext.GetContextInfo().GetMentionedJID(), wantMentions)
	}

	startupText := sent[1].Msg.GetConversation()
	if !strings.Contains(startupText, "[WhatsApp Bot]") || !strings.Contains(startupText, "v2.0.0") {
		t.Fatalf("unexpected privacy startup message:\n%s", startupText)
	}
}

func TestWhatsAppNotifier_GroupFallbackWhenGroupInfoFails(t *testing.T) {
	groupJID := types.NewJID("120363012345678901", types.GroupServer)
	backend := &mockWABackend{
		ownID:        types.NewJID("628111000111", types.DefaultUserServer),
		loggedIn:     true,
		connected:    true,
		groupInfoErr: errors.New("temporary group metadata error"),
	}
	wn, err := newWhatsAppNotifierWithBackend(backend, WhatsAppConfig{
		TargetJID:   groupJID.String(),
		PrivacyMode: true,
	})
	if err != nil {
		t.Fatalf("newWhatsAppNotifierWithBackend error: %v", err)
	}
	if err := wn.NotifyPresenceSuccess(context.Background(), "Sistem Operasi", "Dosen", "K1", "OK"); err != nil {
		t.Fatalf("NotifyPresenceSuccess error: %v", err)
	}
	sent := backend.snapshotSent()
	if len(sent) != 1 || !strings.Contains(sent[0].Msg.GetConversation(), "Sistem Operasi") {
		t.Fatalf("expected fallback presence alert text even when GetGroupInfo fails, got %+v", sent)
	}
}

func TestWhatsAppNotifier_PersonalModeVsPrivacyMode(t *testing.T) {
	ownJID := types.NewJID("628111000111", types.DefaultUserServer)
	ownLID := types.NewJID("999888777", types.HiddenUserServer)
	backend := &mockWABackend{
		ownID:     ownJID,
		ownLID:    ownLID,
		pnByLID:   map[string]types.JID{"777666555@lid": ownJID},
		loggedIn:  true,
		connected: true,
	}
	wn, err := newWhatsAppNotifierWithBackend(backend, WhatsAppConfig{
		TargetJID:   "self",
		Prefix:      "!",
		PrivacyMode: false,
	})
	if err != nil {
		t.Fatalf("newWhatsAppNotifierWithBackend error: %v", err)
	}

	if err := wn.NotifyPresenceSuccess(context.Background(), "Jaringan Komputer", "Bu Ani", "KEY-99", "Tercatat"); err != nil {
		t.Fatalf("NotifyPresenceSuccess error: %v", err)
	}
	sent := backend.snapshotSent()
	if len(sent) != 1 || sent[0].To != ownJID {
		t.Fatalf("expected 1 message to self JID %s, got %+v", ownJID, sent)
	}
	body := sent[0].Msg.GetConversation()
	for _, want := range []string{"*PRESENSI BERHASIL DICATAT!*", "Jaringan Komputer", "`KEY-99`"} {
		if !strings.Contains(body, want) {
			t.Fatalf("personal presence notice missing %q:\n%s", want, body)
		}
	}

	var gotPrivacy []bool
	var gotCmds []string
	handler := func(ctx context.Context, cmd string) string {
		gotPrivacy = append(gotPrivacy, isPrivacyMode(ctx))
		gotCmds = append(gotCmds, cmd)
		return "<b>OK</b> " + cmd
	}
	now := time.Now()
	// Incoming self-chat addressed by phone JID and by LID JID should both match "self".
	wn.handleIncomingMessage(context.Background(), &events.Message{
		Info: types.MessageInfo{
			MessageSource: types.MessageSource{Chat: ownJID, Sender: ownJID, IsFromMe: true},
			ID:            "SELF-1",
			Timestamp:     now,
		},
		Message: &waE2E.Message{Conversation: proto.String("!status")},
	}, handler)
	wn.handleIncomingMessage(context.Background(), &events.Message{
		Info: types.MessageInfo{
			MessageSource: types.MessageSource{Chat: ownLID, Sender: ownLID, IsFromMe: true},
			ID:            "SELF-2",
			Timestamp:     now,
		},
		Message: &waE2E.Message{Conversation: proto.String("!whoami")},
	}, handler)
	wn.handleIncomingMessage(context.Background(), &events.Message{
		Info: types.MessageInfo{
			MessageSource: types.MessageSource{Chat: types.NewJID("777666555", types.HiddenUserServer), Sender: ownJID, IsFromMe: true},
			ID:            "SELF-3",
			Timestamp:     now,
		},
		Message: &waE2E.Message{Conversation: proto.String("!jadwal")},
	}, handler)
	wn.handleIncomingMessage(context.Background(), &events.Message{
		Info: types.MessageInfo{
			MessageSource:  types.MessageSource{Chat: types.NewJID("other", types.HiddenUserServer), Sender: ownJID, IsFromMe: true},
			DeviceSentMeta: &types.DeviceSentMeta{DestinationJID: ownJID.String()},
			ID:             "SELF-4",
			Timestamp:      now,
		},
		Message: &waE2E.Message{Conversation: proto.String("!tugas")},
	}, handler)

	if !slices.Equal(gotCmds, []string{"/status", "/whoami", "/jadwal", "/tugas"}) {
		t.Fatalf("self-chat cmds = %v, want [/status /whoami /jadwal /tugas]", gotCmds)
	}
	if !slices.Equal(gotPrivacy, []bool{false, false, false, false}) {
		t.Fatalf("expected PrivacyMode=false in personal self-chat, got %v", gotPrivacy)
	}
}

func TestWhatsAppNotifier_IncomingCommandsAuthEchoAndCSV(t *testing.T) {
	ownJID := types.NewJID("628111000111", types.DefaultUserServer)
	groupJID := types.NewJID("120363012345678901", types.GroupServer)
	allowedPhone := types.NewJID("628222000222", types.DefaultUserServer)
	allowedLID := types.NewJID("555666777", types.HiddenUserServer)
	stranger := types.NewJID("628999999999", types.DefaultUserServer)

	backend := &mockWABackend{
		ownID:     ownJID,
		loggedIn:  true,
		connected: true,
	}
	wn, err := newWhatsAppNotifierWithBackend(backend, WhatsAppConfig{
		TargetJID:   groupJID.String(),
		Prefix:      "!",
		PrivacyMode: true,
	})
	if err != nil {
		t.Fatalf("newWhatsAppNotifierWithBackend error: %v", err)
	}
	wn.SetAllowedUsers([]string{"08222000222"})

	var receivedPrivacy []bool
	var receivedCmds []string
	handler := func(ctx context.Context, cmd string) string {
		receivedPrivacy = append(receivedPrivacy, isPrivacyMode(ctx))
		receivedCmds = append(receivedCmds, cmd)
		if cmd == "/export" {
			if sender := documentSenderFromContext(ctx); sender != nil {
				_ = sender(ctx, "presensi.csv", []byte("mk,hadir\nAlgo,1\n"), "📊 <b>Ekspor</b>")
			}
			return ""
		}
		return "<b>OK</b> " + cmd
	}

	now := time.Now()
	// 1. Unauthorized sender -> ignored.
	wn.handleIncomingMessage(context.Background(), &events.Message{
		Info: types.MessageInfo{
			MessageSource: types.MessageSource{Chat: groupJID, Sender: stranger, IsGroup: true},
			ID:            "MSG-1",
			Timestamp:     now,
		},
		Message: &waE2E.Message{Conversation: proto.String("!status")},
	}, handler)

	// 2. Old message before startup -> ignored.
	wn.handleIncomingMessage(context.Background(), &events.Message{
		Info: types.MessageInfo{
			MessageSource: types.MessageSource{Chat: groupJID, Sender: allowedPhone, IsGroup: true},
			ID:            "MSG-2",
			Timestamp:     wn.startedAt.Add(-time.Minute),
		},
		Message: &waE2E.Message{Conversation: proto.String("!status")},
	}, handler)

	// 3. Broadcast status -> ignored.
	wn.handleIncomingMessage(context.Background(), &events.Message{
		Info: types.MessageInfo{
			MessageSource: types.MessageSource{Chat: types.NewJID("status", types.BroadcastServer), Sender: allowedPhone},
			ID:            "MSG-3",
			Timestamp:     now,
		},
		Message: &waE2E.Message{Conversation: proto.String("!status")},
	}, handler)

	// 4. Self-echo ID -> ignored.
	wn.rememberSentID("ECHO-ID")
	wn.handleIncomingMessage(context.Background(), &events.Message{
		Info: types.MessageInfo{
			MessageSource: types.MessageSource{Chat: groupJID, Sender: allowedPhone, IsGroup: true},
			ID:            "ECHO-ID",
			Timestamp:     now,
		},
		Message: &waE2E.Message{Conversation: proto.String("!status")},
	}, handler)

	// 5. Authorized sender addressed by @lid with SenderAlt phone -> allowed.
	wn.handleIncomingMessage(context.Background(), &events.Message{
		Info: types.MessageInfo{
			MessageSource: types.MessageSource{Chat: groupJID, Sender: allowedLID, SenderAlt: allowedPhone, IsGroup: true},
			ID:            "MSG-4",
			Timestamp:     now,
		},
		Message: &waE2E.Message{Conversation: proto.String("!jadwal")},
	}, handler)

	// 6. Export CSV document command -> sends DocumentMessage.
	wn.handleIncomingMessage(context.Background(), &events.Message{
		Info: types.MessageInfo{
			MessageSource: types.MessageSource{Chat: groupJID, Sender: allowedPhone, IsGroup: true},
			ID:            "MSG-5",
			Timestamp:     now,
		},
		Message: &waE2E.Message{Conversation: proto.String("!export")},
	}, handler)

	wantCmds := []string{"/jadwal", "/export"}
	if !slices.Equal(receivedCmds, wantCmds) {
		t.Fatalf("receivedCmds = %v, want %v", receivedCmds, wantCmds)
	}
	if !slices.Equal(receivedPrivacy, []bool{true, true}) {
		t.Fatalf("expected privacy mode on both commands, got %v", receivedPrivacy)
	}

	sent := backend.snapshotSent()
	if len(sent) != 2 {
		t.Fatalf("expected 2 sent responses (reply + document), got %d", len(sent))
	}
	if sent[0].Msg.GetConversation() != "*OK* /jadwal" {
		t.Fatalf("unexpected text reply: %q", sent[0].Msg.GetConversation())
	}
	doc := sent[1].Msg.GetDocumentMessage()
	if doc == nil || doc.GetFileName() != "presensi.csv" || !strings.Contains(doc.GetCaption(), "*Ekspor*") {
		t.Fatalf("unexpected document message: %+v", doc)
	}
	if len(backend.uploads) != 1 || string(backend.uploads[0]) != "mk,hadir\nAlgo,1\n" {
		t.Fatalf("unexpected uploaded document bytes: %+v", backend.uploads)
	}
	if !slices.Equal(backend.typingEvents, []bool{true, false, true, false}) {
		t.Fatalf("unexpected typing events: %v", backend.typingEvents)
	}
}

func TestNewWhatsAppNotifier_SQLiteStoreInit(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "sub", "wa.db")
	wn, err := NewWhatsAppNotifier(context.Background(), WhatsAppConfig{
		DBPath:      dbPath,
		TargetJID:   "self",
		Prefix:      "!",
		PrivacyMode: true,
	})
	if err != nil {
		t.Fatalf("NewWhatsAppNotifier sqlite init failed: %v", err)
	}
	defer func() {
		if err := wn.Close(); err != nil {
			t.Fatalf("Close failed: %v", err)
		}
	}()

	if norm := normalizeNotifier(wn); norm == nil {
		t.Fatal("normalizeNotifier(non-nil WhatsAppNotifier) returned nil")
	}
	var nilWA *WhatsAppNotifier
	if norm := normalizeNotifier(nilWA); norm != nil {
		t.Fatal("normalizeNotifier(nil WhatsAppNotifier) should return nil")
	}
}

func TestWhatsAppNotifier_LoggedOutTriggersRelink(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	reconnected := make(chan int, 2)
	backend := &mockWABackend{
		ownID:     types.NewJID("628111000111", types.DefaultUserServer),
		loggedIn:  true,
		connected: true,
		onConnect: func(attempt int, m *mockWABackend) {
			reconnected <- attempt
			if attempt == 1 {
				go func() {
					m.mu.Lock()
					handlers := slices.Clone(m.handlers)
					m.mu.Unlock()
					for _, h := range handlers {
						h(&events.LoggedOut{OnConnect: true, Reason: events.ConnectFailureLoggedOut})
					}
				}()
			} else {
				cancel()
			}
		},
	}

	wn, err := newWhatsAppNotifierWithBackend(backend, WhatsAppConfig{
		TargetJID:   "self",
		PrivacyMode: false,
	})
	if err != nil {
		t.Fatalf("newWhatsAppNotifierWithBackend error: %v", err)
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		wn.Start(ctx, func(_ context.Context, _ string) string { return "ok" })
	}()

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Start did not trigger relink and exit on cancel")
	}

	backend.mu.Lock()
	defer backend.mu.Unlock()
	if backend.resetCalls != 1 {
		t.Fatalf("resetCalls = %d, want 1", backend.resetCalls)
	}
	if backend.connectCalls != 2 {
		t.Fatalf("connectCalls = %d, want 2 (initial + relink)", backend.connectCalls)
	}
}

func TestWhatsAppNotifier_AllowAllChatsMultiUserAndGroup(t *testing.T) {
	ownJID := types.NewJID("6282164976469", types.DefaultUserServer)
	friend1 := types.NewJID("6285952923730", types.DefaultUserServer)
	friend2 := types.NewJID("6281999888777", types.DefaultUserServer)
	classGroup := types.NewJID("120363427904580772", types.GroupServer)

	backend := &mockWABackend{
		ownID:     ownJID,
		loggedIn:  true,
		connected: true,
	}
	wn, err := newWhatsAppNotifierWithBackend(backend, WhatsAppConfig{
		TargetJID:     friend1.String(),
		Prefix:        "!",
		PrivacyMode:   true,
		AllowAllChats: true,
	})
	if err != nil {
		t.Fatalf("newWhatsAppNotifierWithBackend error: %v", err)
	}

	var gotChats []types.JID
	var gotPrivacy []bool
	handler := func(ctx context.Context, cmd string) string {
		gotPrivacy = append(gotPrivacy, isPrivacyMode(ctx))
		return "<b>OK</b> " + cmd
	}
	now := time.Now()
	wn.handleIncomingMessage(context.Background(), &events.Message{
		Info: types.MessageInfo{
			MessageSource: types.MessageSource{Chat: friend1, Sender: friend1},
			ID:            "ANY-1",
			Timestamp:     now,
		},
		Message: &waE2E.Message{Conversation: proto.String("!status")},
	}, handler)
	wn.handleIncomingMessage(context.Background(), &events.Message{
		Info: types.MessageInfo{
			MessageSource: types.MessageSource{Chat: friend2, Sender: friend2},
			ID:            "ANY-2",
			Timestamp:     now,
		},
		Message: &waE2E.Message{Conversation: proto.String("!presensi_kelas")},
	}, handler)
	wn.handleIncomingMessage(context.Background(), &events.Message{
		Info: types.MessageInfo{
			MessageSource: types.MessageSource{Chat: classGroup, Sender: friend2, IsGroup: true},
			ID:            "ANY-3",
			Timestamp:     now,
		},
		Message: &waE2E.Message{Conversation: proto.String("!jadwal")},
	}, handler)

	sent := backend.snapshotSent()
	for _, s := range sent {
		gotChats = append(gotChats, s.To)
	}
	wantChats := []types.JID{friend1, friend2, classGroup}
	if !slices.Equal(gotChats, wantChats) {
		t.Fatalf("replied to chats %v, want %v", gotChats, wantChats)
	}
	if !slices.Equal(gotPrivacy, []bool{true, true, true}) {
		t.Fatalf("expected privacy mode=true for all public chats, got %v", gotPrivacy)
	}
}

func BenchmarkHTMLToWhatsAppMarkdown(b *testing.B) {
	in := strings.Repeat("🎉 <b>PRESENSI &amp; TUGAS</b> <i>Catatan</i>: <code>key-123</code> <a href=\"https://ethol.pens.ac.id\">Link</a>\n", 8)
	b.ReportAllocs()
	for b.Loop() {
		_ = htmlToWhatsAppMarkdown(in)
	}
}

func BenchmarkParseWhatsAppCommand(b *testing.B) {
	botUsers := []string{"628111222333", "987654321"}
	b.ReportAllocs()
	for b.Loop() {
		_ = parseWhatsAppCommand("@628111222333 !jadwal", "!", botUsers, true)
	}
}
