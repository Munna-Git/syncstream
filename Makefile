# Common commands. Each one is a plain shell command, so you can also copy
# it into a terminal directly if you do not have make (for example on Windows).

DB_URL ?= postgres://syncstream:syncstream@localhost:5432/syncstream?sslmode=disable

.PHONY: run run-db test race test-db db-up db-down multi-up multi-down build loadgen lint

run:      ## start the server with in-memory storage (data is lost on restart)
	SYNCSTREAM_DEV=true go run ./cmd/server

run-db:   ## start the server against the Postgres from `make db-up`
	SYNCSTREAM_DEV=true SYNCSTREAM_DATABASE_URL="$(DB_URL)" go run ./cmd/server

test:     ## unit tests
	go test ./...

race:     ## all tests with the race detector (what CI runs)
	go test -race -count=1 ./...

test-db:  ## all tests, including the Postgres ones
	SYNCSTREAM_TEST_DATABASE_URL="$(DB_URL)" go test -race -count=1 ./...

db-up:    ## start Postgres in Docker
	docker compose up -d postgres

db-down:  ## stop Postgres (add -v to docker compose down to delete its data)
	docker compose down

multi-up: ## two instances + Caddy proxy + Postgres in Docker, on http://localhost:8080
	docker compose --profile multi up --build -d

multi-down: ## stop the multi-instance setup
	docker compose --profile multi down

build:    ## build the server binary into bin/
	go build -o bin/syncstream ./cmd/server

loadgen:  ## run the load generator, e.g. make loadgen ARGS="-rooms 20 -clients 25"
	go run ./cmd/loadgen $(ARGS)

lint:     ## vet and formatting check
	go vet ./...
	@test -z "$$(gofmt -l .)" || (echo "run gofmt -w on:"; gofmt -l .; exit 1)
