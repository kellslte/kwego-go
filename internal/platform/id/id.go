// Package id provides typed identifiers. Identifiers are UUIDv7: time-ordered,
// so they index well, and never sequential or guessable.
package id

import "github.com/google/uuid"

// ID is a UUID. Domain and application code take ids from a Generator; they do
// not generate their own.
type ID = uuid.UUID

// Generator is the port through which new ids are made (fakeable in tests).
type Generator interface{ New() ID }

// V7 is the production Generator.
type V7 struct{}

func (V7) New() ID { return uuid.Must(uuid.NewV7()) }

// Parse reads the canonical text form.
func Parse(s string) (ID, error) { return uuid.Parse(s) }
