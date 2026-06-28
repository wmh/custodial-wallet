.PHONY: build migrate run-api run-indexer test vet smoke tidy clean

build:
	go build -o bin/api ./cmd/api
	go build -o bin/indexer ./cmd/indexer
	go build -o bin/migrate ./cmd/migrate
	go build -o bin/smoke ./cmd/smoke

migrate:
	go run ./cmd/migrate

run-api: migrate
	go run ./cmd/api

run-indexer:
	go run ./cmd/indexer

test:
	go test ./...

vet:
	go vet ./...

tidy:
	go mod tidy

# Starts the API, runs the fund-independent selftest, then stops the API.
smoke: migrate
	@echo "starting api..."
	@go run ./cmd/api & echo $$! > /tmp/cw_api.pid; sleep 3; \
	go run ./cmd/smoke selftest; status=$$?; \
	kill `cat /tmp/cw_api.pid` 2>/dev/null; rm -f /tmp/cw_api.pid; \
	exit $$status

clean:
	rm -rf bin
