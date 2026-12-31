// Package config loads server settings from environment variables.
//
// Every setting has a safe default except the token secret, which must be
// provided in production. Set TANDEM_DEV=true for local development and a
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
	Addr        string // TANDEM_ADDR: address to listen on.
	DatabaseURL string // TANDEM_DATABASE_URL: Postgres URL. Empty means in-memory storage (dev only).
	DevMode     bool   // TANDEM_DEV: relaxes checks that only matter in production.

	TokenSecret []byte        // TANDEM_TOKEN_SECRET: HMAC key for signing connection tokens.
	TokenTTL    time.Duration // TANDEM_TOKEN_TTL: how long a token stays valid.
	APIKey      string        // TANDEM_API_KEY: if set, POST /api/token requires header X-API-Key.

	AllowedOrigins []string // TANDEM_ALLOWED_ORIGINS: comma-separated; empty means same host only.
	MaxConnections int      // TANDEM_MAX_CONNECTIONS: soft cap on open WebSockets per server.

	MaxRoomMembers  int           // TANDEM_MAX_ROOM_MEMBERS: connections allowed in one room.
	SendBuffer      int           // TANDEM_SEND_BUFFER: reliable messages queued per client before it counts as too slow.
	RoomIdleTimeout time.Duration // TANDEM_ROOM_IDLE_TIMEOUT: how long an empty room stays in memory.

	ShutdownTimeout time.Duration // TANDEM_SHUTDOWN_TIMEOUT: upper bound for graceful shutdown.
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
		Addr:            e.str("TANDEM_ADDR", ":8080"),
		DatabaseURL:     e.str("TANDEM_DATABASE_URL", ""),
		DevMode:         e.boolean("TANDEM_DEV", false),
		TokenTTL:        e.duration("TANDEM_TOKEN_TTL", 60*time.Second),
		APIKey:          e.str("TANDEM_API_KEY", ""),
		AllowedOrigins:  e.list("TANDEM_ALLOWED_ORIGINS"),
		MaxConnections:  e.integer("TANDEM_MAX_CONNECTIONS", 10000),
		MaxRoomMembers:  e.integer("TANDEM_MAX_ROOM_MEMBERS", 50),
		SendBuffer:      e.integer("TANDEM_SEND_BUFFER", 256),
		RoomIdleTimeout: e.duration("TANDEM_ROOM_IDLE_TIMEOUT", 30*time.Second),
		ShutdownTimeout: e.duration("TANDEM_SHUTDOWN_TIMEOUT", 20*time.Second),
	}

	secret := getenv("TANDEM_TOKEN_SECRET")
	switch {
	case secret != "" && len(secret) < minSecretBytes:
		errs = append(errs, fmt.Errorf("TANDEM_TOKEN_SECRET must be at least %d bytes", minSecretBytes))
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
		errs = append(errs, errors.New("TANDEM_TOKEN_SECRET is required (or set TANDEM_DEV=true for local development)"))
	}

	if cfg.TokenTTL <= 0 {
		errs = append(errs, errors.New("TANDEM_TOKEN_TTL must be positive"))
	}
	for name, v := range map[string]int{
		"TANDEM_MAX_CONNECTIONS":  cfg.MaxConnections,
		"TANDEM_MAX_ROOM_MEMBERS": cfg.MaxRoomMembers,
		"TANDEM_SEND_BUFFER":      cfg.SendBuffer,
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
