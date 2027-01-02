package gateway

import (
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Munna-Git/syncstream/internal/accounts"
)

// Account and room-management endpoints. Sessions are an HttpOnly cookie
// holding a random token; the database stores only its hash.
//
// Cross-site request forgery (CSRF): another website could try to make a
// visitor's browser send requests with the visitor's cookie. Two defences:
// the cookie is SameSite=Lax (browsers do not attach it to cross-site POSTs),
// and every state-changing endpoint requires Content-Type: application/json,
// which a plain HTML form on another site cannot send.

const sessionCookie = "ss_session"

func (s *Server) registerAccountRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/signup", s.handleSignUp)
	mux.HandleFunc("POST /api/login", s.handleLogIn)
	mux.HandleFunc("POST /api/logout", s.handleLogOut)
	mux.HandleFunc("GET /api/me", s.handleMe)
	mux.HandleFunc("GET /api/rooms", s.handleMyRooms)
	mux.HandleFunc("POST /api/rooms", s.handleCreateRoom)
	mux.HandleFunc("GET /api/rooms/{id}", s.handleRoomInfo)
	mux.HandleFunc("GET /api/rooms/{id}/members", s.handleMembers)
	mux.HandleFunc("PUT /api/rooms/{id}/members/{username}", s.handleSetMember)
	mux.HandleFunc("DELETE /api/rooms/{id}/members/{username}", s.handleRemoveMember)
}

type credentials struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

func (s *Server) handleSignUp(w http.ResponseWriter, r *http.Request) {
	var c credentials
	if !s.allowLogin(w, r) || !decodeJSON(w, r, &c) {
		return
	}
	if _, err := s.opts.Accounts.SignUp(r.Context(), c.Username, c.Password); err != nil {
		writeAccountsError(w, err)
		return
	}
	s.startSession(w, r, c, http.StatusCreated)
}

func (s *Server) handleLogIn(w http.ResponseWriter, r *http.Request) {
	var c credentials
	if !s.allowLogin(w, r) || !decodeJSON(w, r, &c) {
		return
	}
	s.startSession(w, r, c, http.StatusOK)
}

func (s *Server) startSession(w http.ResponseWriter, r *http.Request, c credentials, status int) {
	token, user, err := s.opts.Accounts.LogIn(r.Context(), c.Username, c.Password)
	if err != nil {
		writeAccountsError(w, err)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookie,
		Value:    token,
		Path:     "/",
		MaxAge:   int(s.opts.Accounts.SessionTTL().Seconds()),
		HttpOnly: true,                 // page scripts cannot read it, so an XSS bug cannot steal it
		Secure:   s.isHTTPS(r),         // only sent over HTTPS when the site uses HTTPS
		SameSite: http.SameSiteLaxMode, // not sent on cross-site POSTs (CSRF)
	})
	writeJSON(w, status, map[string]any{"user": user})
}

func (s *Server) handleLogOut(w http.ResponseWriter, r *http.Request) {
	if !requireJSON(w, r) {
		return
	}
	if c, err := r.Cookie(sessionCookie); err == nil {
		s.opts.Accounts.LogOut(r.Context(), c.Value)
	}
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: "", Path: "/", MaxAge: -1,
		HttpOnly: true, Secure: s.isHTTPS(r), SameSite: http.SameSiteLaxMode})
	w.WriteHeader(http.StatusNoContent)
}

// handleMe returns the signed-in user, or "user": null for a guest. Not
// being signed in is a normal answer here, not an error.
func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"user": s.sessionUser(r)})
}

func (s *Server) handleMyRooms(w http.ResponseWriter, r *http.Request) {
	user := s.requireUser(w, r)
	if user == nil {
		return
	}
	rooms, err := s.opts.Accounts.Rooms(r.Context(), *user)
	if err != nil {
		writeAccountsError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"rooms": rooms})
}

func (s *Server) handleCreateRoom(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID      string `json:"id"`
		Private bool   `json:"private"`
	}
	user := s.requireUser(w, r)
	if user == nil || !decodeJSON(w, r, &req) {
		return
	}
	if err := s.opts.Accounts.CreateRoom(r.Context(), *user, req.ID, req.Private); err != nil {
		if errors.Is(err, accounts.ErrNotFound) {
			writeError(w, http.StatusBadRequest, "room ID: lowercase letters, digits and -")
			return
		}
		writeAccountsError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"id": req.ID, "private": req.Private, "role": "owner"})
}

func (s *Server) handleRoomInfo(w http.ResponseWriter, r *http.Request) {
	room, role, err := s.opts.Accounts.RoomInfo(r.Context(), s.sessionUser(r), r.PathValue("id"))
	if err != nil {
		writeAccountsError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"id": room.ID, "private": room.Private, "owner": room.OwnerName, "role": role,
	})
}

func (s *Server) handleMembers(w http.ResponseWriter, r *http.Request) {
	user := s.requireUser(w, r)
	if user == nil {
		return
	}
	list, err := s.opts.Accounts.Members(r.Context(), *user, r.PathValue("id"))
	if err != nil {
		writeAccountsError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"members": list})
}

func (s *Server) handleSetMember(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Role string `json:"role"`
	}
	user := s.requireUser(w, r)
	if user == nil || !decodeJSON(w, r, &req) {
		return
	}
	if err := s.opts.Accounts.SetMember(r.Context(), *user, r.PathValue("id"), r.PathValue("username"), req.Role); err != nil {
		writeAccountsError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleRemoveMember(w http.ResponseWriter, r *http.Request) {
	user := s.requireUser(w, r)
	if user == nil {
		return
	}
	if err := s.opts.Accounts.RemoveMember(r.Context(), *user, r.PathValue("id"), r.PathValue("username")); err != nil {
		writeAccountsError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ---- helpers ------------------------------------------------------------------

// sessionUser returns the signed-in user, or nil.
func (s *Server) sessionUser(r *http.Request) *accounts.User {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return nil
	}
	u, err := s.opts.Accounts.UserForSession(r.Context(), c.Value)
	if err != nil {
		return nil
	}
	return &u
}

func (s *Server) requireUser(w http.ResponseWriter, r *http.Request) *accounts.User {
	u := s.sessionUser(r)
	if u == nil {
		writeError(w, http.StatusUnauthorized, "sign in first")
	}
	return u
}

func (s *Server) isHTTPS(r *http.Request) bool {
	return r.TLS != nil || (s.opts.TrustProxy && r.Header.Get("X-Forwarded-Proto") == "https")
}

// clientIP is the address used for rate limiting. Behind a proxy every
// request comes from the proxy, so with TrustProxy we use the last address in
// X-Forwarded-For: the one our own proxy added, which a client cannot forge.
func (s *Server) clientIP(r *http.Request) string {
	if s.opts.TrustProxy {
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			parts := strings.Split(xff, ",")
			return strings.TrimSpace(parts[len(parts)-1])
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// allowLogin slows down password guessing: 10 attempts in a burst per IP
// address, then one every 6 seconds.
func (s *Server) allowLogin(w http.ResponseWriter, r *http.Request) bool {
	if s.loginLimiter.allow(s.clientIP(r), time.Now()) {
		return true
	}
	writeError(w, http.StatusTooManyRequests, "too many attempts, wait a minute")
	return false
}

func requireJSON(w http.ResponseWriter, r *http.Request) bool {
	if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		writeError(w, http.StatusUnsupportedMediaType, "send Content-Type: application/json")
		return false
	}
	return true
}

func decodeJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	if !requireJSON(w, r) {
		return false
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(v); err != nil {
		writeError(w, http.StatusBadRequest, "body must be valid JSON")
		return false
	}
	return true
}

// writeAccountsError maps service errors to HTTP statuses.
func writeAccountsError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, accounts.ErrInvalidUsername), errors.Is(err, accounts.ErrWeakPassword),
		errors.Is(err, accounts.ErrInvalidRole):
		writeError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, accounts.ErrBadCredentials):
		writeError(w, http.StatusUnauthorized, err.Error())
	case errors.Is(err, accounts.ErrForbidden):
		writeError(w, http.StatusForbidden, "you do not have access to this room")
	case errors.Is(err, accounts.ErrNotFound):
		writeError(w, http.StatusNotFound, "not found")
	case errors.Is(err, accounts.ErrUsernameTaken), errors.Is(err, accounts.ErrRoomExists):
		writeError(w, http.StatusConflict, err.Error())
	default:
		writeError(w, http.StatusInternalServerError, "something went wrong")
	}
}

// ipLimiter is a token bucket per IP address (see realtime/ratelimit.go for
// how a token bucket works). Old entries are dropped so the map cannot grow
// without limit.
type ipLimiter struct {
	mu          sync.Mutex
	rate, burst float64
	buckets     map[string]*ipBucket
	lastSweep   time.Time
}

type ipBucket struct {
	tokens float64
	last   time.Time
}

func newIPLimiter(perSecond, burst float64) *ipLimiter {
	return &ipLimiter{rate: perSecond, burst: burst, buckets: make(map[string]*ipBucket)}
}

func (l *ipLimiter) allow(ip string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if now.Sub(l.lastSweep) > time.Minute {
		for k, b := range l.buckets {
			if now.Sub(b.last) > 10*time.Minute {
				delete(l.buckets, k)
			}
		}
		l.lastSweep = now
	}
	b, ok := l.buckets[ip]
	if !ok {
		b = &ipBucket{tokens: l.burst, last: now}
		l.buckets[ip] = b
	}
	b.tokens = min(l.burst, b.tokens+now.Sub(b.last).Seconds()*l.rate)
	b.last = now
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}
