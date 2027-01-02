package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/Munna-Git/syncstream/internal/accounts"
	"github.com/Munna-Git/syncstream/internal/auth"
	"github.com/Munna-Git/syncstream/internal/board"
	"github.com/Munna-Git/syncstream/internal/protocol"
	"github.com/Munna-Git/syncstream/internal/realtime"
	"github.com/Munna-Git/syncstream/internal/store"
)

// These are end-to-end tests: a real HTTP server, real WebSockets, real
// JSON, with only the database swapped for the in-memory store.

type testServer struct {
	*httptest.Server
	hub *realtime.Hub
	gw  *Server
}

func startServer(t *testing.T, opts Options) *testServer {
	t.Helper()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	st := store.NewMemory()
	if opts.MaxConnections == 0 {
		opts.MaxConnections = 100
	}
	if opts.Accounts == nil {
		opts.Accounts = accounts.NewService(st, 1000) // low hashing cost keeps tests fast
		opts.AllowGuests = true
	}
	hub := realtime.NewHub(opts.Realtime, st, log)
	issuer := auth.NewIssuer([]byte(strings.Repeat("k", 32)), time.Minute)
	gw := New(opts, hub, issuer, st, log)
	gw.SetReady(true)
	srv := httptest.NewServer(gw.Handler())
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		hub.Shutdown(ctx)
		srv.Close()
	})
	return &testServer{Server: srv, hub: hub, gw: gw}
}

// token gets a guest token: the user is named guest-<name>.
func (s *testServer) token(t *testing.T, name, room string) string {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"name": name, "room": room})
	resp, err := http.Post(s.URL+"/api/token", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("token status %d", resp.StatusCode)
	}
	var tr tokenResponse
	json.NewDecoder(resp.Body).Decode(&tr)
	return tr.Token
}

func (s *testServer) dial(t *testing.T, token string) *websocket.Conn {
	t.Helper()
	url := "ws" + strings.TrimPrefix(s.URL, "http") + "/ws?token=" + token
	conn, _, err := websocket.DefaultDialer.Dial(url, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

func send(t *testing.T, conn *websocket.Conn, v any) {
	t.Helper()
	if err := conn.WriteJSON(v); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, conn *websocket.Conn) protocol.ServerMessage {
	t.Helper()
	conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	var m protocol.ServerMessage
	if err := conn.ReadJSON(&m); err != nil {
		t.Fatalf("read: %v", err)
	}
	return m
}

func readType(t *testing.T, conn *websocket.Conn, typ string) protocol.ServerMessage {
	t.Helper()
	for range 50 {
		if m := read(t, conn); m.Type == typ {
			return m
		}
	}
	t.Fatalf("no %q message", typ)
	return protocol.ServerMessage{}
}

func closeCode(t *testing.T, conn *websocket.Conn) int {
	t.Helper()
	conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	for {
		_, _, err := conn.ReadMessage()
		var ce *websocket.CloseError
		if errors.As(err, &ce) {
			return ce.Code
		}
		if err != nil {
			t.Fatalf("expected a close frame, got %v", err)
		}
	}
}

func TestTwoBrowsersStayInSync(t *testing.T) {
	s := startServer(t, Options{})
	a := s.dial(t, s.token(t, "asha", "demo"))
	b := s.dial(t, s.token(t, "ben", "demo"))

	send(t, a, map[string]any{"type": "hello", "session": "page-aaaa"})
	if m := read(t, a); m.Type != protocol.TypeWelcome {
		t.Fatalf("asha got %+v", m)
	}
	send(t, b, map[string]any{"type": "hello", "session": "page-bbbb"})
	if m := read(t, b); m.Type != protocol.TypeWelcome || len(m.Members) != 2 {
		t.Fatalf("ben got %+v", m)
	}
	if m := read(t, a); m.Type != protocol.TypeUserJoined || m.Member.User != "guest-ben" {
		t.Fatalf("asha should hear that ben joined, got %+v", m)
	}

	send(t, a, map[string]any{"type": "op", "client_seq": 1,
		"op": board.Op{Kind: board.KindCreate, ID: "n1", X: 40, Y: 50, Text: "hi", Color: "blue"}})
	for name, conn := range map[string]*websocket.Conn{"asha": a, "ben": b} {
		m := readType(t, conn, protocol.TypeOp)
		if m.Seq != 1 || m.Op.ID != "n1" || m.User != "guest-asha" {
			t.Fatalf("%s got %+v", name, m)
		}
	}

	send(t, b, map[string]any{"type": "cursor", "x": 12, "y": 34})
	m := readType(t, a, protocol.TypePresence)
	if len(m.Members) != 2 {
		t.Fatalf("presence = %+v", m)
	}
}

func TestBadTokenClosesWith4001(t *testing.T) {
	s := startServer(t, Options{})
	conn := s.dial(t, "not-a-token")
	if code := closeCode(t, conn); code != protocol.CloseBadToken {
		t.Fatalf("close code %d, want %d", code, protocol.CloseBadToken)
	}
}

func TestGarbageMessageClosesWith4002(t *testing.T) {
	s := startServer(t, Options{})
	conn := s.dial(t, s.token(t, "asha", "demo"))
	conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"op"}`)) // not hello
	if code := closeCode(t, conn); code != protocol.CloseBadMessage {
		t.Fatalf("close code %d, want %d", code, protocol.CloseBadMessage)
	}
}

func TestRateLimitClosesWith4029(t *testing.T) {
	s := startServer(t, Options{Realtime: realtime.Config{RateLimit: 5, RateBurst: 5}})
	conn := s.dial(t, s.token(t, "asha", "demo"))
	send(t, conn, map[string]any{"type": "hello", "session": "page-aaaa"})
	read(t, conn)
	for range 20 {
		if conn.WriteJSON(map[string]any{"type": "cursor", "x": 1, "y": 1}) != nil {
			break
		}
	}
	if code := closeCode(t, conn); code != protocol.CloseRateLimited {
		t.Fatalf("close code %d, want %d", code, protocol.CloseRateLimited)
	}
}

func TestTokenWithAPIKey(t *testing.T) {
	s := startServer(t, Options{APIKey: "secret-key"})
	post := func(key, body string) int {
		req, _ := http.NewRequest("POST", s.URL+"/api/token", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if key != "" {
			req.Header.Set("X-API-Key", key)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if got := post("wrong-key", `{"user":"asha","room":"demo"}`); got != http.StatusUnauthorized {
		t.Errorf("wrong key: %d, want 401", got)
	}
	if got := post("secret-key", `{"user":"has space","room":"demo"}`); got != http.StatusBadRequest {
		t.Errorf("bad name: %d, want 400", got)
	}
	if got := post("secret-key", `{"user":"asha","room":"demo","role":"viewer"}`); got != http.StatusOK {
		t.Errorf("good request: %d, want 200", got)
	}
}

func TestHealthReadyAndMetrics(t *testing.T) {
	s := startServer(t, Options{})
	get := func(path string) (int, string) {
		resp, err := http.Get(s.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	if code, _ := get("/healthz"); code != 200 {
		t.Errorf("/healthz = %d", code)
	}
	if code, _ := get("/readyz"); code != 200 {
		t.Errorf("/readyz = %d", code)
	}
	s.gw.SetReady(false)
	if code, _ := get("/readyz"); code != 503 {
		t.Errorf("/readyz while shutting down = %d, want 503", code)
	}
	if code, body := get("/metrics"); code != 200 || !strings.Contains(body, "syncstream_connections_active") {
		t.Errorf("/metrics = %d", code)
	}
}

func TestOriginCheck(t *testing.T) {
	s := startServer(t, Options{AllowedOrigins: []string{"https://good.example"}})
	url := "ws" + strings.TrimPrefix(s.URL, "http") + "/ws?token=" + s.token(t, "asha", "demo")
	_, resp, err := websocket.DefaultDialer.Dial(url, http.Header{"Origin": {"https://evil.example"}})
	if err == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("evil origin was not refused (err=%v)", err)
	}
}
