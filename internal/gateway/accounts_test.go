package gateway

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"strings"
	"testing"

	"github.com/gorilla/websocket"

	"github.com/Munna-Git/syncstream/internal/accounts"
	"github.com/Munna-Git/syncstream/internal/board"
	"github.com/Munna-Git/syncstream/internal/protocol"
	"github.com/Munna-Git/syncstream/internal/store"
)

// browser is an HTTP client with its own cookie jar, like one browser profile.
type browser struct {
	t   *testing.T
	srv *testServer
	c   *http.Client
}

func newBrowser(t *testing.T, srv *testServer) *browser {
	jar, _ := cookiejar.New(nil)
	return &browser{t: t, srv: srv, c: &http.Client{Jar: jar}}
}

// call sends a JSON request and returns the status and decoded body.
func (b *browser) call(method, path string, body any) (int, map[string]any) {
	b.t.Helper()
	var r io.Reader
	if body != nil {
		data, _ := json.Marshal(body)
		r = bytes.NewReader(data)
	}
	req, _ := http.NewRequest(method, b.srv.URL+path, r)
	req.Header.Set("Content-Type", "application/json")
	resp, err := b.c.Do(req)
	if err != nil {
		b.t.Fatal(err)
	}
	defer resp.Body.Close()
	out := map[string]any{}
	json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func (b *browser) signUp(name string) {
	b.t.Helper()
	if code, out := b.call("POST", "/api/signup", map[string]string{"username": name, "password": "a long password"}); code != http.StatusCreated {
		b.t.Fatalf("sign up %s: %d %v", name, code, out)
	}
}

// joinRoom gets a token (as whoever this browser is) and opens a WebSocket.
func (b *browser) joinRoom(room, session string) (*websocket.Conn, string) {
	b.t.Helper()
	code, out := b.call("POST", "/api/token", map[string]string{"room": room, "name": "visitor"})
	if code != http.StatusOK {
		b.t.Fatalf("token for %s: %d %v", room, code, out)
	}
	conn := b.srv.dial(b.t, out["token"].(string))
	send(b.t, conn, map[string]any{"type": "hello", "session": session})
	return conn, out["role"].(string)
}

func TestSignUpLogInLogOut(t *testing.T) {
	s := startServer(t, Options{})
	b := newBrowser(t, s)

	b.signUp("asha")
	if code, out := b.call("GET", "/api/me", nil); code != http.StatusOK || out["user"].(map[string]any)["username"] != "asha" {
		t.Fatalf("after sign-up /api/me = %d %v", code, out)
	}
	if code, _ := b.call("POST", "/api/logout", map[string]string{}); code != http.StatusNoContent {
		t.Fatalf("logout = %d", code)
	}
	if code, out := b.call("GET", "/api/me", nil); code != http.StatusOK || out["user"] != nil {
		t.Fatalf("after logout /api/me = %d %v, want user null", code, out)
	}
	if code, _ := b.call("POST", "/api/login", map[string]string{"username": "asha", "password": "wrong password"}); code != http.StatusUnauthorized {
		t.Fatalf("wrong password = %d, want 401", code)
	}
	if code, _ := b.call("POST", "/api/login", map[string]string{"username": "ASHA", "password": "a long password"}); code != http.StatusOK {
		t.Fatalf("login = %d", code)
	}
	if code, _ := newBrowser(t, s).call("POST", "/api/signup", map[string]string{"username": "Asha", "password": "a long password"}); code != http.StatusConflict {
		t.Fatalf("duplicate sign-up = %d, want 409", code)
	}
}

func TestSessionCookieIsHttpOnlyAndLax(t *testing.T) {
	s := startServer(t, Options{})
	body := strings.NewReader(`{"username":"asha","password":"a long password"}`)
	resp, err := http.Post(s.URL+"/api/signup", "application/json", body)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	cookies := resp.Cookies()
	if len(cookies) != 1 || !cookies[0].HttpOnly || cookies[0].SameSite != http.SameSiteLaxMode {
		t.Fatalf("cookies = %+v, want one HttpOnly SameSite=Lax session cookie", cookies)
	}
}

func TestPrivateRoomRolesAreEnforced(t *testing.T) {
	s := startServer(t, Options{})
	owner, viewer, stranger, guest := newBrowser(t, s), newBrowser(t, s), newBrowser(t, s), newBrowser(t, s)
	owner.signUp("owner")
	viewer.signUp("dev")
	stranger.signUp("eve")

	if code, out := owner.call("POST", "/api/rooms", map[string]any{"id": "team", "private": true}); code != http.StatusCreated {
		t.Fatalf("create room: %d %v", code, out)
	}
	if code, _ := owner.call("POST", "/api/rooms", map[string]any{"id": "team"}); code != http.StatusConflict {
		t.Fatalf("create twice: %d, want 409", code)
	}
	if code, out := owner.call("PUT", "/api/rooms/team/members/dev", map[string]string{"role": "viewer"}); code != http.StatusNoContent {
		t.Fatalf("invite: %d %v", code, out)
	}
	if code, _ := viewer.call("PUT", "/api/rooms/team/members/eve", map[string]string{"role": "editor"}); code != http.StatusForbidden {
		t.Fatalf("non-owner inviting: %d, want 403", code)
	}

	// Who may get a token for the private room?
	for name, b := range map[string]*browser{"stranger": stranger, "guest": guest} {
		if code, _ := b.call("POST", "/api/token", map[string]string{"room": "team", "name": "x"}); code != http.StatusForbidden {
			t.Errorf("%s token for a private room: %d, want 403", name, code)
		}
	}
	if code, out := guest.call("GET", "/api/rooms/team", nil); code != http.StatusForbidden {
		t.Errorf("guest room info: %d %v, want 403", code, out)
	}

	ownerConn, ownerRole := owner.joinRoom("team", "sess-owner")
	viewerConn, viewerRole := viewer.joinRoom("team", "sess-viewer")
	if ownerRole != "owner" || viewerRole != "viewer" {
		t.Fatalf("roles = %s, %s; want owner, viewer", ownerRole, viewerRole)
	}
	if m := read(t, viewerConn); m.You.Role != "viewer" {
		t.Fatalf("viewer welcome: %+v", m.You)
	}

	// The viewer's edit is refused by the room itself...
	send(t, viewerConn, map[string]any{"type": "op", "client_seq": 1,
		"op": board.Op{Kind: board.KindCreate, ID: "v1", Color: "blue"}})
	if m := readType(t, viewerConn, protocol.TypeOpRejected); m.Reason != "forbidden" {
		t.Fatalf("viewer op: %+v", m)
	}
	// ...while the owner's edit reaches the viewer.
	send(t, ownerConn, map[string]any{"type": "op", "client_seq": 1,
		"op": board.Op{Kind: board.KindCreate, ID: "o1", Color: "green"}})
	if m := readType(t, viewerConn, protocol.TypeOp); m.Op.ID != "o1" || m.User != "owner" {
		t.Fatalf("viewer should see the owner's op: %+v", m)
	}

	if code, out := viewer.call("GET", "/api/rooms/team/members", nil); code != http.StatusOK || len(out["members"].([]any)) != 1 {
		t.Fatalf("member list: %d %v", code, out)
	}
	if code, out := viewer.call("GET", "/api/rooms", nil); code != http.StatusOK || len(out["rooms"].([]any)) != 1 {
		t.Fatalf("my rooms: %d %v", code, out)
	}
}

func TestGuestsCanBeTurnedOff(t *testing.T) {
	st := store.NewMemory()
	s := startServer(t, Options{Accounts: accounts.NewService(st, 1000), AllowGuests: false})
	if code, _ := newBrowser(t, s).call("POST", "/api/token", map[string]string{"room": "demo", "name": "x"}); code != http.StatusUnauthorized {
		t.Fatalf("guest token with guests off: %d, want 401", code)
	}
}

func TestStateChangesRequireJSON(t *testing.T) {
	s := startServer(t, Options{})
	// A form post from another website cannot set Content-Type: application/json.
	resp, err := http.Post(s.URL+"/api/login", "application/x-www-form-urlencoded", strings.NewReader("username=a&password=b"))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("form login: %d, want 415", resp.StatusCode)
	}
}

func TestLoginAttemptsAreRateLimited(t *testing.T) {
	s := startServer(t, Options{})
	b := newBrowser(t, s)
	b.signUp("asha") // uses one attempt
	last := 0
	for range 12 {
		last, _ = b.call("POST", "/api/login", map[string]string{"username": "asha", "password": "guess"})
	}
	if last != http.StatusTooManyRequests {
		t.Fatalf("after many wrong passwords: %d, want 429", last)
	}
}
