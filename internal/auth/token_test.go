package auth

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func newTestIssuer(now time.Time) *Issuer {
	i := NewIssuer([]byte(strings.Repeat("k", 32)), time.Minute)
	i.now = func() time.Time { return now }
	return i
}

func TestIssueAndVerify(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	i := newTestIssuer(now)

	tok, exp, err := i.Issue("asha", "design-review", RoleViewer)
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}
	if !exp.Equal(now.Add(time.Minute)) {
		t.Errorf("exp = %v, want %v", exp, now.Add(time.Minute))
	}
	c, err := i.Verify(tok)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if c.User != "asha" || c.Room != "design-review" || c.Role != RoleViewer {
		t.Errorf("claims = %+v", c)
	}
}

func TestVerifyRejects(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	i := newTestIssuer(now)
	good, _, _ := i.Issue("asha", "room-1", RoleEditor)
	body, _, _ := strings.Cut(good, ".")

	other := NewIssuer([]byte(strings.Repeat("x", 32)), time.Minute)
	other.now = i.now
	forged, _, _ := other.Issue("asha", "room-1", RoleEditor)

	later := newTestIssuer(now.Add(2 * time.Minute))

	tests := []struct {
		name   string
		issuer *Issuer
		token  string
		want   error
	}{
		{"empty", i, "", ErrMalformed},
		{"no dot", i, "abc", ErrMalformed},
		{"three parts", i, good + ".x", ErrMalformed},
		{"bad base64 signature", i, body + ".!!!", ErrMalformed},
		{"signed with another secret", i, forged, ErrBadSignature},
		{"payload changed", i, "eyJ1IjoibWFsbG9yeSJ9." + strings.SplitN(good, ".", 2)[1], ErrBadSignature},
		{"expired", later, good, ErrExpired},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := tt.issuer.Verify(tt.token); !errors.Is(err, tt.want) {
				t.Fatalf("err = %v, want %v", err, tt.want)
			}
		})
	}
}

func TestIssueRejectsBadNames(t *testing.T) {
	i := newTestIssuer(time.Now())
	for _, tc := range []struct{ user, room, role string }{
		{"", "room", RoleEditor},
		{"has space", "room", RoleEditor},
		{strings.Repeat("a", 33), "room", RoleEditor},
		{"asha", "Upper", RoleEditor},
		{"asha", "-starts-with-dash", RoleEditor},
		{"asha", "", RoleEditor},
		{"asha", "room", "admin"},
		{"asha", "room", ""},
	} {
		if _, _, err := i.Issue(tc.user, tc.room, tc.role); !errors.Is(err, ErrInvalidName) {
			t.Errorf("Issue(%q, %q, %q) err = %v, want ErrInvalidName", tc.user, tc.room, tc.role, err)
		}
	}
}
