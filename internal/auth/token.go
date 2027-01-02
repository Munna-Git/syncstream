// Package auth issues and verifies short-lived connection tokens.
//
// A token says "user U may join room R with role O until time E". It is signed with
// HMAC-SHA256 so the server can check it without a database lookup:
//
//	base64url(json claims) + "." + base64url(HMAC-SHA256(secret, first part))
//
// This is the same idea as a JWT, without the extra header and algorithm
// choices that have caused real JWT vulnerabilities.
package auth

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"time"
)

// Errors returned by Verify. Callers can match them with errors.Is.
var (
	ErrMalformed    = errors.New("auth: malformed token")
	ErrBadSignature = errors.New("auth: bad signature")
	ErrExpired      = errors.New("auth: token expired")
	ErrInvalidName  = errors.New("auth: invalid user, room or role")
)

// Roles a token can grant. The server decides the role when it issues the
// token (from accounts and room permissions); the room enforces it.
const (
	RoleOwner  = "owner"
	RoleEditor = "editor"
	RoleViewer = "viewer"
)

// ValidRole reports whether s is one of the roles above.
func ValidRole(s string) bool { return s == RoleOwner || s == RoleEditor || s == RoleViewer }

// Claims is what a token proves.
type Claims struct {
	User string `json:"u"`
	Room string `json:"r"`
	Role string `json:"o"`
	Exp  int64  `json:"e"` // expiry, Unix seconds
}

var (
	userPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,32}$`)
	roomPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)
)

// ValidUser reports whether s can be used as a display name.
func ValidUser(s string) bool { return userPattern.MatchString(s) }

// ValidRoom reports whether s can be used as a room ID.
func ValidRoom(s string) bool { return roomPattern.MatchString(s) }

// Issuer signs and checks tokens with one secret.
type Issuer struct {
	secret []byte
	ttl    time.Duration
	now    func() time.Time // replaced in tests to control the clock
}

// NewIssuer returns an Issuer whose tokens are valid for ttl.
func NewIssuer(secret []byte, ttl time.Duration) *Issuer {
	return &Issuer{secret: secret, ttl: ttl, now: time.Now}
}

var b64 = base64.RawURLEncoding

// Issue returns a signed token for user in room with role, and when it expires.
func (i *Issuer) Issue(user, room, role string) (string, time.Time, error) {
	if !ValidUser(user) || !ValidRoom(room) || !ValidRole(role) {
		return "", time.Time{}, ErrInvalidName
	}
	exp := i.now().Add(i.ttl)
	payload, err := json.Marshal(Claims{User: user, Room: room, Role: role, Exp: exp.Unix()})
	if err != nil {
		return "", time.Time{}, err
	}
	body := b64.EncodeToString(payload)
	return body + "." + b64.EncodeToString(i.sign(body)), exp, nil
}

// Verify checks the signature and expiry and returns the claims.
func (i *Issuer) Verify(token string) (Claims, error) {
	body, sig, ok := strings.Cut(token, ".")
	if !ok || body == "" || sig == "" || strings.Contains(sig, ".") {
		return Claims{}, ErrMalformed
	}
	gotSig, err := b64.DecodeString(sig)
	if err != nil {
		return Claims{}, ErrMalformed
	}
	// hmac.Equal takes the same time whether the first byte or the last byte
	// differs, so an attacker cannot guess the signature byte by byte by
	// timing our responses.
	if !hmac.Equal(gotSig, i.sign(body)) {
		return Claims{}, ErrBadSignature
	}
	payload, err := b64.DecodeString(body)
	if err != nil {
		return Claims{}, ErrMalformed
	}
	var c Claims
	if err := json.Unmarshal(payload, &c); err != nil {
		return Claims{}, ErrMalformed
	}
	if i.now().Unix() >= c.Exp {
		return Claims{}, ErrExpired
	}
	// The signature already proves we issued these names, but checking again
	// keeps this function safe even if Issue's rules change later.
	if !ValidUser(c.User) || !ValidRoom(c.Room) || !ValidRole(c.Role) {
		return Claims{}, ErrInvalidName
	}
	return c, nil
}

func (i *Issuer) sign(body string) []byte {
	mac := hmac.New(sha256.New, i.secret)
	mac.Write([]byte(body))
	return mac.Sum(nil)
}
