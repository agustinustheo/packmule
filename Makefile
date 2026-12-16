.PHONY: build test lint smoke

build:
	go build -o bin/corral ./cmd/corral

test:
	go test ./...

lint:
	go vet ./...
	command -v shellcheck
	shellcheck scripts/smoke.sh
	go test -count=1 -run TestShellcheck ./internal/guest

smoke: build
	bash scripts/smoke.sh
