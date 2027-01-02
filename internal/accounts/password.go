package accounts

import (
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"fmt"
	"strconv"
	"strings"
)

// DefaultIterations is the PBKDF2-HMAC-SHA256 work factor recommended by
// OWASP (2023). Each login costs this many SHA-256 rounds, so guessing
// passwords from a stolen database is slow, while one login stays well under
// a second.
const DefaultIterations = 600_000

const (
	saltBytes = 16
	keyBytes  = 32
)

var b64 = base64.RawStdEncoding

// HashPassword returns a self-describing hash:
//
//	pbkdf2-sha256$<iterations>$<salt>$<key>
//
// A random salt per password means two users with the same password get
// different hashes, and precomputed tables are useless. Storing the
// iteration count lets it be raised later without breaking old hashes.
//
// PBKDF2 is in Go's standard library (crypto/pbkdf2). bcrypt and argon2 are
// stronger against GPU attacks but live in golang.org/x/crypto; PBKDF2 with
// a high iteration count is the standard-library choice and is FIPS-approved.
func HashPassword(password string, iterations int) (string, error) {
	salt := make([]byte, saltBytes)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	key, err := pbkdf2.Key(sha256.New, password, salt, iterations, keyBytes)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("pbkdf2-sha256$%d$%s$%s", iterations, b64.EncodeToString(salt), b64.EncodeToString(key)), nil
}

// CheckPassword reports whether password matches an encoded hash.
func CheckPassword(password, encoded string) bool {
	parts := strings.Split(encoded, "$")
	if len(parts) != 4 || parts[0] != "pbkdf2-sha256" {
		return false
	}
	iterations, err := strconv.Atoi(parts[1])
	if err != nil || iterations < 1 {
		return false
	}
	salt, err1 := b64.DecodeString(parts[2])
	want, err2 := b64.DecodeString(parts[3])
	if err1 != nil || err2 != nil {
		return false
	}
	got, err := pbkdf2.Key(sha256.New, password, salt, iterations, len(want))
	if err != nil {
		return false
	}
	// Constant time, so response timing reveals nothing about the hash.
	return subtle.ConstantTimeCompare(got, want) == 1
}
