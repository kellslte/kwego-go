package metrics

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestCountersGaugesAndExposition(t *testing.T) {
	r := New()
	r.Add("jobs_total", 1, "job", "sweep")
	r.Add("jobs_total", 2, "job", "sweep")
	r.Add("jobs_total", 1, "job", "audit")
	r.Add("jobs_total", -5, "job", "sweep") // counters never go down
	r.Set("parked", 3)
	r.Set("parked", 1)
	r.Set("quoted", 1, "path", `a"b\c`+"\n")

	want := `# TYPE jobs_total counter
jobs_total{job="audit"} 1
jobs_total{job="sweep"} 3
# TYPE parked gauge
parked 1
# TYPE quoted gauge
quoted{path="a\"b\\c\n"} 1
`
	if got := r.Text(); got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
	rec := httptest.NewRecorder()
	r.Handler().ServeHTTP(rec, httptest.NewRequestWithContext(context.Background(), "GET", "/metrics", nil))
	if !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/plain") || rec.Body.String() != want {
		t.Fatalf("handler: %q %q", rec.Header().Get("Content-Type"), rec.Body.String())
	}
}

func TestMisuseIsLoud(t *testing.T) {
	for name, f := range map[string]func(){
		"bad name":      func() { New().Set("1bad", 1) },
		"odd labels":    func() { New().Set("ok", 1, "k") },
		"bad label":     func() { New().Set("ok", 1, "a-b", "v") },
		"kind mismatch": func() { r := New(); r.Add("x", 1); r.Set("x", 1) },
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%s: no panic", name)
				}
			}()
			f()
		}()
	}
}
