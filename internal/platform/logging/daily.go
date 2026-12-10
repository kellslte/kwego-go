package logging

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"
)

// daily is Laravel's "daily" channel: <dir>/<app>-YYYY-MM-DD.log in local time, a new file at
// the first write of each day, and only the newest `days` files kept.
//
// ponytail: date-named files, opened O_APPEND so api and worker may share a directory
// (their prefixes differ). The file is chosen by the time of the write, so a line stamped
// 23:59:59.999 and written a moment later lands in the next day's file. No size cap inside a
// day; add one if a day's file grows too big.
type daily struct {
	mu     sync.Mutex
	dir    string
	app    string
	days   int
	now    func() time.Time
	stderr io.Writer
	day    string
	f      *os.File
}

func openDaily(dir, app string, days int, now func() time.Time, stderr io.Writer) (*daily, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("log directory %s: %w", dir, err)
	}
	d := &daily{dir: dir, app: app, days: days, now: now, stderr: stderr}
	if err := d.rotate(now().Format(time.DateOnly)); err != nil {
		return nil, err
	}
	return d, nil
}

func (d *daily) Write(p []byte) (int, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if day := d.now().Format(time.DateOnly); day != d.day {
		if err := d.rotate(day); err != nil {
			// Keep writing to the old file rather than losing lines, and say so once: retrying
			// on every line would turn one bad directory into a syscall and a warning per log line.
			d.day = day
			_, _ = fmt.Fprintln(d.stderr, "logging: cannot open the new daily file; still writing to the previous one:", err)
		}
	}
	if d.f == nil {
		return 0, os.ErrClosed
	}
	return d.f.Write(p)
}

// rotate opens the day's file and prunes old ones. On failure the current file stays open.
func (d *daily) rotate(day string) error {
	// 0600: the logs may name parties and payouts; only the service user reads them.
	f, err := os.OpenFile(filepath.Join(d.dir, d.app+"-"+day+".log"), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600) //nolint:gosec // path is operator config (KWEGO_LOG_DIR) + fixed app name + date, never request input
	if err != nil {
		return fmt.Errorf("log file: %w", err)
	}
	if d.f != nil {
		_ = d.f.Close()
	}
	d.f, d.day = f, day
	d.prune()
	return nil
}

func (d *daily) prune() {
	if d.days == 0 {
		return
	}
	entries, err := os.ReadDir(d.dir) // not Glob: the directory name may itself contain [ * ?
	if err != nil {
		return
	}
	var old []string
	for _, e := range entries {
		// The date pattern keeps another app's files, and anything else in the directory, out of reach.
		if ok, _ := filepath.Match(d.app+"-[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9].log", e.Name()); ok && e.Type().IsRegular() {
			old = append(old, e.Name())
		}
	}
	slices.Sort(old) // ISO dates sort by age
	for len(old) > d.days {
		_ = os.Remove(filepath.Join(d.dir, old[0]))
		old = old[1:]
	}
}

func (d *daily) Close() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.f == nil {
		return nil
	}
	err := d.f.Close()
	d.f = nil
	return err
}
