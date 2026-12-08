.PHONY: install build test lint

install:
	go install .

build:
	go build -o bin/evm-proxy .

test:
	go test ./... -count=1 -race

lint:
	go vet ./...
	go fix ./...
