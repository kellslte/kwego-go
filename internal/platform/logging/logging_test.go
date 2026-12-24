package logging

import (
	"bytes"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time  { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *fakeClock) set(t time.Time) { c.mu.Lock(); c.t = t; c.mu.Unlock() }

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestNestLineHasNestLayoutContextAttrsAndDelta(t *testing.T) {
	var out bytes.Buffer
	log, closeLog, err := Open(Options{App: "worker", Level: slog.LevelDebug}, &out)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = closeLog() }()
	t0 := time.Date(2026, 12, 10, 14, 5, 9, 0, time.Local)
	h := log.Handler()
	rec := func(at time.Time, l slog.Level, msg string, as ...slog.Attr) {
		r := slog.NewRecord(at, l, msg, 0)
		r.AddAttrs(as...)
		if err := h.Handle(t.Context(), r); err != nil {
			t.Fatal(err)
		}
	}
	rec(t0, slog.LevelInfo, "worker started")
	h = log.With("context", "PayoutSweeper").WithGroup("run").Handler()
	rec(t0.Add(42*time.Millisecond), slog.LevelError, "job failed", slog.String("job", "sweep"), slog.Any("err", errors.New("provider timeout")))
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	first := regexp.MustCompile(`^\[Kwego\] \d+  - 12/10/2026, 2:05:09 PM     LOG \[worker\] worker started \+0ms$`)
	second := regexp.MustCompile(`^\[Kwego\] \d+  - 12/10/2026, 2:05:09 PM   ERROR \[PayoutSweeper\] job failed run\.job=sweep run\.err="provider timeout" \+42ms$`)
	if len(lines) != 2 || !first.MatchString(lines[0]) || !second.MatchString(lines[1]) {
		t.Fatalf("got:\n%s", out.String())
	}
}

func TestColourOnlyWhenAsked(t *testing.T) {
	var plain, color bytes.Buffer
	l1, _, _ := Open(Options{App: "api"}, &plain)
	l2, _, _ := Open(Options{App: "api", Color: true}, &color)
	l1.Warn("x")
	l2.Warn("x")
	if strings.Contains(plain.String(), "\x1b[") || !strings.Contains(color.String(), "\x1b[33m") {
		t.Fatalf("plain %q color %q", plain.String(), color.String())
	}
}

func TestLevelFilters(t *testing.T) {
	var out bytes.Buffer
	log, _, _ := Open(Options{App: "api", Level: slog.LevelWarn}, &out)
	log.Info("hidden")
	log.Debug("hidden")
	log.Warn("shown")
	if strings.Contains(out.String(), "hidden") || !strings.Contains(out.String(), "shown") {
		t.Fatal(out.String())
	}
}

func TestAMessageCannotForgeASecondLine(t *testing.T) {
	var out bytes.Buffer
	dir := t.TempDir()
	log, closeLog, _ := Open(Options{App: "api", Dir: dir, Days: 1}, &out)
	log.Info("a\n[2026-01-01 00:00:00] api.ERROR: forged", "k", "v\nw")
	_ = closeLog()
	if n := strings.Count(out.String(), "\n"); n != 1 {
		t.Fatalf("console has %d lines: %q", n, out.String())
	}
	files, _ := filepath.Glob(filepath.Join(dir, "*.log"))
	b, _ := os.ReadFile(files[0])
	if n := strings.Count(string(b), "\n"); n != 1 {
		t.Fatalf("file has %d lines: %q", n, b)
	}
}

func TestDailyFileIsLaravelFormatRotatesAtMidnightAndKeepsOnlyDays(t *testing.T) {
	dir := t.TempDir()
	// Another app's file and an unrelated file must survive pruning.
	for _, n := range []string{"api-2020-01-01.log", "notes.txt"} {
		if err := os.WriteFile(filepath.Join(dir, n), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	clk := &fakeClock{t: time.Date(2026, 12, 8, 23, 59, 59, 0, time.Local)}
	var stderr bytes.Buffer
	log, closeLog, err := Open(Options{App: "worker", Dir: dir, Days: 2, Now: clk.now, Stderr: &stderr}, &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	logAt := func(at time.Time, msg string, args ...any) {
		clk.set(at)
		r := slog.NewRecord(at, slog.LevelWarn, msg, 0)
		r.Add(args...)
		_ = log.Handler().Handle(t.Context(), r)
	}
	logAt(clk.now(), "day one", "payout", "p_1", "amount_minor", 1250, "err", errors.New("boom"))
	logAt(time.Date(2026, 12, 9, 0, 0, 1, 0, time.Local), "day two")
	logAt(time.Date(2026, 12, 10, 8, 0, 0, 0, time.Local), "day three")
	_ = closeLog()

	entries, _ := os.ReadDir(dir)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
		if fi, _ := e.Info(); strings.HasPrefix(e.Name(), "worker-") && fi.Mode().Perm() != 0o600 {
			t.Fatalf("%s has mode %v", e.Name(), fi.Mode().Perm())
		}
	}
	want := []string{"api-2020-01-01.log", "notes.txt", "worker-2026-12-09.log", "worker-2026-12-10.log"}
	if !slices.Equal(names, want) {
		t.Fatalf("files %v, want %v", names, want)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "worker-2026-12-10.log"))
	if string(b) != "[2026-12-10 08:00:00] worker.WARNING: day three {}\n" {
		t.Fatalf("%q", b)
	}
	if stderr.Len() != 0 {
		t.Fatal(stderr.String())
	}
}

func TestLaravelLineCarriesAttributesAsOrderedJSON(t *testing.T) {
	var b []byte
	b = laravel("api")(b, time.Date(2026, 12, 10, 9, 1, 2, 0, time.UTC), slog.LevelError, "webhook rejected",
		[]kv{{"provider", slog.StringValue("ref")}, {"status", slog.IntValue(401)}, {"err", slog.AnyValue(errors.New("bad signature"))}, {"took", slog.DurationValue(3 * time.Millisecond)}}, 0)
	if got := string(b); got != `[2026-12-10 09:01:02] api.ERROR: webhook rejected {"provider":"ref","status":401,"err":"bad signature","took":"3ms"}`+"\n" {
		t.Fatal(got)
	}
}

func TestDaysZeroKeepsEverything(t *testing.T) {
	dir := t.TempDir()
	for _, d := range []string{"2026-01-01", "2026-01-02"} {
		_ = os.WriteFile(filepath.Join(dir, "api-"+d+".log"), nil, 0o600)
	}
	_, closeLog, err := Open(Options{App: "api", Dir: dir, Days: 0}, &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	_ = closeLog()
	if files, _ := filepath.Glob(filepath.Join(dir, "api-*.log")); len(files) != 3 {
		t.Fatal(files)
	}
}

func TestAFailedRotationKeepsWritingToTheOldFileAndSaysSo(t *testing.T) {
	dir := t.TempDir()
	clk := &fakeClock{t: time.Date(2026, 12, 9, 12, 0, 0, 0, time.Local)}
	var stderr bytes.Buffer
	log, closeLog, err := Open(Options{App: "api", Dir: dir, Days: 3, Now: clk.now, Stderr: &stderr}, &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = closeLog() }()
	// The next day's name is taken by a directory, so it cannot be opened.
	if err := os.Mkdir(filepath.Join(dir, "api-2026-12-10.log"), 0o700); err != nil {
		t.Fatal(err)
	}
	clk.set(time.Date(2026, 12, 10, 0, 0, 1, 0, time.Local))
	log.Info("after midnight")
	log.Info("and again")
	b, _ := os.ReadFile(filepath.Join(dir, "api-2026-12-09.log"))
	if !strings.Contains(string(b), "and again") || strings.Count(stderr.String(), "cannot open the new daily file") != 1 {
		t.Fatalf("file %q stderr %q", b, stderr.String())
	}
}

func TestFromEnv(t *testing.T) {
	o, err := FromEnv("api", env(nil), os.Stdin)
	if err != nil || o.Dir != "logs" || o.Days != 14 || o.Level != slog.LevelInfo || o.JSON {
		t.Fatalf("defaults %+v %v", o, err)
	}
	o, err = FromEnv("api", env(map[string]string{"KWEGO_LOG_LEVEL": "debug", "KWEGO_LOG_FORMAT": "json", "KWEGO_LOG_DIR": "off", "KWEGO_LOG_DAYS": "0"}), os.Stdin)
	if err != nil || o.Dir != "" || o.Days != 0 || o.Level != slog.LevelDebug || !o.JSON {
		t.Fatalf("set %+v %v", o, err)
	}
	for k, v := range map[string]string{"KWEGO_LOG_LEVEL": "loud", "KWEGO_LOG_FORMAT": "xml", "KWEGO_LOG_DAYS": "-1"} {
		if _, err := FromEnv("api", env(map[string]string{k: v}), os.Stdin); err == nil {
			t.Fatalf("%s=%s accepted", k, v)
		}
	}
}

func TestJSONConsoleStaysJSON(t *testing.T) {
	var out bytes.Buffer
	log, _, _ := Open(Options{App: "api", JSON: true}, &out)
	log.Info("hi", "k", 1)
	if !strings.HasPrefix(out.String(), `{"time":`) {
		t.Fatal(out.String())
	}
}

func TestConcurrentWritesStayWholeLines(t *testing.T) {
	dir := t.TempDir()
	var out bytes.Buffer
	log, closeLog, _ := Open(Options{App: "api", Dir: dir, Days: 1}, &lockedBuffer{b: &out})
	var wg sync.WaitGroup
	for i := range 50 {
		wg.Go(func() { log.Info("line", "i", i) })
	}
	wg.Wait()
	_ = closeLog()
	files, _ := filepath.Glob(filepath.Join(dir, "*.log"))
	b, _ := os.ReadFile(files[0])
	for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if !strings.HasSuffix(l, "}") {
			t.Fatalf("torn line %q", l)
		}
	}
	if strings.Count(string(b), "\n") != 50 {
		t.Fatal("lines lost")
	}
}

type lockedBuffer struct {
	mu sync.Mutex
	b  *bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func TestControlCharactersAreEscapedEverywhere(t *testing.T) {
	var out bytes.Buffer
	log, _, _ := Open(Options{App: "api"}, &out)
	log.With("context", "Evil\n[Kwego] 1  - forged").Info("clear\x1b[2Kline", "k\ney", "v")
	got := out.String()
	if strings.Count(got, "\n") != 1 || strings.Contains(got, "\x1b") || !strings.Contains(got, `clear\x1b[2Kline`) {
		t.Fatalf("%q", got)
	}
}

func TestAnUnusableDefaultDirFallsBackToConsoleButANamedOneFails(t *testing.T) {
	blocker := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(blocker, "logs") // under a regular file: cannot be created
	var out, stderr bytes.Buffer
	log, closeLog, err := Open(Options{App: "api", Dir: dir, DirOptional: true, Stderr: &stderr}, &out)
	if err != nil {
		t.Fatal(err)
	}
	log.Info("still logging")
	_ = closeLog()
	if !strings.Contains(out.String(), "still logging") || !strings.Contains(stderr.String(), "no daily file") {
		t.Fatalf("out %q stderr %q", out.String(), stderr.String())
	}
	if _, _, err := Open(Options{App: "api", Dir: dir}, &out); err == nil {
		t.Fatal("an explicitly named directory that cannot be used was accepted")
	}
	if o, _ := FromEnv("api", env(map[string]string{"KWEGO_LOG_DIR": "/var/log/kwego"}), os.Stdin); o.DirOptional {
		t.Fatal("a named directory was treated as optional")
	}
}

func TestSecretsAndPersonalDataAreRedactedInEveryFormat(t *testing.T) {
	for _, json := range []bool{false, true} {
		var out bytes.Buffer
		log, _, err := Open(Options{App: "api", JSON: json}, &out)
		if err != nil {
			t.Fatal(err)
		}
		log.With("access_token", "tok-123").Info("signed in",
			"party", "p-1", "Password", "hunter2", "account_number", "0123456789",
			slog.Group("kyc", "nin", "12345678901", "tier", 1),
			slog.Group("address", "line1", "1 Marina"), "code", "verification_failed")
		got := out.String()
		for _, leak := range []string{"tok-123", "hunter2", "0123456789", "12345678901", "1 Marina"} {
			if strings.Contains(got, leak) {
				t.Errorf("json=%v: %q leaked: %s", json, leak, got)
			}
		}
		for _, keep := range []string{"p-1", "verification_failed", Redacted} {
			if !strings.Contains(got, keep) {
				t.Errorf("json=%v: %q missing: %s", json, keep, got)
			}
		}
	}
}
