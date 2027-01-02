// Package config loads server settings from environment variables.
//
// Every setting has a safe default except the token secret, which must be
// provided in production. Set SYNCSTREAM_DEV=true for local development and a
// random secret is generated for you.
package config

import (
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// Config holds every setting the server reads at startup.
type Config struct {
	Addr        string // SYNCSTREAM_ADDR: address to listen on.
	DatabaseURL string // SYNCSTREAM_DATABASE_URL: Postgres URL. Empty means in-memory storage (dev only).
	DevMode     bool   // SYNCSTREAM_DEV: relaxes checks that only matter in production.

	TokenSecret []byte        // SYNCSTREAM_TOKEN_SECRET: HMAC key for signing connection tokens.
	TokenTTL    time.Duration // SYNCSTREAM_TOKEN_TTL: how long a token stays valid.
	APIKey      string        // SYNCSTREAM_API_KEY: if set, a backend sending X-API-Key may get a token for any user and role.

	AllowGuests bool // SYNCSTREAM_ALLOW_GUESTS: let people without an account join rooms that allow it (default true).
	TrustProxy  bool // SYNCSTREAM_TRUST_PROXY: running behind our own proxy; trust X-Forwarded-For/-Proto.

	AllowedOrigins []string // SYNCSTREAM_ALLOWED_ORIGINS: comma-separated; empty means same host only.
	MaxConnections int      // SYNCSTREAM_MAX_CONNECTIONS: soft cap on open WebSockets per server.

	MaxRoomMembers  int           // SYNCSTREAM_MAX_ROOM_MEMBERS: connections allowed in one room.
	SendBuffer      int           // SYNCSTREAM_SEND_BUFFER: reliable messages queued per client before it counts as too slow.
	RoomIdleTimeout time.Duration // SYNCSTREAM_ROOM_IDLE_TIMEOUT: how long an empty room stays in memory.

	ShutdownTimeout time.Duration // SYNCSTREAM_SHUTDOWN_TIMEOUT: upper bound for graceful shutdown.

	DebugAddr string // SYNCSTREAM_DEBUG_ADDR: if set, serve Go profiling (pprof) here, e.g. localhost:6060.

	InstanceID string // SYNCSTREAM_INSTANCE_ID: unique name of this server; default is hostname plus a random suffix.
}

// minSecretBytes is the shortest token secret we accept. 32 bytes matches the
// output size of SHA-256, which is what HMAC-SHA256 is built on.
const minSecretBytes = 32

// Load reads the environment and returns a validated Config.
func Load() (Config, error) {
	return load(os.Getenv)
}

// load takes the lookup function as a parameter so tests can pass a fake
// environment instead of changing real environment variables.
func load(getenv func(string) string) (Config, error) {
	var errs []error
	e := env{getenv: getenv, errs: &errs}

	cfg := Config{
		Addr:            e.str("SYNCSTREAM_ADDR", ":8080"),
		DatabaseURL:     e.str("SYNCSTREAM_DATABASE_URL", ""),
		DevMode:         e.boolean("SYNCSTREAM_DEV", false),
		TokenTTL:        e.duration("SYNCSTREAM_TOKEN_TTL", 60*time.Second),
		APIKey:          e.str("SYNCSTREAM_API_KEY", ""),
		AllowGuests:     e.boolean("SYNCSTREAM_ALLOW_GUESTS", true),
		TrustProxy:      e.boolean("SYNCSTREAM_TRUST_PROXY", false),
		AllowedOrigins:  e.list("SYNCSTREAM_ALLOWED_ORIGINS"),
		MaxConnections:  e.integer("SYNCSTREAM_MAX_CONNECTIONS", 10000),
		MaxRoomMembers:  e.integer("SYNCSTREAM_MAX_ROOM_MEMBERS", 50),
		SendBuffer:      e.integer("SYNCSTREAM_SEND_BUFFER", 256),
		RoomIdleTimeout: e.duration("SYNCSTREAM_ROOM_IDLE_TIMEOUT", 30*time.Second),
		ShutdownTimeout: e.duration("SYNCSTREAM_SHUTDOWN_TIMEOUT", 20*time.Second),
		DebugAddr:       e.str("SYNCSTREAM_DEBUG_ADDR", ""),
		InstanceID:      e.str("SYNCSTREAM_INSTANCE_ID", ""),
	}

	secret := getenv("SYNCSTREAM_TOKEN_SECRET")
	switch {
	case secret != "" && len(secret) < minSecretBytes:
		errs = append(errs, fmt.Errorf("SYNCSTREAM_TOKEN_SECRET must be at least %d bytes", minSecretBytes))
	case secret != "":
		cfg.TokenSecret = []byte(secret)
	case cfg.DevMode:
		// Dev only: a fresh random secret on every start. Tokens issued before
		// a restart stop working, which is fine because they expire in a minute anyway.
		cfg.TokenSecret = make([]byte, minSecretBytes)
		if _, err := rand.Read(cfg.TokenSecret); err != nil {
			errs = append(errs, fmt.Errorf("generate dev token secret: %w", err))
		}
	default:
		errs = append(errs, errors.New("SYNCSTREAM_TOKEN_SECRET is required (or set SYNCSTREAM_DEV=true for local development)"))
	}

	if cfg.TokenTTL <= 0 {
		errs = append(errs, errors.New("SYNCSTREAM_TOKEN_TTL must be positive"))
	}
	for name, v := range map[string]int{
		"SYNCSTREAM_MAX_CONNECTIONS":  cfg.MaxConnections,
		"SYNCSTREAM_MAX_ROOM_MEMBERS": cfg.MaxRoomMembers,
		"SYNCSTREAM_SEND_BUFFER":      cfg.SendBuffer,
	} {
		if v <= 0 {
			errs = append(errs, fmt.Errorf("%s must be positive", name))
		}
	}

	if err := errors.Join(errs...); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// env wraps the lookup function and collects parse errors so that Load can
// report every bad setting at once instead of one per restart.
type env struct {
	getenv func(string) string
	errs   *[]error
}

func (e env) str(key, def string) string {
	if v := strings.TrimSpace(e.getenv(key)); v != "" {
		return v
	}
	return def
}

func (e env) integer(key string, def int) int {
	v := strings.TrimSpace(e.getenv(key))
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		*e.errs = append(*e.errs, fmt.Errorf("%s: %q is not a whole number", key, v))
		return def
	}
	return n
}

func (e env) duration(key string, def time.Duration) time.Duration {
	v := strings.TrimSpace(e.getenv(key))
	if v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		*e.errs = append(*e.errs, fmt.Errorf("%s: %q is not a duration like 30s or 5m", key, v))
		return def
	}
	return d
}

func (e env) boolean(key string, def bool) bool {
	v := strings.TrimSpace(e.getenv(key))
	if v == "" {
		return def
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		*e.errs = append(*e.errs, fmt.Errorf("%s: %q is not true or false", key, v))
		return def
	}
	return b
}

func (e env) list(key string) []string {
	var out []string
	for _, part := range strings.Split(e.getenv(key), ",") {
		if p := strings.TrimSpace(part); p != "" {
			out = append(out, p)
		}
	}
	return out
}
