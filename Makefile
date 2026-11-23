CGO_ENABLED := 0
export CGO_ENABLED

.PHONY: tidy build run test clean

tidy:
	CGO_ENABLED=0 go mod tidy

build:
	CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o mars ./cmd/mars

run:
	CGO_ENABLED=0 go run ./cmd/mars

test:
	CGO_ENABLED=0 go test ./...

clean:
	rm -f mars
