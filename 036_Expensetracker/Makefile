export JWT_SECRET ?= dev-secret-change-me-please

.PHONY: setup run test build demo fmt vet docker clean

setup:        ## download dependencies and create go.sum (run once)
	go mod tidy

run:
	go run ./cmd/api

test:
	go test -race ./...

build:
	CGO_ENABLED=0 go build -o bin/api ./cmd/api

demo:
	./scripts/demo.sh

fmt:
	gofmt -w .

vet:
	go vet ./...

docker:
	docker build -t expensetracker:latest .

clean:
	rm -rf bin expenses.db*
