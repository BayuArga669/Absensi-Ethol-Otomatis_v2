package ethol

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/websocket"
)

func TestParseDiscordCommand(t *testing.T) {
	cases := []struct {
		name    string
		content string
		prefix  string
		botID   string
		want    string
	}{
		{"prefix status", "!status", "!", "999", "/status"},
		{"prefix uppercase", "!STATUS", "!", "999", "/status"},
		{"prefix alias matkul", "!matkul", "!", "999", "/courses"},
		{"prefix alias scan", "!scan", "!", "999", "/check"},
		{"prefix alias csv", "!csv", "!", "999", "/export"},
		{"custom prefix", ".jadwal", ".", "999", "/jadwal"},
		{"unknown prefix command", "!tidaktahu", "!", "999", "/tidaktahu"},
		{"mention with command", "<@999> status", "!", "999", "/status"},
		{"mention nick with prefix", "<@!999> !tugas", "!", "999", "/tugas"},
		{"mention alone", "<@999>", "!", "999", "/help"},
		{"mention unknown phrase", "<@999> halo bot", "!", "999", "/unknown"},
		{"slash text", "/rekap", "!", "999", "/rekap"},
		{"plain alias", "jadwal", "!", "999", "/jadwal"},
		{"plain alias case insensitive", "Presensi Kelas", "!", "999", "/presensi_kelas"},
		{"normal chat ignored", "hari ini ada kelas gak guys?", "!", "999", ""},
		{"empty ignored", "   ", "!", "999", ""},
		{"bare prefix ignored", "!", "!", "999", ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseDiscordCommand(tc.content, tc.prefix, tc.botID); got != tc.want {
				t.Fatalf("parseDiscordCommand(%q, %q, %q) = %q, want %q", tc.content, tc.prefix, tc.botID, got, tc.want)
			}
		})
	}
}

func TestHTMLToDiscordMarkdown(t *testing.T) {
	in := "🎉 <b>PRESENSI &amp; TUGAS</b>\n" +
		"<i>Catatan</i>: <code>key-123</code> &lt;ok&gt;\n" +
		"• <b>Pengumuman</b>\n" +
		"  <blockquote expandable>Baris 1\nBaris 2</blockquote>\n" +
		"<a href=\"https://ethol.pens.ac.id/tugas\">Buka Tugas</a> | " +
		"<a href=\"https://zoom.us/j/123\">https://zoom.us/j/123</a>"

	got := htmlToDiscordMarkdown(in)
	want := "🎉 **PRESENSI & TUGAS**\n" +
		"*Catatan*: `key-123` <ok>\n" +
		"• **Pengumuman**\n" +
		"> Baris 1\n> Baris 2\n" +
		"[Buka Tugas](https://ethol.pens.ac.id/tugas) | https://zoom.us/j/123"

	if got != want {
		t.Fatalf("htmlToDiscordMarkdown mismatch:\ngot:\n%s\nwant:\n%s", got, want)
	}

	if plain := htmlToDiscordMarkdown("plain text without markup"); plain != "plain text without markup" {
		t.Fatalf("unexpected plain output: %q", plain)
	}
}

func TestFormatDiscordCommandReply(t *testing.T) {
	in := "🤖 <b>Ethold Bot</b>\n\n• /status - Status\n• /jadwal - Jadwal\nKetik /resume untuk lanjut. Link: <a href=\"https://ethol.pens.ac.id/tugas\">Tugas</a>"
	got := formatDiscordCommandReply(in, "!")
	for _, want := range []string{"**Ethold Bot**", "\n• !status - Status", "\n• !jadwal - Jadwal", "Ketik !resume untuk lanjut", "[Tugas](https://ethol.pens.ac.id/tugas)"} {
		if !strings.Contains(got, want) {
			t.Fatalf("expected %q in formatted reply %q", want, got)
		}
	}
}

func TestDiscordNotifier_SendMessage_SplitAndRetry429(t *testing.T) {
	var (
		mu       sync.Mutex
		messages []string
		attempts atomic.Int32
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bot secret-dc-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if attempts.Add(1) == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"message":"rate limited","retry_after":0.02}`))
			return
		}
		var payload dcSendMessagePayload
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Fatalf("decode payload: %v", err)
		}
		mu.Lock()
		messages = append(messages, payload.Content)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"1"}`))
	}))
	defer srv.Close()

	client, err := NewHTTPClient()
	if err != nil {
		t.Fatal(err)
	}
	dn := NewDiscordNotifier(client, srv.URL, "", "secret-dc-token", "555666", "!")

	line := strings.Repeat("a", 120)
	longHTML := "<b>Header</b>\n" + strings.Repeat(line+"\n", 25)
	if err := dn.SendMessage(context.Background(), longHTML); err != nil {
		t.Fatalf("SendMessage failed: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(messages) < 2 {
		t.Fatalf("expected long message to split into >= 2 chunks, got %d", len(messages))
	}
	for i, chunk := range messages {
		if len(chunk) > maxDiscordMessageLen {
			t.Fatalf("chunk %d exceeded max length: %d", i, len(chunk))
		}
	}
	if !strings.Contains(messages[0], "**Header**") {
		t.Fatalf("expected markdown header in first chunk, got %q", messages[0])
	}
}

func TestDiscordNotifier_SanitizeErrorAndNotifications(t *testing.T) {
	var (
		mu       sync.Mutex
		payloads []dcSendMessagePayload
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/fail/") {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`bad token=my-secret-token`))
			return
		}
		var payload dcSendMessagePayload
		_ = json.NewDecoder(r.Body).Decode(&payload)
		mu.Lock()
		payloads = append(payloads, payload)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"10"}`))
	}))
	defer srv.Close()

	client, err := NewHTTPClient()
	if err != nil {
		t.Fatal(err)
	}
	dn := NewDiscordNotifier(client, srv.URL, "", "my-secret-token", "123456", "!")
	ctx := context.Background()

	_ = dn.NotifyStartup(ctx, StartupInfo{
		Version:      "v1.0.0",
		User:         &UserInfo{Nama: "Budi & Ani", NipNrp: "3120600001"},
		AutoPresence: true,
		WorkerCount:  4,
		TotalRecords: 5,
		TodayRecords: 2,
		ScanInterval: time.Minute,
		InScanWindow: true,
	})
	_ = dn.NotifyPresenceSuccess(ctx, "Algoritma & Pemrograman", "Dr. Tech", "k-1", "Presensi berhasil disimpan")
	_ = dn.NotifyServerError(ctx, errors.New("HTTP 502"))
	_ = dn.NotifyServerRecovery(ctx)
	_ = dn.NotifyAuthFailure(ctx, errors.New("invalid credentials"))

	mu.Lock()
	if len(payloads) != 5 {
		mu.Unlock()
		t.Fatalf("expected 5 notifications, got %d", len(payloads))
	}
	startupMsg := payloads[0].Content
	presencePayload := payloads[1]
	authMsg := payloads[4].Content
	var contents []string
	for _, p := range payloads {
		contents = append(contents, p.Content)
	}
	joined := strings.Join(contents, "\n---\n")
	mu.Unlock()

	if strings.Contains(joined, "<b>") || strings.Contains(joined, "<code>") {
		t.Fatalf("unexpected raw HTML tags in Discord markdown:\n%s", joined)
	}
	for _, forbidden := range []string{"Budi & Ani", "3120600001", "Auto-Presence", "workers", "Interval Scan", "Presensi Tersimpan", "BERHASIL DICATAT", "Presensi berhasil disimpan", "k-1"} {
		if strings.Contains(joined, forbidden) {
			t.Fatalf("forbidden personal/auto-presence text %q leaked in Discord notifications:\n%s", forbidden, joined)
		}
	}
	if !strings.Contains(startupMsg, "**ETHOL BOT AKTIF**") || !strings.Contains(startupMsg, "Pantau Jadwal & Info Akademik") {
		t.Fatalf("unexpected Discord startup message:\n%s", startupMsg)
	}
	if !strings.Contains(presencePayload.Content, "@everyone") || !strings.Contains(presencePayload.Content, "**PRESENSI SEDANG AKTIF!**") {
		t.Fatalf("expected @everyone active-presence ping, got:\n%s", presencePayload.Content)
	}
	if presencePayload.AllowedMentions == nil || len(presencePayload.AllowedMentions.Parse) != 1 || presencePayload.AllowedMentions.Parse[0] != "everyone" {
		t.Fatalf("expected allowed_mentions parse=[everyone] on active presence ping, got %+v", presencePayload.AllowedMentions)
	}
	if payloads[0].AllowedMentions == nil || len(payloads[0].AllowedMentions.Parse) != 0 {
		t.Fatalf("expected empty allowed_mentions parse on non-presence message, got %+v", payloads[0].AllowedMentions)
	}
	if !strings.Contains(authMsg, "!relogin") {
		t.Fatalf("expected !relogin in Discord auth failure alert, got:\n%s", authMsg)
	}

	errFail := dn.sendSingleMessage(ctx, "fail", "hi", "", false)
	if errFail == nil || strings.Contains(errFail.Error(), "my-secret-token") || !strings.Contains(errFail.Error(), "[REDACTED]") {
		t.Fatalf("expected redacted token error, got %v", errFail)
	}
}

func TestDiscordNotifier_SendDocument(t *testing.T) {
	var (
		gotFilename string
		gotFileBody string
		gotPayload  string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Fatalf("parse multipart: %v", err)
		}
		gotPayload = r.FormValue("payload_json")
		f, hdr, err := r.FormFile("files[0]")
		if err != nil {
			t.Fatalf("read files[0]: %v", err)
		}
		defer f.Close()
		gotFilename = hdr.Filename
		data, _ := io.ReadAll(f)
		gotFileBody = string(data)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"99"}`))
	}))
	defer srv.Close()

	client, err := NewHTTPClient()
	if err != nil {
		t.Fatal(err)
	}
	dn := NewDiscordNotifier(client, srv.URL, "", "dc-token", "777888", "!")
	if err := dn.SendCommandDocument(context.Background(), "rekap.csv", []byte("a,b\n1,2\n"), "📊 <b>Rekap</b>"); err != nil {
		t.Fatalf("SendCommandDocument failed: %v", err)
	}
	if gotFilename != "rekap.csv" || gotFileBody != "a,b\n1,2\n" {
		t.Fatalf("unexpected uploaded file: name=%q body=%q", gotFilename, gotFileBody)
	}
	if !strings.Contains(gotPayload, "**Rekap**") {
		t.Fatalf("expected markdown caption in payload_json, got %q", gotPayload)
	}
}

func TestDiscordNotifier_GatewayEndToEnd(t *testing.T) {
	var (
		mu          sync.Mutex
		replies     []string
		uploadChan  string
		uploadFile  string
		typingCount atomic.Int32
		gotIdentify atomic.Bool
		gotHB       atomic.Bool
	)
	doneCh := make(chan struct{})
	hbDoneCh := make(chan struct{})
	var closeOnce sync.Once
	var hbOnce sync.Once

	mux := http.NewServeMux()
	mux.HandleFunc("/gateway/bot", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"url":"ws://placeholder"}`))
	})
	mux.HandleFunc("/channels/", func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/typing") {
			typingCount.Add(1)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if strings.Contains(r.Header.Get("Content-Type"), "multipart/form-data") {
			_ = r.ParseMultipartForm(1 << 20)
			_, hdr, err := r.FormFile("files[0]")
			if err == nil && hdr != nil {
				mu.Lock()
				uploadChan = r.URL.Path
				uploadFile = hdr.Filename
				mu.Unlock()
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":"201"}`))
			return
		}
		var payload dcSendMessagePayload
		_ = json.NewDecoder(r.Body).Decode(&payload)
		mu.Lock()
		replies = append(replies, r.URL.Path+":"+payload.Content)
		replyCount := len(replies)
		mu.Unlock()
		if replyCount >= 2 {
			closeOnce.Do(func() { close(doneCh) })
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"200"}`))
	})
	mux.Handle("/ws", websocket.Handler(func(ws *websocket.Conn) {
		defer ws.Close()
		_ = websocket.JSON.Send(ws, map[string]any{
			"op": discordOpHello,
			"d":  map[string]any{"heartbeat_interval": 40},
		})

		for {
			var frame dcGatewayPayload
			if err := websocket.JSON.Receive(ws, &frame); err != nil {
				return
			}
			switch frame.Op {
			case discordOpHeartbeat:
				gotHB.Store(true)
				_ = websocket.JSON.Send(ws, map[string]any{"op": discordOpHeartbeatAck})
				hbOnce.Do(func() { close(hbDoneCh) })
			case discordOpIdentify:
				var id dcIdentifyData
				_ = json.Unmarshal(frame.D, &id)
				if id.Token == "dc-token" && id.Intents == discordDefaultIntents {
					gotIdentify.Store(true)
				}
				_ = websocket.JSON.Send(ws, map[string]any{
					"op": discordOpDispatch,
					"s":  1,
					"t":  "READY",
					"d": map[string]any{
						"user":               map[string]any{"id": "999", "username": "etholbot", "bot": true},
						"session_id":         "sess-1",
						"resume_gateway_url": "ws://unused",
					},
				})
				// 1. Unauthorized user in configured channel -> ignored
				_ = websocket.JSON.Send(ws, map[string]any{
					"op": discordOpDispatch,
					"s":  2,
					"t":  "MESSAGE_CREATE",
					"d": map[string]any{
						"id": "m1", "channel_id": "chan-1", "guild_id": "guild-1",
						"content": "!ping", "author": map[string]any{"id": "unauth", "bot": false},
					},
				})
				// 2. Bot author -> ignored
				_ = websocket.JSON.Send(ws, map[string]any{
					"op": discordOpDispatch,
					"s":  3,
					"t":  "MESSAGE_CREATE",
					"d": map[string]any{
						"id": "m2", "channel_id": "chan-1", "guild_id": "guild-1",
						"content": "!ping", "author": map[string]any{"id": "111", "bot": true},
					},
				})
				// 3. Normal chat -> ignored
				_ = websocket.JSON.Send(ws, map[string]any{
					"op": discordOpDispatch,
					"s":  4,
					"t":  "MESSAGE_CREATE",
					"d": map[string]any{
						"id": "m3", "channel_id": "chan-1", "guild_id": "guild-1",
						"content": "lagi makan siang", "author": map[string]any{"id": "111", "bot": false},
					},
				})
				// 4. Authorized prefix command in channel
				_ = websocket.JSON.Send(ws, map[string]any{
					"op": discordOpDispatch,
					"s":  5,
					"t":  "MESSAGE_CREATE",
					"d": map[string]any{
						"id": "m4", "channel_id": "chan-1", "guild_id": "guild-1",
						"content": "!ping", "author": map[string]any{"id": "111", "bot": false},
					},
				})
				// 5. Authorized DM export command from allowed user
				_ = websocket.JSON.Send(ws, map[string]any{
					"op": discordOpDispatch,
					"s":  6,
					"t":  "MESSAGE_CREATE",
					"d": map[string]any{
						"id": "m5", "channel_id": "dm-777", "guild_id": "",
						"content": "<@999> !export", "author": map[string]any{"id": "111", "bot": false},
					},
				})
			}
		}
	}))

	srv := httptest.NewServer(mux)
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws"
	client, err := NewHTTPClient()
	if err != nil {
		t.Fatal(err)
	}
	dn := NewDiscordNotifier(client, srv.URL, wsURL, "dc-token", "chan-1", "!")
	dn.SetAllowedUsers([]string{"111"})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var gwWg sync.WaitGroup
	gwWg.Add(1)
	go func() {
		defer gwWg.Done()
		dn.StartGateway(ctx, func(cmdCtx context.Context, cmd string) string {
			switch cmd {
			case "/ping":
				return "🏓 Pong!"
			case "/export":
				sender := documentSenderFromContext(cmdCtx)
				if sender == nil {
					return "❌ missing document sender"
				}
				if err := sender(cmdCtx, "rekap_test.csv", []byte("a,b\n"), "📊 Rekap"); err != nil {
					return "❌ " + err.Error()
				}
				return "✅ <b>CSV terkirim</b>"
			default:
				return "❓"
			}
		})
	}()

	select {
	case <-doneCh:
	case <-ctx.Done():
		t.Fatalf("timed out waiting for gateway command replies")
	}
	select {
	case <-hbDoneCh:
	case <-ctx.Done():
		t.Fatalf("timed out waiting for gateway heartbeat")
	}
	cancel()
	gwWg.Wait()

	if !gotIdentify.Load() {
		t.Fatal("expected OP 2 Identify with configured token and intents")
	}
	if !gotHB.Load() {
		t.Fatal("expected heartbeat OP 1 to be sent")
	}
	if typingCount.Load() < 2 {
		t.Fatalf("expected typing indicator for both commands, got %d", typingCount.Load())
	}

	mu.Lock()
	defer mu.Unlock()
	if len(replies) != 2 {
		t.Fatalf("expected exactly 2 replies, got %v", replies)
	}
	if replies[0] != "/channels/chan-1/messages:🏓 Pong!" {
		t.Fatalf("unexpected first reply: %q", replies[0])
	}
	if replies[1] != "/channels/dm-777/messages:✅ **CSV terkirim**" {
		t.Fatalf("unexpected second reply: %q", replies[1])
	}
	if uploadChan != "/channels/dm-777/messages" || uploadFile != "rekap_test.csv" {
		t.Fatalf("expected CSV upload on dm-777, got path=%q file=%q", uploadChan, uploadFile)
	}
}

func TestMultiNotifier_And_CombineNotifiers(t *testing.T) {
	if got := CombineNotifiers(nil, (*TelegramNotifier)(nil), (*DiscordNotifier)(nil)); got != nil {
		t.Fatalf("expected nil CombineNotifiers result, got %#v", got)
	}

	var (
		mu       sync.Mutex
		tgCalled int
		dcCalled int
	)
	tgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		tgCalled++
		mu.Unlock()
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":1}}`))
	}))
	defer tgSrv.Close()

	dcSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "fail") {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		mu.Lock()
		dcCalled++
		mu.Unlock()
		_, _ = w.Write([]byte(`{"id":"1"}`))
	}))
	defer dcSrv.Close()

	client, err := NewHTTPClient()
	if err != nil {
		t.Fatal(err)
	}
	tg := NewTelegramNotifier(client, tgSrv.URL, "tg-tok", "123")
	dc := NewDiscordNotifier(client, dcSrv.URL, "", "dc-tok", "456", "!")

	single := CombineNotifiers(nil, tg, (*DiscordNotifier)(nil))
	if _, ok := single.(*TelegramNotifier); !ok {
		t.Fatalf("expected single TelegramNotifier without MultiNotifier wrapper, got %T", single)
	}

	multi := CombineNotifiers(tg, dc)
	if _, ok := multi.(*MultiNotifier); !ok {
		t.Fatalf("expected *MultiNotifier, got %T", multi)
	}

	ctx := context.Background()
	_ = multi.SendMessage(ctx, "hello")
	_ = multi.NotifyStartup(ctx, StartupInfo{Version: "test"})
	_ = multi.NotifyPresenceSuccess(ctx, "MK", "Dosen", "key", "ok")
	_ = multi.NotifyServerError(ctx, errors.New("502"))
	_ = multi.NotifyServerRecovery(ctx)
	_ = multi.NotifyAuthFailure(ctx, errors.New("401"))
	_ = multi.SendCommandDocument(ctx, "a.csv", []byte("x\n"), "cap")

	mu.Lock()
	if tgCalled != 7 || dcCalled != 7 {
		mu.Unlock()
		t.Fatalf("expected 7 fan-out calls to both backends, got tg=%d dc=%d", tgCalled, dcCalled)
	}
	mu.Unlock()

	dcFail := NewDiscordNotifier(client, dcSrv.URL, "", "dc-tok", "fail", "!")
	if err := CombineNotifiers(tg, dcFail).SendMessage(ctx, "hi"); err == nil {
		t.Fatal("expected joined error when one notifier fails")
	}
}

func TestScanner_ExportCommandUsesContextDocumentSender(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/auth/validasi-token":
			_, _ = w.Write([]byte(`{"nomor":1001,"nama":"Budi","nipnrp":"3120600001"}`))
		case "/api/auth/config":
			_, _ = w.Write([]byte(`{"tahun_aktif":2024,"semester_aktif":1}`))
		case "/api/kuliah":
			_, _ = w.Write([]byte(`[{"nomor":501,"jenisSchema":0,"matakuliah":"Algoritma","dosen":"Dr. Tech"}]`))
		case "/api/presensi/riwayat":
			_, _ = w.Write([]byte(`[]`))
		case "/api/presensi/stat-beranda-mahasiswa":
			_, _ = w.Write([]byte(`{"kehadiran":{"persentase":"100%","total_mhs":1,"total_dosen":1}}`))
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer srv.Close()

	client, err := NewHTTPClient()
	if err != nil {
		t.Fatal(err)
	}
	auth := NewAuthManager(client, srv.URL, "user", "pass")
	courses := NewCourseManager(client, srv.URL, 10*time.Minute)
	academic := NewAcademicManager(client, srv.URL, 10*time.Minute)
	state, err := NewStateManager(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	tg := NewTelegramNotifier(client, srv.URL, "tg", "123")
	dc := NewDiscordNotifier(client, srv.URL, "", "dc", "456", "!")
	scanner := NewScanner(auth, courses, nil, academic, state, CombineNotifiers(tg, dc), 1)

	var uploadedName string
	ctx := withDocumentSender(context.Background(), func(_ context.Context, filename string, content []byte, _ string) error {
		uploadedName = filename
		if len(content) == 0 {
			t.Fatal("expected non-empty csv export")
		}
		return nil
	})
	if _, err := auth.RestoreSession(ctx); err != nil {
		t.Fatal(err)
	}
	reply := scanner.HandleTelegramCommand(ctx, "/export")
	if !strings.Contains(reply, "dikirim sebagai CSV") || uploadedName == "" {
		t.Fatalf("unexpected export result: reply=%q file=%q", reply, uploadedName)
	}
}

func TestScanner_DiscordPrivacyAndTelegramUnchanged(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/auth/cas-redirect":
			http.Redirect(w, r, "/cas/login?service=test", http.StatusFound)
		case "/cas/login":
			if r.Method == http.MethodGet {
				w.Header().Set("Content-Type", "text/html")
				_, _ = w.Write([]byte(`<form id="fm1" action="/cas/login" method="post"><input name="username"/><input name="password"/></form>`))
				return
			}
			http.Redirect(w, r, "/api/auth/validasi-token", http.StatusFound)
		case "/api/auth/validasi-token":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"nomor":1001,"nama":"Budi Santoso","nipnrp":"3120600001"}`))
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer srv.Close()

	client, err := NewHTTPClient()
	if err != nil {
		t.Fatal(err)
	}
	auth := NewAuthManager(client, srv.URL, "user", "pass")
	courses := NewCourseManager(client, srv.URL, 10*time.Minute)
	academic := NewAcademicManager(client, srv.URL, 10*time.Minute)
	statePath := filepath.Join(t.TempDir(), "state.json")
	state, err := NewStateManager(statePath)
	if err != nil {
		t.Fatal(err)
	}
	presence := NewPresenceEngine(client, srv.URL)
	scanner := NewScanner(auth, courses, presence, academic, state, nil, 1)

	tgCtx := context.Background()
	if _, err := auth.RestoreSession(tgCtx); err != nil {
		t.Fatal(err)
	}

	// Telegram behavior remains completely unchanged.
	tgStatus := scanner.HandleTelegramCommand(tgCtx, "/status")
	for _, want := range []string{"Pengguna:", "Budi Santoso", "3120600001", "Aktivitas Scan", "Total Tersimpan"} {
		if !strings.Contains(tgStatus, want) {
			t.Fatalf("Telegram /status missing %q:\n%s", want, tgStatus)
		}
	}
	tgHelp := scanner.HandleTelegramCommand(tgCtx, "/help")
	for _, want := range []string{"/check", "/today", "/pause", "/resume", "/whoami"} {
		if !strings.Contains(tgHelp, want) {
			t.Fatalf("Telegram /help missing %q:\n%s", want, tgHelp)
		}
	}
	tgDebug := scanner.HandleTelegramCommand(tgCtx, "/debug")
	for _, want := range []string{"Budi Santoso", "State File", "Recorded Keys", "Workers"} {
		if !strings.Contains(tgDebug, want) {
			t.Fatalf("Telegram /debug missing %q:\n%s", want, tgDebug)
		}
	}
	if who := scanner.HandleTelegramCommand(tgCtx, "/whoami"); !strings.Contains(who, "Budi Santoso") {
		t.Fatalf("Telegram /whoami should expose user info, got:\n%s", who)
	}

	// Privacy mode hides personal data and auto-presence terminology.
	dcCtx := withPrivacyMode(tgCtx)
	dcStatus := scanner.HandleTelegramCommand(dcCtx, "/status")
	for _, forbidden := range []string{"Pengguna", "Budi Santoso", "3120600001", "Aktivitas Scan", "Total Tersimpan", "Background Sweep", "sesi baru"} {
		if strings.Contains(dcStatus, forbidden) {
			t.Fatalf("Discord /status leaked %q:\n%s", forbidden, dcStatus)
		}
	}
	if !strings.Contains(dcStatus, "Pantau Jadwal") || !strings.Contains(dcStatus, "Mata Kuliah Terdaftar") {
		t.Fatalf("unexpected Discord /status output:\n%s", dcStatus)
	}

	dcHelp := scanner.HandleTelegramCommand(dcCtx, "/help")
	for _, forbidden := range []string{"/check", "/today", "/pause", "/resume", "/whoami", "scanner", "scanning"} {
		if strings.Contains(strings.ToLower(dcHelp), forbidden) {
			t.Fatalf("Discord /help leaked %q:\n%s", forbidden, dcHelp)
		}
	}

	dcDebug := scanner.HandleTelegramCommand(dcCtx, "/debug")
	for _, forbidden := range []string{"Budi Santoso", "3120600001", "CAS Session", "State File", "Recorded Keys", "Workers", "Last Scan", statePath} {
		if strings.Contains(dcDebug, forbidden) {
			t.Fatalf("Discord /debug leaked %q:\n%s", forbidden, dcDebug)
		}
	}

	for _, disabled := range []string{"/whoami", "/today", "/check", "/pause", "/resume"} {
		if resp := scanner.HandleTelegramCommand(dcCtx, disabled); !strings.Contains(resp, "Perintah tidak dikenal") {
			t.Fatalf("Discord %s should be hidden, got:\n%s", disabled, resp)
		}
	}

	dcRelogin := scanner.HandleTelegramCommand(dcCtx, "/relogin")
	if strings.Contains(dcRelogin, "Budi Santoso") || !strings.Contains(dcRelogin, "Relogin Berhasil") {
		t.Fatalf("unexpected Discord /relogin output:\n%s", dcRelogin)
	}
}

func BenchmarkHTMLToDiscordMarkdown(b *testing.B) {
	sample := "📅 <b>JADWAL PERKULIAHAN</b>\n\n📌 <b>Senin (HARI INI)</b>\n" +
		"• <b>Algoritma &amp; Pemrograman</b>\n  🕒 08:00 - 10:30 • Ruang C-201\n  👨‍🏫 Dr. Tech\n" +
		"  <blockquote expandable>Materi pengenalan struktur data dan kompleksitas waktu.</blockquote>\n" +
		"<a href=\"https://ethol.pens.ac.id/tugas\">Kerjakan Tugas</a>"
	b.ResetTimer()
	for b.Loop() {
		_ = htmlToDiscordMarkdown(sample)
	}
}

func BenchmarkParseDiscordCommand(b *testing.B) {
	inputs := []string{"!status", "<@123456789> !jadwal", "presensi kelas", "halo teman teman semua"}
	b.ResetTimer()
	for i := 0; b.Loop(); i++ {
		_ = parseDiscordCommand(inputs[i%len(inputs)], "!", "123456789")
	}
}
