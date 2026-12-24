// Command staffadmin enrols a staff member. It is the operator path (it needs the database and the
// encryption keys); there is deliberately no way for a customer-facing endpoint to create staff.
//
//	KWEGO_STAFF_PASSWORD=... staffadmin -email ops@example.com -name "Ops One" -roles payout_ops,auditor -operator "your name"
//
// The password comes from the environment, not a flag, so it stays out of shell history and process
// listings. The authenticator setup URI is printed once; store it in the member's authenticator
// app and do not keep it.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kwegofx/kwegofx/internal/bootstrap"
	"github.com/kwegofx/kwegofx/internal/platform/clock"
	"github.com/kwegofx/kwegofx/internal/platform/logging"
	staffdomain "github.com/kwegofx/kwegofx/internal/staff/domain"
)

func main() {
	// Logs go to stderr (and the daily file), keeping stdout for the one-time setup URI.
	log, closeLog := logging.MustOpen("staffadmin", os.Stderr)
	err := run(log)
	if err != nil {
		log.Error("staffadmin failed", "err", err)
	}
	_ = closeLog()
	if err != nil {
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
	email := flag.String("email", "", "work email address")
	name := flag.String("name", "", "display name")
	roles := flag.String("roles", "", "comma separated roles")
	operator := flag.String("operator", "", "who is running this (recorded in the audit trail)")
	unlock := flag.String("unlock", "", "lift the lockout of this staff email (no other flags needed except -operator)")
	flag.Parse()
	if *unlock != "" {
		return runUnlock(log, *unlock, *operator)
	}
	password := os.Getenv("KWEGO_STAFF_PASSWORD")
	if *email == "" || *name == "" || *roles == "" || *operator == "" || password == "" {
		return errors.New("-email, -name, -roles, -operator and KWEGO_STAFF_PASSWORD are required")
	}
	var rs []staffdomain.Role
	for _, r := range strings.Split(*roles, ",") {
		rs = append(rs, staffdomain.Role(strings.TrimSpace(r)))
	}
	cfg, err := bootstrap.LoadConfig(os.Getenv)
	if err != nil {
		return err
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, cfg.DatabaseURL)
	if err != nil {
		return errors.New("cannot create the database pool")
	}
	defer pool.Close()
	core, err := bootstrap.BuildCore(ctx, pool, cfg, log, clock.System{}, bootstrap.CoreProviders{})
	if err != nil {
		return err
	}
	en, err := core.Staff.Enrol(ctx, *operator, *email, *name, rs, password)
	if err != nil {
		return err
	}
	fmt.Printf("enrolled %s (%s)\nauthenticator setup (shown once): %s\n", en.Staff.Email, en.Staff.ID, en.TOTPSetup)
	return nil
}

func runUnlock(log *slog.Logger, email, operator string) error {
	if operator == "" {
		return errors.New("-operator is required")
	}
	cfg, err := bootstrap.LoadConfig(os.Getenv)
	if err != nil {
		return err
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, cfg.DatabaseURL)
	if err != nil {
		return errors.New("cannot create the database pool")
	}
	defer pool.Close()
	core, err := bootstrap.BuildCore(ctx, pool, cfg, log, clock.System{}, bootstrap.CoreProviders{})
	if err != nil {
		return err
	}
	if err := core.Staff.Unlock(ctx, operator, email); err != nil {
		return err
	}
	fmt.Println("unlocked", email)
	return nil
}
