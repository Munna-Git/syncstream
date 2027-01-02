package config

import (
	"strings"
	"testing"
	"time"
)

// fakeEnv turns a map into a getenv function.
func fakeEnv(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestDefaultsInDevMode(t *testing.T) {
	cfg, err := load(fakeEnv(map[string]string{"SYNCSTREAM_DEV": "true"}))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.Addr != ":8080" || cfg.MaxRoomMembers != 50 || cfg.SendBuffer != 256 {
		t.Errorf("unexpected defaults: %+v", cfg)
	}
	if len(cfg.TokenSecret) != minSecretBytes {
		t.Errorf("dev mode should generate a %d-byte secret, got %d", minSecretBytes, len(cfg.TokenSecret))
	}
	if !cfg.AllowGuests || cfg.TrustProxy {
		t.Errorf("defaults: AllowGuests=%v TrustProxy=%v, want true and false", cfg.AllowGuests, cfg.TrustProxy)
	}
	if cfg.DebugAddr != "" {
		t.Errorf("profiling must be off by default, got DebugAddr %q", cfg.DebugAddr)
	}
	if cfg.TokenTTL != time.Minute {
		t.Errorf("TokenTTL = %v, want 1m", cfg.TokenTTL)
	}
}

func TestOverrides(t *testing.T) {
	cfg, err := load(fakeEnv(map[string]string{
		"SYNCSTREAM_TOKEN_SECRET":     strings.Repeat("s", 32),
		"SYNCSTREAM_ADDR":             ":9000",
		"SYNCSTREAM_SEND_BUFFER":      "64",
		"SYNCSTREAM_TOKEN_TTL":        "2m",
		"SYNCSTREAM_ALLOWED_ORIGINS":  "https://a.com, https://b.com ,",
		"SYNCSTREAM_MAX_ROOM_MEMBERS": "10",
	}))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.Addr != ":9000" || cfg.SendBuffer != 64 || cfg.TokenTTL != 2*time.Minute || cfg.MaxRoomMembers != 10 {
		t.Errorf("overrides not applied: %+v", cfg)
	}
	if len(cfg.AllowedOrigins) != 2 || cfg.AllowedOrigins[1] != "https://b.com" {
		t.Errorf("AllowedOrigins = %q", cfg.AllowedOrigins)
	}
}

func TestErrors(t *testing.T) {
	tests := []struct {
		name string
		env  map[string]string
		want string
	}{
		{"missing secret in production", map[string]string{}, "SYNCSTREAM_TOKEN_SECRET is required"},
		{"short secret", map[string]string{"SYNCSTREAM_TOKEN_SECRET": "short"}, "at least 32 bytes"},
		{"bad number", map[string]string{"SYNCSTREAM_DEV": "true", "SYNCSTREAM_SEND_BUFFER": "lots"}, "not a whole number"},
		{"bad duration", map[string]string{"SYNCSTREAM_DEV": "true", "SYNCSTREAM_TOKEN_TTL": "soon"}, "not a duration"},
		{"zero buffer", map[string]string{"SYNCSTREAM_DEV": "true", "SYNCSTREAM_SEND_BUFFER": "0"}, "must be positive"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := load(fakeEnv(tt.env))
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v, want it to contain %q", err, tt.want)
			}
		})
	}
}
