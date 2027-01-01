.PHONY: build test lint vuln image publish release

build:
	go build -o netbox-sync .

test:
	go test -race -count=1 ./...

lint:
	go vet ./...
	golangci-lint run

# Fails if the code can reach a known vulnerability, or if the scan can't run.
# govulncheck is pinned here and run with "go run", so it needs no install and
# stays out of go.mod.
GOVULNCHECK = golang.org/x/vuln/cmd/govulncheck@v1.11.0

vuln:
	go run $(GOVULNCHECK) ./...

image:
	docker build -t netbox-sync:dev .

# Build and publish the image from this machine, for when GitHub Actions can't. Same
# image name, tags and platforms as GitHub's build, from the commit on GitHub's main,
# never from uncommitted files. Needs Docker, and gh logged in with write:packages.
REGISTRY = ghcr.io
IMAGE = $(REGISTRY)/zachthieme/netbox-sync
BUILDER = publish

publish:
	@set -eu; \
	git fetch -q origin main; \
	sha=$$(git rev-parse HEAD); \
	test "$$sha" = "$$(git rev-parse origin/main)" || { echo "this commit isn't the newest on GitHub's main: pull, or run make release, first"; exit 1; }; \
	if docker buildx imagetools inspect "$(IMAGE):$$sha" >/dev/null 2>&1; then echo "already published: $(IMAGE):$$sha"; exit 0; fi; \
	if [ "$(REGISTRY)" = ghcr.io ] && ! grep -qs '"ghcr.io"' "$${DOCKER_CONFIG:-$$HOME/.docker}/config.json"; then \
		trap 'docker logout ghcr.io >/dev/null' EXIT; \
		gh auth token | docker login ghcr.io -u zachthieme --password-stdin >/dev/null; \
	fi; \
	docker buildx inspect $(BUILDER) >/dev/null 2>&1 || docker buildx create --name $(BUILDER) --driver docker-container >/dev/null; \
	git archive "$$sha" | docker buildx build --builder $(BUILDER) --platform linux/arm64,linux/amd64 \
		-t "$(IMAGE):$$sha" -t "$(IMAGE):latest" --push -; \
	echo "published $(IMAGE):$$sha"

# Test what is committed, then push it. GitHub builds and publishes the image.
release:
	@test "$$(git branch --show-current)" = main || { echo "switch to main first"; exit 1; }
	@test -z "$$(git status --porcelain)" || { echo "commit or stash your changes first"; exit 1; }
	$(MAKE) test lint vuln
	git push origin main
