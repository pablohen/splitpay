DATABASE_URL ?= postgres://splitpay:splitpay@localhost:55432/splitpay?sslmode=disable
export DATABASE_URL

.PHONY: db test test-unit run lint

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
