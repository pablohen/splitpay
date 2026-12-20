DATABASE_URL ?= postgres://splitpay:splitpay@localhost:55432/splitpay?sslmode=disable
export DATABASE_URL

.PHONY: db test test-unit run lint up load down reset-data

db:
	docker compose up -d --wait db

test: db
	go test -race -count=1 ./...

test-unit:
	go test -race -count=1 -short ./...

run: db
	go run ./cmd/splitpay

lint:
	go vet ./...

# Whole stack: Postgres, API and Grafana LGTM (http://localhost:3000).
up:
	docker compose up -d --build --wait db lgtm api

# Load test against the stack. Tune with RATE=300 DURATION=2m make load.
load: up
	docker compose --profile load run --rm k6

down:
	docker compose --profile load down

# Empty the stack's database between load runs so they start alike.
reset-data:
	docker compose exec -T db psql -U splitpay -q -c "TRUNCATE participants, accounts, entries, postings, payments, idempotency_keys CASCADE"
	docker compose restart api
