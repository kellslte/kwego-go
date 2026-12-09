// Package metrics is a tiny Prometheus-text-format registry: counters and
// gauges with labels, safe for concurrent use, served over HTTP.
//
// ponytail: no histograms, no summaries, no client library. Add
// prometheus/client_golang when we need latency histograms or exemplars.
package metrics

import (
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"sync"
)

var nameRe = regexp.MustCompile(`^[a-zA-Z_:][a-zA-Z0-9_:]*$`)

type kind string

const (
	counter kind = "counter"
	gauge   kind = "gauge"
)

type series struct {
	kind  kind
	name  string
	label string // rendered `{k="v",...}` or ""
	value float64
}

// Registry holds every series. The zero value is not usable: use New.
type Registry struct {
	mu     sync.Mutex
	series map[string]*series
}

func New() *Registry { return &Registry{series: map[string]*series{}} }

func (r *Registry) get(k kind, name string, labels []string) *series {
	if !nameRe.MatchString(name) {
		panic("metrics: invalid name " + name) // a programming error, caught by any test that touches it
	}
	if len(labels)%2 != 0 {
		panic("metrics: labels must be key, value pairs: " + name)
	}
	var b strings.Builder
	if len(labels) > 0 {
		pairs := make([]string, 0, len(labels)/2)
		for i := 0; i < len(labels); i += 2 {
			if !nameRe.MatchString(labels[i]) {
				panic("metrics: invalid label name " + labels[i])
			}
			pairs = append(pairs, labels[i]+`="`+escape(labels[i+1])+`"`)
		}
		sort.Strings(pairs)
		b.WriteByte('{')
		b.WriteString(strings.Join(pairs, ","))
		b.WriteByte('}')
	}
	key := name + b.String()
	s, ok := r.series[key]
	if !ok {
		s = &series{kind: k, name: name, label: b.String()}
		r.series[key] = s
	}
	if s.kind != k {
		panic("metrics: " + name + " used as both counter and gauge")
	}
	return s
}

func escape(v string) string {
	return strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`).Replace(v)
}

// Add increases a counter. Counters never decrease: a negative delta is ignored.
func (r *Registry) Add(name string, delta float64, labels ...string) {
	if delta < 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.get(counter, name, labels).value += delta
}

// Set sets a gauge.
func (r *Registry) Set(name string, v float64, labels ...string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.get(gauge, name, labels).value = v
}

// Handler serves the registry in Prometheus text exposition format.
func (r *Registry) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		_, _ = w.Write([]byte(r.Text()))
	})
}

// Text renders the registry deterministically (sorted).
func (r *Registry) Text() string {
	r.mu.Lock()
	all := make([]series, 0, len(r.series))
	for _, s := range r.series {
		all = append(all, *s)
	}
	r.mu.Unlock()
	sort.Slice(all, func(i, j int) bool {
		if all[i].name != all[j].name {
			return all[i].name < all[j].name
		}
		return all[i].label < all[j].label
	})
	var b strings.Builder
	last := ""
	for _, s := range all {
		if s.name != last {
			fmt.Fprintf(&b, "# TYPE %s %s\n", s.name, s.kind)
			last = s.name
		}
		fmt.Fprintf(&b, "%s%s %v\n", s.name, s.label, s.value)
	}
	return b.String()
}
