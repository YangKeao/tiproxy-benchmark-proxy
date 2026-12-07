.PHONY: build test clean

BINARY := bin/benchproxy

build:
	CGO_ENABLED=0 go build -o $(BINARY) ./cmd/benchproxy

test:
	CGO_ENABLED=0 go test -count=1 ./pkg/... ./cmd/... ./lib/...

clean:
	rm -rf bin/
