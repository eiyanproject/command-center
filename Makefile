# make check = what must be green before a deploy (SEC-06: includes govulncheck)
.PHONY: check test vet vuln build linux bench demo
check: vet test vuln
vet:
	go vet ./...
test:
	go test ./...
vuln:
	go run golang.org/x/vuln/cmd/govulncheck@latest ./...
build:
	go build -o cc ./cmd/cc
linux:
	GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -ldflags="-s -w" -o dist/cc ./cmd/cc
bench:
	go test -run xxx -bench . -benchtime 2s ./internal/server
demo:
	go run ./cmd/cc demo
