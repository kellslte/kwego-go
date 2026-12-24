// Package logging builds the process logger: a NestJS-style console line (or JSON, for log
// shippers) plus a Laravel-style daily file, both from one slog.Logger.
//
//	console  [Kwego] 4120  - 12/10/2026, 10:15:02 AM     LOG [worker] job failed job=sweep err=timeout +3ms
//	file     [2026-12-10 10:15:02] worker.ERROR: job failed {"job":"sweep","err":"timeout"}
//
// Set the Nest-style [Context] with log.With("context", "PayoutSweeper"); it defaults to the app name.
//
//	KWEGO_LOG_LEVEL   debug | info | warn | error         (default info)
//	KWEGO_LOG_FORMAT  nest | json                         (default nest; json for log shippers)
//	KWEGO_LOG_DIR     daily file directory, or "off"      (default logs)
//	KWEGO_LOG_DAYS    daily files kept, 0 keeps them all  (default 14)
//	NO_COLOR          any value turns console colour off (it is also off when not a terminal)
package logging

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/kwegofx/kwegofx/internal/platform/clock"
)

// localNow is the default time source: the day a file belongs to is the host's local day, as in Laravel.
func localNow() time.Time { return clock.System{}.Now().Local() }

// Options configure Open. FromEnv fills them from the environment.
type Options struct {
	App   string // file name prefix, file channel and default context, e.g. "api"
	Level slog.Level
	JSON  bool   // console as JSON instead of the Nest line
	Color bool   // ANSI colour on the Nest line
	Dir   string // empty: no file
	// DirOptional is set when Dir is only the default: if it cannot be opened (a read-only or
	// unwritable working directory) the process logs to the console alone and says so once,
	// instead of refusing to start. A directory the operator named must open.
	DirOptional bool
	Days        int // daily files kept; 0 keeps all
	Now         func() time.Time
	Stderr      io.Writer // where a failure to open the next day's file is reported
}

// FromEnv reads the options. console decides the colour default (only on a terminal).
func FromEnv(app string, env func(string) string, console *os.File) (Options, error) {
	o := Options{App: app, Dir: "logs", DirOptional: true, Days: 14, Now: localNow, Stderr: os.Stderr}
	switch env("KWEGO_LOG_LEVEL") {
	case "", "info":
	case "debug":
		o.Level = slog.LevelDebug
	case "warn":
		o.Level = slog.LevelWarn
	case "error":
		o.Level = slog.LevelError
	default:
		return Options{}, errors.New("KWEGO_LOG_LEVEL must be debug, info, warn or error")
	}
	switch env("KWEGO_LOG_FORMAT") {
	case "", "nest":
	case "json":
		o.JSON = true
	default:
		return Options{}, errors.New("KWEGO_LOG_FORMAT must be nest or json")
	}
	switch v := env("KWEGO_LOG_DIR"); v {
	case "":
	case "off":
		o.Dir = ""
	default:
		o.Dir, o.DirOptional = v, false
	}
	if v := env("KWEGO_LOG_DAYS"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			return Options{}, errors.New("KWEGO_LOG_DAYS must be a whole number, 0 or more")
		}
		o.Days = n
	}
	if fi, err := console.Stat(); err == nil && fi.Mode()&os.ModeCharDevice != 0 && env("NO_COLOR") == "" {
		o.Color = true
	}
	return o, nil
}

// Open builds the logger writing to console and, when o.Dir is set, the daily file.
// The returned close flushes nothing (writes are unbuffered) but releases the file.
func Open(o Options, console io.Writer) (*slog.Logger, func() error, error) {
	if o.Now == nil {
		o.Now = localNow
	}
	if o.Stderr == nil {
		o.Stderr = io.Discard
	}
	var hs []slog.Handler
	if o.JSON {
		hs = append(hs, slog.NewJSONHandler(console, &slog.HandlerOptions{Level: o.Level, ReplaceAttr: redactJSON}))
	} else {
		hs = append(hs, newHandler(&sink{w: console, level: o.Level, now: o.Now, format: nest(o.App, os.Getpid(), o.Color)}))
	}
	closer := func() error { return nil }
	if o.Dir != "" {
		f, err := openDaily(o.Dir, o.App, o.Days, o.Now, o.Stderr)
		switch {
		case err == nil:
			hs = append(hs, newHandler(&sink{w: f, level: o.Level, now: o.Now, format: laravel(o.App)}))
			closer = f.Close
		case o.DirOptional:
			_, _ = fmt.Fprintln(o.Stderr, "logging: no daily file (set KWEGO_LOG_DIR, or KWEGO_LOG_DIR=off to silence this):", err)
		default:
			return nil, nil, err
		}
	}
	return slog.New(slog.NewMultiHandler(hs...)), closer, nil
}

// MustOpen is Open from the environment for a command's main: on a bad setting it prints the
// reason and exits 2, since there is no logger yet to report it through. It also sets slog's default.
func MustOpen(app string, console *os.File) (*slog.Logger, func() error) {
	o, err := FromEnv(app, os.Getenv, console)
	if err == nil {
		var log *slog.Logger
		var closeLog func() error
		if log, closeLog, err = Open(o, console); err == nil {
			slog.SetDefault(log)
			return log, closeLog
		}
	}
	fmt.Fprintln(os.Stderr, app+":", err)
	os.Exit(2)
	return nil, nil
}

const (
	reset   = "\x1b[0m"
	red     = "\x1b[31m"
	green   = "\x1b[32m"
	yellow  = "\x1b[33m"
	magenta = "\x1b[95m"
)

// nest renders Nest's ConsoleLogger line: prefix, pid, US date, right-aligned level,
// [context], message, attributes, and the time since the previous line.
func nest(app string, pid int, color bool) formatter {
	paint := func(c, s string) string {
		if !color {
			return s
		}
		return c + s + reset
	}
	return func(b []byte, t time.Time, level slog.Level, msg string, attrs []kv, since time.Duration) []byte {
		name, c := "LOG", green
		switch {
		case level >= slog.LevelError:
			name, c = "ERROR", red
		case level >= slog.LevelWarn:
			name, c = "WARN", yellow
		case level < slog.LevelInfo:
			name, c = "DEBUG", magenta
		}
		ctx := app
		b = append(b, paint(c, "[Kwego] "+strconv.Itoa(pid)+"  - ")...)
		b = append(b, t.Format("01/02/2006, 3:04:05 PM")...)
		b = append(b, ' ')
		b = append(b, paint(c, fmt.Sprintf("%7s", name))...)
		var rest []byte
		for _, a := range attrs {
			if a.key == "context" {
				ctx = a.val.String()
				continue
			}
			rest = append(rest, ' ')
			rest = append(rest, escape(a.key)...)
			rest = append(rest, '=')
			rest = append(rest, quote(a.val.String())...)
		}
		b = append(b, ' ')
		b = append(b, paint(yellow, "["+escape(ctx)+"]")...)
		b = append(b, ' ')
		b = append(b, paint(c, escape(msg))...)
		b = append(b, rest...)
		b = append(b, ' ')
		b = append(b, paint(yellow, "+"+strconv.FormatInt(since.Milliseconds(), 10)+"ms")...)
		return append(b, '\n')
	}
}

// laravel renders Monolog's default line: [date] channel.LEVEL: message {context}.
func laravel(channel string) formatter {
	return func(b []byte, t time.Time, level slog.Level, msg string, attrs []kv, _ time.Duration) []byte {
		name := "INFO"
		switch {
		case level >= slog.LevelError:
			name = "ERROR"
		case level >= slog.LevelWarn:
			name = "WARNING"
		case level < slog.LevelInfo:
			name = "DEBUG"
		}
		b = append(b, '[')
		b = append(b, t.Format("2006-01-02 15:04:05")...)
		b = append(b, "] "+channel+"."+name+": "...)
		b = append(b, escape(msg)...)
		b = append(b, ' ')
		b = appendJSON(b, attrs)
		return append(b, '\n')
	}
}

// quote keeps a value on one line and unambiguous: bare when it is a plain word, Go-quoted otherwise.
func quote(s string) string {
	if s == "" || strings.ContainsAny(s, " \t\r\n\"=") || strconv.Quote(s) != `"`+s+`"` {
		return strconv.Quote(s)
	}
	return s
}

// escape keeps text on one line and inert: newlines, terminal escapes and other control
// characters are written as Go escapes, so a message cannot forge a line or repaint a terminal.
func escape(s string) string {
	if strconv.Quote(s) == `"`+s+`"` {
		return s
	}
	q := strconv.Quote(s)
	return strings.ReplaceAll(q[1:len(q)-1], `\"`, `"`)
}
