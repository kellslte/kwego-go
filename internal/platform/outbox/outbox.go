// Package outbox is a durable queue (spec 8.5). ponytail: Enqueue runs on the pool, not the caller's
// transaction, so a crash between a state change and its message loses the message (a user asks
// again). Take a pgx.Tx here when a message must be atomic with the change. Intended: work written in the same transaction
// as the state change and delivered later, so a slow or failing provider never blocks a request.
// Payloads that hold secrets (verification codes, personal data) must be sealed by the caller
// (platform/crypto) before they are enqueued.
package outbox

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

type Message struct {
	ID       int64
	Topic    string
	Payload  []byte
	Attempts int
}

type Store struct{ pool *pgxpool.Pool }

func New(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

// Enqueue stores a message. payload must be valid JSON.
func (s *Store) Enqueue(ctx context.Context, topic string, payload []byte) error {
	_, err := s.pool.Exec(ctx, `INSERT INTO platform.outbox (topic, payload) VALUES ($1, $2::jsonb)`, topic, string(payload))
	return err
}

// Claim leases up to limit due messages of a topic for `lease`: other workers skip them until the
// lease ends, and a crashed worker's messages become due again by themselves.
func (s *Store) Claim(ctx context.Context, topic string, limit int, now time.Time, lease time.Duration) ([]Message, error) {
	rows, err := s.pool.Query(ctx, `
		WITH due AS (
		  SELECT id FROM platform.outbox
		  WHERE topic = $1 AND processed_at IS NULL AND available_at <= $2
		  ORDER BY id LIMIT $3 FOR UPDATE SKIP LOCKED)
		UPDATE platform.outbox o SET available_at = $2::timestamptz + make_interval(secs => $4)
		FROM due WHERE o.id = due.id
		RETURNING o.id, o.topic, o.payload::text, o.attempts`, topic, now, limit, lease.Seconds())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Message
	for rows.Next() {
		var m Message
		var p string
		if err := rows.Scan(&m.ID, &m.Topic, &p, &m.Attempts); err != nil {
			return nil, err
		}
		m.Payload = []byte(p)
		out = append(out, m)
	}
	return out, rows.Err()
}

// Done marks a message delivered and blanks its payload: nothing sensitive outlives delivery.
func (s *Store) Done(ctx context.Context, id int64, now time.Time) error {
	_, err := s.pool.Exec(ctx, `UPDATE platform.outbox SET processed_at = $2, payload = '{}'::jsonb WHERE id = $1`, id, now)
	return err
}

// Retry records a failed attempt and makes the message due again at `at`. Attempts count real
// failures only: a message claimed but never tried (a worker that ran out of time) loses nothing.
func (s *Store) Retry(ctx context.Context, id int64, at time.Time) error {
	_, err := s.pool.Exec(ctx, `UPDATE platform.outbox SET available_at = $2, attempts = attempts + 1 WHERE id = $1 AND processed_at IS NULL`, id, at)
	return err
}
