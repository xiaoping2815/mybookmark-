GO ?= go
BIN := bin/bookmarkd
CONFIG ?= configs/config.yaml

.PHONY: all build test vet fmt run docker clean

all: build

build:
	$(GO) build -trimpath -ldflags "-s -w -X main.version=$$(git describe --tags --always 2>/dev/null || echo dev)" -o $(BIN) ./cmd/bookmarkd

test:
	$(GO) test ./...

vet:
	$(GO) vet ./...

fmt:
	gofmt -l -w .

run: build
	./$(BIN) -config $(CONFIG)

docker:
	docker compose -f deploy/docker-compose.yml up -d --build

clean:
	rm -rf bin data
