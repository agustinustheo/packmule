.PHONY: build test lint smoke

build:
	go build -o bin/packmule ./cmd/packmule

test:
	go test ./...

lint:
	go vet ./...
	command -v shellcheck
	shellcheck scripts/smoke.sh scripts/bench.sh
	shellcheck -s bash internal/workflow/steps.sh
	go test -count=1 -run TestShellcheck ./internal/guest
	command -v vale
	vale --config=.github/vale/vale.ini --minAlertLevel=error README.md AGENTS.md docs/pages

smoke: build
	bash scripts/smoke.sh
