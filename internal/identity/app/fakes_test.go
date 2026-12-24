package app_test

import (
	"bytes"
	"context"
	"errors"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kwegofx/kwegofx/internal/identity/app"
	"github.com/kwegofx/kwegofx/internal/identity/domain"
	"github.com/kwegofx/kwegofx/internal/platform/id"
)

// memStore is an in-memory app.Store with the same semantics as the PostgreSQL one.
type memStore struct {
	mu       sync.Mutex
	parties  map[id.ID]domain.Party
	byEmail  map[string]id.ID
	creds    map[id.ID]domain.Credential
	chals    map[[2]string]domain.Challenge
	sessions map[id.ID]domain.Session
	spent    map[string]id.ID // every refresh hash a session has used, by session
}

func newMemStore() *memStore {
	return &memStore{parties: map[id.ID]domain.Party{}, byEmail: map[string]id.ID{}, creds: map[id.ID]domain.Credential{},
		chals: map[[2]string]domain.Challenge{}, sessions: map[id.ID]domain.Session{}, spent: map[string]id.ID{}}
}

func ck(p id.ID, pu domain.Purpose) [2]string { return [2]string{p.String(), string(pu)} }

func (m *memStore) InsertParty(_ context.Context, p domain.Party, c domain.Credential, ch domain.Challenge) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.byEmail[p.Email]; ok {
		return app.ErrEmailTaken
	}
	m.parties[p.ID], m.byEmail[p.Email], m.creds[p.ID] = p, p.ID, c
	m.chals[ck(ch.Party, ch.Purpose)] = ch
	return nil
}
func (m *memStore) GetParty(_ context.Context, i id.ID) (domain.Party, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.parties[i]
	if !ok {
		return domain.Party{}, app.ErrNotFound
	}
	return p, nil
}
func (m *memStore) GetPartyByEmail(ctx context.Context, e string) (domain.Party, error) {
	m.mu.Lock()
	i, ok := m.byEmail[e]
	m.mu.Unlock()
	if !ok {
		return domain.Party{}, app.ErrNotFound
	}
	return m.GetParty(ctx, i)
}
func (m *memStore) SaveParty(_ context.Context, b, a domain.Party) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if cur := m.parties[b.ID]; cur.Version != b.Version {
		return app.ErrConcurrentUpdate
	}
	if a.PhoneVerifiedAt != nil {
		for i, o := range m.parties {
			if i != b.ID && o.PhoneVerifiedAt != nil && o.Phone == a.Phone {
				return app.ErrPhoneTaken
			}
		}
	}
	a.Version = b.Version + 1
	m.parties[b.ID] = a
	return nil
}
func (m *memStore) GetCredential(_ context.Context, i id.ID) (domain.Credential, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.creds[i]
	if !ok {
		return domain.Credential{}, app.ErrNotFound
	}
	return c, nil
}
func (m *memStore) SaveCredential(_ context.Context, b, a domain.Credential) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.creds[b.Party].Version != b.Version {
		return app.ErrConcurrentUpdate
	}
	a.Version = b.Version + 1
	m.creds[b.Party] = a
	return nil
}
func (m *memStore) SetPassword(_ context.Context, p id.ID, hash string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.creds[p]
	if !ok {
		return app.ErrNotFound
	}
	c = c.RecordSuccess().WithHash(hash)
	c.Version++
	m.creds[p] = c
	return nil
}
func (m *memStore) RecordLoginFailure(_ context.Context, p id.ID, now time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.creds[p]
	if !ok {
		return app.ErrNotFound
	}
	v := c.Version
	c = c.RecordFailure(now)
	c.Version = v + 1
	m.creds[p] = c
	return nil
}
func (m *memStore) RevokeSession(_ context.Context, sid id.ID, now time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if s, ok := m.sessions[sid]; ok {
		if s.RevokedAt == nil {
			s.RevokedAt = &now
		}
		s.Version++
		m.sessions[sid] = s
	}
	return nil
}
func (m *memStore) ReplaceChallenge(_ context.Context, before *domain.Challenge, ch domain.Challenge) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	old, exists := m.chals[ck(ch.Party, ch.Purpose)]
	if exists != (before != nil) || (before != nil && (old.ID != before.ID || old.Version != before.Version)) {
		return app.ErrConcurrentUpdate
	}
	if exists && old.ID == ch.ID && old.Consumed {
		return errors.New("a challenge cannot be reopened") // as the database refuses
	}
	ch.Consumed = false
	ch.Version = old.Version + 1
	if !exists {
		ch.Version = 0
	}
	m.chals[ck(ch.Party, ch.Purpose)] = ch
	return nil
}
func (m *memStore) LiveChallenge(_ context.Context, p id.ID, pu domain.Purpose) (domain.Challenge, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.chals[ck(p, pu)]
	if !ok {
		return domain.Challenge{}, app.ErrNotFound
	}
	return c, nil
}
func (m *memStore) SaveChallenge(_ context.Context, b, a domain.Challenge) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur := m.chals[ck(b.Party, b.Purpose)]
	if cur.ID != b.ID || cur.Version != b.Version {
		return app.ErrConcurrentUpdate
	}
	a.Version = b.Version + 1
	m.chals[ck(b.Party, b.Purpose)] = a
	return nil
}
func (m *memStore) InsertSession(_ context.Context, s domain.Session) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sessions[s.ID] = s
	return nil
}
func (m *memStore) SessionByAccess(_ context.Context, h []byte) (domain.Session, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, s := range m.sessions {
		if bytes.Equal(s.AccessHash, h) {
			return s, nil
		}
	}
	return domain.Session{}, app.ErrNotFound
}
func (m *memStore) SessionByRefresh(_ context.Context, h []byte) (domain.Session, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, s := range m.sessions {
		if bytes.Equal(s.RefreshHash, h) {
			return s, false, nil
		}
	}
	if sid, ok := m.spent[string(h)]; ok {
		return m.sessions[sid], true, nil
	}
	return domain.Session{}, false, app.ErrNotFound
}
func (m *memStore) SaveSession(_ context.Context, b, a domain.Session) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.sessions[b.ID].Version != b.Version {
		return app.ErrConcurrentUpdate
	}
	if !bytes.Equal(b.RefreshHash, a.RefreshHash) {
		m.spent[string(b.RefreshHash)] = b.ID
	}
	a.Version = b.Version + 1
	m.sessions[b.ID] = a
	return nil
}
func (m *memStore) RevokeSessions(_ context.Context, p id.ID, now time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i, s := range m.sessions {
		if s.Party == p && s.RevokedAt == nil {
			s.RevokedAt = &now
			s.Version++
			m.sessions[i] = s
		}
	}
	return nil
}

// plainHasher is a fast, deterministic stand-in for Argon2id in use-case tests.
type plainHasher struct {
	verifies atomic.Int64
	gate     func(password string) // test hook: runs inside Verify, may block
}

func (h *plainHasher) Hash(_ context.Context, p string) (string, error) {
	return "$argon2id$test$" + p, nil
}
func (h *plainHasher) Verify(_ context.Context, p, hash string) (bool, bool, error) {
	h.verifies.Add(1)
	if h.gate != nil {
		h.gate(p)
	}
	return hash == "$argon2id$test$"+p, false, nil
}

// allowAll is a limiter that never limits; limiter tests use the real one.
type allowAll struct{}

func (allowAll) Allow(context.Context, string, int, time.Duration) bool { return true }

// seqSecrets returns predictable tokens and codes so tests can read what was "sent".
type seqSecrets struct {
	n    atomic.Int64
	code atomic.Value // the next code to hand out; "123456" unless a test sets it
}

func (s *seqSecrets) Token() string { return "token-" + strconv.FormatInt(s.n.Add(1), 10) }
func (s *seqSecrets) Code() string {
	if c, ok := s.code.Load().(string); ok {
		return c
	}
	return "123456"
}

// outbox records every message the service asked to send.
type outbox struct {
	mu     sync.Mutex
	codes  []sent
	exists []string
	err    error
}
type sent struct {
	To      string
	Purpose domain.Purpose
	Code    string
}

func (o *outbox) SendCode(_ context.Context, to string, p domain.Purpose, code string) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.codes = append(o.codes, sent{to, p, code})
	return o.err
}
func (o *outbox) SendAccountExists(_ context.Context, to string) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.exists = append(o.exists, to)
	return o.err
}
