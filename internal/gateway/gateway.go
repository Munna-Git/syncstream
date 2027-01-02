// Package gateway is the HTTP front door: it issues tokens, upgrades
// WebSocket connections, serves the web page, and answers health checks.
// It contains no collaboration logic; that all lives in realtime.
package gateway

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"

	"github.com/Munna-Git/syncstream/internal/accounts"
	"github.com/Munna-Git/syncstream/internal/auth"
	"github.com/Munna-Git/syncstream/internal/metrics"
	"github.com/Munna-Git/syncstream/internal/protocol"
	"github.com/Munna-Git/syncstream/internal/realtime"
)

// Pinger is anything whose health can be checked, such as the database.
type Pinger interface {
	Ping(ctx context.Context) error
}

// Options configures the gateway.
type Options struct {
	Accounts       *accounts.Service // sign-up, login, sessions and room permissions (required)
	AllowGuests    bool              // let people without an account join rooms that allow it
	TrustProxy     bool              // behind our own proxy: trust X-Forwarded-For and X-Forwarded-Proto
	APIKey         string            // if set, a backend sending X-API-Key may get a token for any user and role
	AllowedOrigins []string          // browser origins allowed to open WebSockets; empty = same host only
	MaxConnections int
	Realtime       realtime.Config
	WebFiles       fs.FS // static files for the browser client; nil to serve none
}

// writeBufferPool is shared by every connection on this server.
var writeBufferPool = &sync.Pool{}

// Server holds the HTTP handlers.
type Server struct {
	opts         Options
	loginLimiter *ipLimiter
	hub          *realtime.Hub
	issuer       *auth.Issuer
	db           Pinger
	log          *slog.Logger
	upgrader     websocket.Upgrader
	ready        atomic.Bool
}

// New builds a gateway. Call SetReady(true) once the server is listening.
func New(opts Options, hub *realtime.Hub, issuer *auth.Issuer, db Pinger, log *slog.Logger) *Server {
	s := &Server{opts: opts, hub: hub, issuer: issuer, db: db, log: log,
		loginLimiter: newIPLimiter(1.0/6, 10)}
	s.upgrader = websocket.Upgrader{
		// Memory per connection matters when there are thousands of them.
		// The read buffer lives as long as the connection, so it is kept
		// small; bigger messages still work, they are just read in more
		// steps. Write buffers come from a shared pool and are only held
		// while a message is being written, so idle connections hold none.
		ReadBufferSize:  1024,
		WriteBufferSize: 4096,
		WriteBufferPool: writeBufferPool,
		CheckOrigin:     s.checkOrigin,
	}
	return s
}

// SetReady controls what /readyz reports. It is set to false at the start of
// shutdown so a load balancer stops sending new users here.
func (s *Server) SetReady(ok bool) { s.ready.Store(ok) }

// Handler returns all routes.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/token", s.handleToken)
	s.registerAccountRoutes(mux)
	mux.HandleFunc("GET /ws", s.handleWebSocket)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("ok\n")) })
	mux.HandleFunc("GET /readyz", s.handleReady)
	mux.Handle("GET /metrics", metrics.Handler())
	if s.opts.WebFiles != nil {
		mux.Handle("GET /", http.FileServerFS(s.opts.WebFiles))
	}
	return mux
}

type tokenRequest struct {
	Room string `json:"room"`
	Name string `json:"name"` // guests: display name, becomes guest-<name>
	User string `json:"user"` // API-key callers only
	Role string `json:"role"` // API-key callers only; default editor
}

type tokenResponse struct {
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expires_at"`
	User      string    `json:"user"`
	Role      string    `json:"role"`
}

// handleToken issues a short-lived token for one room. Who you are decides
// your name and role, in this order:
//
//  1. a backend with the right X-API-Key: any user and role it asks for
//  2. a signed-in user (session cookie): their username, role from room permissions
//  3. a guest (if allowed): guest-<name>, only for rooms open to guests
func (s *Server) handleToken(w http.ResponseWriter, r *http.Request) {
	var req tokenRequest
	if !decodeJSON(w, r, &req) {
		return
	}

	if key := r.Header.Get("X-API-Key"); key != "" && s.opts.APIKey != "" {
		// Constant-time comparison, for the same reason as in auth.Verify.
		if subtle.ConstantTimeCompare([]byte(key), []byte(s.opts.APIKey)) != 1 {
			writeError(w, http.StatusUnauthorized, "wrong X-API-Key")
			return
		}
		role := req.Role
		if role == "" {
			role = auth.RoleEditor
		}
		s.issue(w, req.User, req.Room, role)
		return
	}

	if !auth.ValidRoom(req.Room) {
		writeError(w, http.StatusBadRequest, "room: lowercase letters, digits and -")
		return
	}
	user := s.sessionUser(r)
	name := ""
	if user != nil {
		name = user.Username
	} else {
		if !s.opts.AllowGuests {
			writeError(w, http.StatusUnauthorized, "sign in to join rooms")
			return
		}
		var err error
		if name, err = accounts.GuestName(req.Name); err != nil {
			writeError(w, http.StatusBadRequest, "name: 1-26 letters, digits, - or _")
			return
		}
	}
	role, err := s.opts.Accounts.RoleIn(r.Context(), user, req.Room)
	if errors.Is(err, accounts.ErrForbidden) && user == nil {
		writeError(w, http.StatusForbidden, "this room is private: sign in with an invited account")
		return
	}
	if err != nil {
		writeAccountsError(w, err)
		return
	}
	s.issue(w, name, req.Room, role)
}

func (s *Server) issue(w http.ResponseWriter, user, room, role string) {
	token, exp, err := s.issuer.Issue(user, room, role)
	if errors.Is(err, auth.ErrInvalidName) {
		writeError(w, http.StatusBadRequest, "user: 1-32 letters, digits, - or _; room: lowercase letters, digits and -; role: owner, editor or viewer")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not issue token")
		return
	}
	writeJSON(w, http.StatusOK, tokenResponse{Token: token, ExpiresAt: exp, User: user, Role: role})
}

// handleWebSocket checks the token, upgrades the connection, and hands it to
// realtime. Browsers cannot set headers on a WebSocket request, so the token
// travels in the query string; its one-minute lifetime limits the harm if a
// URL ends up in a log.
func (s *Server) handleWebSocket(w http.ResponseWriter, r *http.Request) {
	if s.hub.Closing() {
		http.Error(w, "server is restarting", http.StatusServiceUnavailable)
		return
	}
	// A soft limit: two requests can both pass this check at once. That is
	// acceptable for protecting memory; an exact limit would need a lock on
	// every connect.
	if metrics.ConnectionsActive.Value() >= int64(s.opts.MaxConnections) {
		http.Error(w, "server is full", http.StatusServiceUnavailable)
		return
	}
	claims, tokenErr := s.issuer.Verify(r.URL.Query().Get("token"))

	conn, err := s.upgrader.Upgrade(w, r, nil)
	if err != nil {
		return // Upgrade has already written an HTTP error
	}
	if tokenErr != nil {
		// Browsers cannot read the HTTP status of a failed WebSocket
		// handshake, so we accept the connection and close it with a code
		// the page can see: 4001 means "fetch a new token".
		msg := websocket.FormatCloseMessage(protocol.CloseBadToken, "invalid or expired token")
		conn.WriteControl(websocket.CloseMessage, msg, time.Now().Add(time.Second))
		conn.Close()
		return
	}

	client := realtime.NewClient(conn, claims.User, claims.Room, claims.Role, s.opts.Realtime, s.log)
	// Run the connection on its own goroutine and return from the handler.
	// While a handler runs, net/http keeps that connection's request state
	// and its 4 KB read buffer alive; after a hijack nothing needs them, so
	// returning frees about 8 KB per connection (measured with pprof). The
	// request context ends when we return, so Serve gets its own.
	go client.Serve(context.Background(), s.hub)
}

func (s *Server) handleReady(w http.ResponseWriter, r *http.Request) {
	if !s.ready.Load() {
		http.Error(w, "not ready", http.StatusServiceUnavailable)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), time.Second)
	defer cancel()
	if err := s.db.Ping(ctx); err != nil {
		http.Error(w, "database unreachable", http.StatusServiceUnavailable)
		return
	}
	w.Write([]byte("ready\n"))
}

// checkOrigin stops other websites from opening WebSockets to us using a
// visitor's browser ("cross-site WebSocket hijacking").
func (s *Server) checkOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true // not a browser (curl, the load generator)
	}
	if len(s.opts.AllowedOrigins) == 0 {
		u, err := url.Parse(origin)
		return err == nil && strings.EqualFold(u.Host, r.Host)
	}
	for _, allowed := range s.opts.AllowedOrigins {
		if allowed == "*" || strings.EqualFold(allowed, origin) {
			return true
		}
	}
	return false
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
