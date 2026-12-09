# Local PostgreSQL for integration tests; throwaway, bound to localhost only.
PG_NAME := kwegogo-pg
PG_PORT := 55432
export KWEGO_TEST_DSN ?= postgres://postgres:kwegogo_local_only@127.0.0.1:$(PG_PORT)/postgres?sslmode=disable

.PHONY: db-up db-down test unit vet lint static vuln check migrate sandbox provision
db-up:   ; docker start $(PG_NAME) 2>/dev/null || docker run -d --name $(PG_NAME) -e POSTGRES_PASSWORD=kwegogo_local_only -p 127.0.0.1:$(PG_PORT):5432 postgres:18-alpine
db-down: ; docker rm -f -v $(PG_NAME)
unit:    ; env -u KWEGO_TEST_DSN go test -race ./...
test:    ; go test -race -count=1 ./...
vet:     ; go vet ./...
lint:    ; golangci-lint run
static:  ; staticcheck ./...
check:   vet lint static vuln test
vuln:    ; govulncheck ./...
migrate: ; go run ./cmd/migrate
sandbox: ; go run ./cmd/sandbox
provision: ; go run ./cmd/provision
