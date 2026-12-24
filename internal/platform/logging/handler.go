package logging

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"slices"
	"sync"
	"time"
)

// kv is one flattened attribute: a group's keys are joined with dots.
type kv struct {
	key string
	val slog.Value
}

type formatter func(b []byte, t time.Time, level slog.Level, msg string, attrs []kv, since time.Duration) []byte

// sink is the state every clone of a handler shares: one writer, one lock, one "previous line" time.
type sink struct {
	mu     sync.Mutex
	w      io.Writer
	level  slog.Level
	now    func() time.Time
	format formatter
	last   time.Time
}

type handler struct {
	s      *sink
	attrs  []kv   // from WithAttrs, already flattened
	prefix string // open groups, "a.b."
}

func newHandler(s *sink) *handler { return &handler{s: s} }

func (h *handler) Enabled(_ context.Context, l slog.Level) bool { return l >= h.s.level }

func (h *handler) WithAttrs(as []slog.Attr) slog.Handler {
	c := *h
	c.attrs = slices.Clone(h.attrs)
	for _, a := range as {
		c.attrs = flatten(c.attrs, h.prefix, a)
	}
	return &c
}

func (h *handler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	c := *h
	c.prefix = h.prefix + name + "."
	return &c
}

func (h *handler) Handle(_ context.Context, r slog.Record) error {
	attrs := slices.Clone(h.attrs)
	r.Attrs(func(a slog.Attr) bool {
		attrs = flatten(attrs, h.prefix, a)
		return true
	})
	t := r.Time
	if t.IsZero() {
		t = h.s.now()
	}
	h.s.mu.Lock()
	defer h.s.mu.Unlock()
	var since time.Duration
	if !h.s.last.IsZero() && t.After(h.s.last) {
		since = t.Sub(h.s.last)
	}
	h.s.last = t
	_, err := h.s.w.Write(h.s.format(nil, t, r.Level, r.Message, attrs, since))
	return err
}

func flatten(out []kv, prefix string, a slog.Attr) []kv {
	a.Value = a.Value.Resolve()
	if a.Equal(slog.Attr{}) {
		return out
	}
	if a.Key != "" && sensitive(a.Key) { // a whole group under a sensitive name goes too
		return append(out, kv{key: prefix + a.Key, val: slog.StringValue(Redacted)})
	}
	if a.Value.Kind() == slog.KindGroup {
		p := prefix
		if a.Key != "" {
			p += a.Key + "."
		}
		for _, g := range a.Value.Group() {
			out = flatten(out, p, g)
		}
		return out
	}
	return append(out, kv{key: prefix + a.Key, val: a.Value})
}

// appendJSON writes the attributes as one JSON object in order; an error becomes its message.
func appendJSON(b []byte, attrs []kv) []byte {
	b = append(b, '{')
	for i, a := range attrs {
		if i > 0 {
			b = append(b, ',')
		}
		k, _ := json.Marshal(a.key)
		b = append(b, k...)
		b = append(b, ':')
		var v any
		switch a.val.Kind() {
		case slog.KindString:
			v = a.val.String()
		case slog.KindTime:
			v = a.val.Time().Format(time.RFC3339Nano)
		case slog.KindDuration:
			v = a.val.Duration().String()
		case slog.KindAny:
			if err, ok := a.val.Any().(error); ok {
				v = err.Error()
			} else {
				v = a.val.Any()
			}
		default:
			v = a.val.Any()
		}
		enc, err := json.Marshal(v)
		if err != nil {
			enc, _ = json.Marshal(a.val.String())
		}
		b = append(b, enc...)
	}
	return append(b, '}')
}
