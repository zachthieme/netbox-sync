.PHONY: build test lint image release

build:
	go build -o netbox-sync .

test:
	go test -race -count=1 ./...

lint:
	go vet ./...
	golangci-lint run

image:
	docker build -t netbox-sync:dev .

# Test what is committed, then push it. GitHub builds and publishes the image.
release:
	@test "$$(git branch --show-current)" = main || { echo "switch to main first"; exit 1; }
	@test -z "$$(git status --porcelain)" || { echo "commit or stash your changes first"; exit 1; }
	$(MAKE) test lint
	git push origin main
