package domain

import (
	"errors"
	"strings"
	"time"
	"unicode"

	"github.com/kwegofx/kwegofx/internal/platform/id"
)

const (
	AccessTTL  = 15 * time.Minute
	RefreshTTL = 30 * 24 * time.Hour
	// MaxSessionLifetime is the absolute age of a session whatever the activity: rotation slides the
	// refresh expiry forward but never past this, so a stolen session cannot live forever.
	MaxSessionLifetime = 90 * 24 * time.Hour
)

var (
	ErrSessionInvalid = errors.New("identity: session is not valid")
	ErrRefreshReused  = errors.New("identity: refresh token was already used; the session is revoked")
)

// Session is one sign-in on one device. Access and refresh tokens are opaque; only their hashes
// are stored. The refresh token rotates on every use; the store remembers every spent one.
type Session struct {
	ID             id.ID
	Party          id.ID
	AccessHash     []byte
	AccessExpires  time.Time
	RefreshHash    []byte
	RefreshExpires time.Time
	DeviceLabel    string
	CreatedAt      time.Time
	RevokedAt      *time.Time
	Version        int64
}

// CleanDevice trims a client-supplied device label, drops control characters and caps it at 100 runes.
func CleanDevice(s string) string {
	out := make([]rune, 0, len(s))
	for _, r := range strings.TrimSpace(s) {
		if unicode.IsControl(r) {
			continue
		}
		out = append(out, r)
		if len(out) == 100 {
			break
		}
	}
	return string(out)
}

func NewSession(sid, party id.ID, access, refresh []byte, device string, now time.Time) Session {
	return Session{ID: sid, Party: party, AccessHash: access, AccessExpires: now.Add(AccessTTL),
		RefreshHash: refresh, RefreshExpires: now.Add(RefreshTTL), DeviceLabel: CleanDevice(device), CreatedAt: now}
}

func (s Session) Revoked() bool { return s.RevokedAt != nil }

// AccessValid says whether the access token may be used now.
func (s Session) AccessValid(now time.Time) bool { return !s.Revoked() && now.Before(s.AccessExpires) }

// Rotate issues new tokens in place of the old pair. The caller has already matched the presented
// refresh token against RefreshHash. The expiry slides forward by RefreshTTL but never beyond
// CreatedAt+MaxSessionLifetime. The replaced token is remembered by the store (the spent set), so
// presenting it again, now or after further rotations, is recognised as reuse.
func (s Session) Rotate(access, refresh []byte, now time.Time) (Session, error) {
	hardStop := s.CreatedAt.Add(MaxSessionLifetime)
	if s.Revoked() || !now.Before(s.RefreshExpires) || !now.Before(hardStop) {
		return Session{}, ErrSessionInvalid
	}
	s.RefreshHash = refresh
	s.AccessHash, s.AccessExpires = access, now.Add(AccessTTL)
	s.RefreshExpires = now.Add(RefreshTTL)
	if s.RefreshExpires.After(hardStop) {
		s.RefreshExpires = hardStop
	}
	return s, nil
}

func (s Session) Revoke(now time.Time) Session {
	if s.RevokedAt == nil {
		s.RevokedAt = &now
	}
	return s
}
