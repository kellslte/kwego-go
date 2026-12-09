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
)

var (
	ErrSessionInvalid = errors.New("identity: session is not valid")
	ErrRefreshReused  = errors.New("identity: refresh token was already used; the session is revoked")
)

// Session is one sign-in on one device. Access and refresh tokens are opaque; only
// their hashes are stored. The refresh token rotates on every use: the hash of the
// previous one is kept so presenting it again is recognised as reuse.
type Session struct {
	ID              id.ID
	Party           id.ID
	AccessHash      []byte
	AccessExpires   time.Time
	RefreshHash     []byte
	PrevRefreshHash []byte // the token this one replaced; nil until the first rotation
	RefreshExpires  time.Time
	DeviceLabel     string
	CreatedAt       time.Time
	RevokedAt       *time.Time
	Version         int64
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
	device = CleanDevice(device)
	return Session{ID: sid, Party: party, AccessHash: access, AccessExpires: now.Add(AccessTTL),
		RefreshHash: refresh, RefreshExpires: now.Add(RefreshTTL), DeviceLabel: device, CreatedAt: now}
}

func (s Session) Revoked() bool { return s.RevokedAt != nil }

// AccessValid says whether the access token may be used now.
func (s Session) AccessValid(now time.Time) bool { return !s.Revoked() && now.Before(s.AccessExpires) }

// Rotate issues new tokens in place of the old pair. The caller has already matched the
// presented refresh token against RefreshHash (a match against PrevRefreshHash is reuse,
// handled by Revoke). Expiry is absolute: rotation does not extend the refresh lifetime
// beyond a fresh RefreshTTL from now, so an idle session still ends.
func (s Session) Rotate(access, refresh []byte, now time.Time) (Session, error) {
	if s.Revoked() || !now.Before(s.RefreshExpires) {
		return Session{}, ErrSessionInvalid
	}
	s.PrevRefreshHash, s.RefreshHash = s.RefreshHash, refresh
	s.AccessHash, s.AccessExpires = access, now.Add(AccessTTL)
	s.RefreshExpires = now.Add(RefreshTTL)
	return s, nil
}

func (s Session) Revoke(now time.Time) Session {
	if s.RevokedAt == nil {
		s.RevokedAt = &now
	}
	return s
}
