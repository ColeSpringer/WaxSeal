# WaxSeal build orchestration.
#
# Node and esbuild produce the browser bundle embedded in internal/browser. The
# bundle is committed, so `go build` and `go test` do not need Node. The CLI and
# daemon still require Chromium at runtime.

# VERSION stamps binaries and tags images. A leading v is dropped so a git tag
# can be passed as is: v1.2.3 stamps and tags 1.2.3. override reaches a value
# given on the command line, which a plain assignment would leave alone.
VERSION           ?= dev
override VERSION  := $(VERSION:v%=%)
DIST              := dist
RELEASE_PLATFORMS := linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64 windows/arm64

BROWSER_BUNDLE_OUT := internal/browser/bg_browser_bundle.js

REGISTRY    ?= ghcr.io
IMAGE_OWNER ?= colespringer
IMAGE       := $(REGISTRY)/$(IMAGE_OWNER)/waxseal

# ARCH names the platform docker-build tags for. dpkg prints Docker's arch names
# (amd64, arm64) on Debian and Ubuntu, so the release image job, which has no
# setup-go step, does not depend on Go; a dev box without dpkg falls back to
# GOARCH, which agrees for both published architectures.
ARCH ?= $(shell dpkg --print-architecture 2>/dev/null || go env GOARCH)

# ARCHES lists the platforms docker-manifest assembles the multi-arch tag from.
# Each is built and smoke-tested on its own native runner first, without QEMU.
ARCHES ?= amd64 arm64

# PUSH_LATEST=1 makes docker-manifest also move :latest; the default publishes
# only VERSION. Only the manifest pushes :latest, since that tag must resolve
# to every architecture and docker-push handles one.
PUSH_LATEST ?= 0

# GOVULNCHECK_VERSION pins the scanner vulncheck runs, so a run reads the same
# way as the last one. Bump it by hand.
GOVULNCHECK_VERSION ?= v1.9.0

# GO_TOOLCHAIN is the Go that go.mod's toolchain line pins. vulncheck and
# release run under it whatever Go is on PATH; the go command downloads it,
# verified against the checksum database, if PATH has another patch.
GO_TOOLCHAIN = $(or $(shell awk '$$1 == "toolchain" { print $$2 }' go.mod),$(error go.mod has no toolchain line))

.PHONY: all help fmt-check tidy-check vulncheck vet test consumer-check waxtap-pin-check live jsbundle-browser \
        verify-assets release deps clean docker-build docker-smoke compose-check docker-login \
        docker-push docker-push-authed docker-manifest docker-manifest-authed release-guard \
        image-name docker-digest docker-manifest-digest

# The docker targets order their steps through prerequisite lists (build, then
# smoke, then push), which make -j would run side by side. Nothing here gains
# from parallelism, so it is off.
.NOTPARALLEL:

all: jsbundle-browser

# help lists the common targets.
help:
	@echo "WaxSeal make targets:"
	@echo "  fmt-check         fail if any file needs gofmt (covers provider/ too)"
	@echo "  tidy-check        fail if go mod tidy would change either module"
	@echo "  vulncheck         govulncheck over both modules"
	@echo "  vet               go vet the root and provider/ modules, plus a windows cross-vet"
	@echo "  test              offline Go test suite, race-enabled (root + provider/)"
	@echo "  consumer-check    build provider/ as an external go get sees it (needs network)"
	@echo "  waxtap-pin-check  fail unless provider/ requires a tagged WaxTap release"
	@echo "  live              real-Chromium tests that need no network (root CDP transport + provider/)"
	@echo "  jsbundle-browser  rebuild the embedded browser bundle (needs Node)"
	@echo "  verify-assets     rebuild the bundle in a temp dir, fail if the checked-in one differs"
	@echo "  release           build Linux/macOS/Windows amd64+arm64 binaries into $(DIST)/"
	@echo "  docker-build      build the runtime image for this host's arch (VERSION=x.y.z to tag a release)"
	@echo "  docker-smoke      start the image docker-build produced, on an isolated network"
	@echo "  compose-check     validate compose.yaml and check it pulls $(IMAGE)"
	@echo "  docker-push       publish this host's per-arch tag to $(REGISTRY)"
	@echo "  docker-manifest   assemble $(IMAGE):VERSION from the per-arch tags (PUSH_LATEST=1 also moves :latest)"
	@echo "  deps              install the Node toolchain for the bundle"
	@echo "  clean             remove build output"

# fmt-check fails when any file needs gofmt. `gofmt -l` exits 0 even when it
# lists files, so the output itself is the signal.
fmt-check:
	@out=$$(gofmt -l . 2>&1); \
	if [ -n "$$out" ]; then echo "gofmt needed:"; echo "$$out"; exit 1; fi

# tidy-check fails when `go mod tidy` would change go.mod or go.sum in either
# module. -diff prints the change instead of writing it.
tidy-check:
	go mod tidy -diff
	cd provider && go mod tidy -diff

# vulncheck runs govulncheck over both modules. It reports only vulnerabilities
# in functions the code calls, so every finding is actionable.
vulncheck:
	GOTOOLCHAIN=$(GO_TOOLCHAIN) go run golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION) ./...
	cd provider && GOTOOLCHAIN=$(GO_TOOLCHAIN) go run golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION) ./...

# vet runs what CI vets: the root module, the nested provider/ module including
# its e2e-tagged files, and a windows cross-vet. The cross-vet is the cheap
# local stand-in for CI's Windows job, which builds and tests on Windows.
vet:
	go vet ./...
	GOOS=windows go vet ./...
	cd provider && go vet ./... && go vet -tags e2e ./...

# consumer-check builds provider/ as an outside consumer sees it: a throwaway
# copy drops the replace, so the module compiles against the root version its
# require pins (fetched, so this needs network). The release gate runs it to
# stop a pin that has fallen behind the root. `go mod download` adds the root
# entries the replace kept out of go.sum, and the default -mod=readonly stops
# the build from quietly raising the stale pin this gate exists to catch.
consumer-check:
	@tmp=$$(mktemp -d) || exit 1; \
	  trap 'rm -rf "$$tmp"' EXIT; \
	  cp -R provider/. "$$tmp/" || exit 1; \
	  cd "$$tmp" && go mod edit -dropreplace=github.com/colespringer/waxseal \
	    && export GOWORK=off \
	    && go mod download github.com/colespringer/waxseal \
	    && go build ./... && go vet ./... \
	    || exit 1; \
	  echo "OK: provider/ compiles against its pinned root with no replace"

# waxtap-pin-check fails unless provider/ requires a tagged WaxTap release.
# Between releases the pin can sit on pushed main; the release gate runs this so
# a release never makes consumers resolve an untagged commit.
waxtap-pin-check:
	@v=$$(cd provider && GOWORK=off go list -m -f '{{.Version}}' github.com/colespringer/waxtap/v3) || exit 1; \
	  if ! printf '%s\n' "$$v" | grep -Eq '^v[0-9]+\.[0-9]+\.[0-9]+$$'; then \
	    echo "provider/ requires waxtap $$v, not a tagged release; move the pin to a tag first"; exit 1; \
	  fi; \
	  echo "OK: provider/ requires the tagged waxtap $$v"

# test runs the offline suite with the race detector, as CI does: the root
# module, then provider/. The committed bundle means it needs no Node. The
# -tags e2e suite needs network and Chromium, and each test starts its own
# daemon unless WAXSEAL_URL names one; docs/development.md covers it.
test: fmt-check
	go test -race ./...
	cd provider && go test -race ./...

# live runs the tests that drive a local browser and need no network: the CDP
# pipe-transport tests, then provider/'s, which run a daemon whose session
# launches fail offline. Set WAXSEAL_CHROME_BIN when the browser is not on a
# well-known path.
live:
	go test -race -tags live ./internal/cdp
	cd provider && go test -race -tags live ./...

# jsbundle-browser builds the bgutils-js and BotGuard entrypoint as an ES2020
# IIFE. Chromium evaluates the committed bundle, which Go embeds from
# internal/browser.
jsbundle-browser: $(BROWSER_BUNDLE_OUT)

# WAXSEAL_BUNDLE_OUT is passed explicitly, not left to the script's default, so
# an exported value in the caller's environment cannot silently redirect the
# build while the echo below reports the untouched committed file's size.
$(BROWSER_BUNDLE_OUT): build/js/build-browser.mjs build/js/browser_entrypoint.js build/js/package.json build/js/package-lock.json
	cd build/js && npm ci --no-audit --no-fund --silent \
	  && WAXSEAL_BUNDLE_OUT="$(CURDIR)/$@" node build-browser.mjs
	@echo "built $@ ($$(wc -c < $@) bytes)"

# verify-assets rebuilds the bundle in a scratch directory and fails if it
# differs from the working-tree copy (the bytes go:embed reads; this also works
# from a source tarball). It never writes the committed file, so a failed
# `npm ci` cannot break go build; that is also why it does not reuse
# jsbundle-browser. Build and compare are separate steps so a build failure is
# not misreported as a differing bundle.
verify-assets:
	@tmp=$$(mktemp -d) || exit 1; \
	  trap 'rm -rf "$$tmp"' EXIT; \
	  ( cd build/js && npm ci --no-audit --no-fund --silent \
	      && WAXSEAL_BUNDLE_OUT="$$tmp/bundle.js" node build-browser.mjs ) \
	    || { echo "ERROR: could not rebuild the bundle (npm ci or esbuild failed)"; exit 1; }; \
	  if cmp -s "$$tmp/bundle.js" $(BROWSER_BUNDLE_OUT); then \
	    echo "OK: $(BROWSER_BUNDLE_OUT) reproduces from source"; \
	  else \
	    echo "ERROR: $(BROWSER_BUNDLE_OUT) differs from a fresh build"; exit 1; \
	  fi

# release builds the CLI/daemon for Linux, macOS, and Windows (amd64 and arm64)
# into dist/. Each binary embeds the JS bundle but requires a system Chromium or
# Chrome at runtime.
release:
	@mkdir -p $(DIST)
	@for p in $(RELEASE_PLATFORMS); do \
	  os=$${p%/*}; arch=$${p#*/}; \
	  out=$(DIST)/waxseal-$$os-$$arch; \
	  if [ "$$os" = "windows" ]; then out=$$out.exe; fi; \
	  echo "building $$out"; \
	  GOTOOLCHAIN=$(GO_TOOLCHAIN) CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch go build -trimpath \
	    -ldflags "-s -w -X main.version=$(VERSION)" -o $$out ./cmd/waxseal || exit 1; \
	done
	@echo "release binaries in $(DIST)/ (each requires a system Chromium at runtime)"

# Publishing to GHCR: each architecture builds, smoke-tests, and pushes its own
# $(IMAGE):VERSION-ARCH tag on a native host, then one docker-manifest run
# assembles the plain $(IMAGE):VERSION tag from them. docker-login pipes the gh
# token to docker on stdin. A full release from two machines is:
#   make docker-push VERSION=1.0.0          # on an amd64 host
#   make docker-push VERSION=1.0.0          # on an arm64 host
#   PUSH_LATEST=1 make docker-manifest VERSION=1.0.0

# docker-build builds the image for this host's arch. Besides the per-arch tag
# the manifest uses, it tags VERSION and latest locally, so compose on this
# machine runs the local build (docs/deployment.md, "Build the image yourself").
# BuildKit is required: the Dockerfile has a syntax directive and cache mounts.
docker-build:
	DOCKER_BUILDKIT=1 docker build --build-arg VERSION=$(VERSION) \
	  -t $(IMAGE):$(VERSION)-$(ARCH) -t $(IMAGE):$(VERSION) -t $(IMAGE):latest .

# docker-smoke builds the image and proves it can start Chromium, fetch a page
# over HTTP, render it, and run JavaScript: `doctor --stop-after-load` loads a
# page it serves itself on loopback (a data: page would skip the network
# service). --network none keeps YouTube's view of a datacenter IP out of the
# verdict, so a red run means the image is broken. --pull=never keeps the probe
# on the local build even when this host is logged in to the registry. The
# second run starts the daemon on the same network, where its warm-up cannot
# reach YouTube: it must stay up and pass the image's own health probe. Its
# container is named before it starts and removed by a trap that also catches
# INT and TERM, since dash runs an EXIT trap on neither.
docker-smoke: docker-build
	docker run --rm --network none --shm-size=1gb --pull=never \
	  --entrypoint waxseal $(IMAGE):$(VERSION)-$(ARCH) doctor --stop-after-load
	@name=waxseal-smoke-$$$$; \
	  trap 'docker rm -f "$$name" >/dev/null 2>&1' EXIT; trap 'exit 130' INT TERM; \
	  docker run -d --name "$$name" --network none --shm-size=1gb --pull=never \
	    $(IMAGE):$(VERSION)-$(ARCH) >/dev/null || exit 1; \
	  n=0; until docker exec "$$name" waxseal ping --strict --timeout 5s >/dev/null 2>&1; do \
	    n=$$((n+1)); \
	    if [ "$$n" -ge 60 ] || [ "$$(docker inspect -f '{{.State.Running}}' "$$name")" != true ]; then \
	      echo "ERROR: the daemon did not stay up and serve with no network"; \
	      docker logs --tail 20 "$$name"; exit 1; fi; \
	    sleep 1; \
	  done; \
	  echo "OK: the daemon serves after a warm-up that cannot reach YouTube"
	@out=$$(docker run --rm --pull=never --entrypoint /bin/ls \
	  $(IMAGE):$(VERSION)-$(ARCH) /usr/share/doc/waxseal) || exit 1; \
	  for f in LICENSE THIRD-PARTY-NOTICES.md; do \
	    echo "$$out" | grep -qxF "$$f" || { \
	      echo "ERROR: /usr/share/doc/waxseal has no $$f"; exit 1; }; \
	  done; \
	  echo "OK: the image carries LICENSE and THIRD-PARTY-NOTICES.md"

# compose-check validates compose.yaml and checks that it resolves to the image
# this Makefile publishes, so a rename here cannot leave it pulling the old
# name. It reads the resolved model, not the text, so a comment or quoted value
# cannot fool it. TestREADMEEmbedsComposeFile checks the README's copy.
compose-check: export WAXSEAL_TZ = Etc/UTC
compose-check:
	docker compose -f compose.yaml config --quiet
	@images=$$(docker compose -f compose.yaml config --images) || exit 1; \
	  echo "$$images" | grep -qF '$(IMAGE):' || { \
	    echo "ERROR: compose.yaml resolves to '$$images', not $(IMAGE)"; exit 1; }; \
	  echo "OK: compose.yaml is valid and pulls $(IMAGE)"

# release-guard refuses to publish the default/empty VERSION, which would tag an
# unreleased build and (with PUSH_LATEST=1) repoint the public :latest at it. It
# guards both the per-arch push and the manifest that assembles them.
release-guard:
	@if [ -z "$(VERSION)" ] || [ "$(VERSION)" = "dev" ]; then \
	  echo "ERROR: publishing needs VERSION=x.y.z (not empty or 'dev')"; exit 1; fi

# docker-login signs in to GHCR with the gh token. It reports whether gh is not
# logged in or is missing the write:packages scope.
docker-login:
	@gh auth status >/dev/null 2>&1 || { \
	  echo "not logged in to gh. Run once, then retry:"; \
	  echo "    gh auth login"; \
	  exit 1; }
	@gh api -i user 2>/dev/null | grep -qi '^X-Oauth-Scopes:.*write:packages' || { \
	  echo "gh token is missing the 'write:packages' scope. Run once, then retry:"; \
	  echo "    gh auth refresh -h github.com -s write:packages"; \
	  exit 1; }
	@gh auth token | docker login $(REGISTRY) -u $(IMAGE_OWNER) --password-stdin

# docker-push validates VERSION and authentication, then builds, smoke-tests, and
# pushes this host's per-arch tag alone. The plain VERSION and latest tags belong
# to the manifest, so nothing here can repoint them at a single architecture.
docker-push: release-guard docker-login docker-push-authed

# docker-push-authed is docker-push for a caller already logged in to the
# registry, the way docker-manifest-authed is for docker-manifest. The smoke test
# runs before the push, so a broken image never reaches the registry.
docker-push-authed: release-guard docker-smoke
	docker push $(IMAGE):$(VERSION)-$(ARCH)
	@echo "pushed $(IMAGE):$(VERSION)-$(ARCH); run docker-manifest once every arch is pushed"

# docker-manifest assembles the plain VERSION tag from the per-arch tags already
# in the registry, signing in the way docker-push does. A caller authenticated
# some other way runs docker-manifest-authed, as the release workflow does: its
# Actions token is not a gh OAuth token, so it fails docker-login's scope check.
docker-manifest: docker-login docker-manifest-authed

# docker-manifest-authed does the assembly itself, assuming a registry login is
# already in place. It moves :latest too when PUSH_LATEST=1, then inspects what
# it published and fails unless every arch in ARCHES appears, so the multi-arch
# claim is proved at release time.
docker-manifest-authed: release-guard
	docker buildx imagetools create -t $(IMAGE):$(VERSION) \
	  $(foreach a,$(ARCHES),$(IMAGE):$(VERSION)-$(a))
	@if [ "$(PUSH_LATEST)" = "1" ]; then \
	  docker buildx imagetools create -t $(IMAGE):latest \
	    $(foreach a,$(ARCHES),$(IMAGE):$(VERSION)-$(a)) && echo "moved :latest"; \
	else \
	  echo "PUSH_LATEST=0; :latest not moved"; \
	fi
	@out=$$(docker buildx imagetools inspect $(IMAGE):$(VERSION)) || exit 1; \
	  echo "$$out"; \
	  for a in $(ARCHES); do \
	    echo "$$out" | grep -q "linux/$$a" || { \
	      echo "ERROR: $(IMAGE):$(VERSION) has no linux/$$a entry"; exit 1; }; \
	  done; \
	  echo "OK: $(IMAGE):$(VERSION) covers $(ARCHES)"

# image-name prints the image reference, so the release workflow attests the
# name this file tags rather than a copy of it.
image-name:
	@echo $(IMAGE)

# docker-digest prints what this host's per-arch tag resolves to in the
# registry, and docker-manifest-digest what the multi-arch VERSION tag resolves
# to. The release workflow attests both.
docker-digest:
	@docker buildx imagetools inspect $(IMAGE):$(VERSION)-$(ARCH) --format '{{.Manifest.Digest}}'

docker-manifest-digest:
	@docker buildx imagetools inspect $(IMAGE):$(VERSION) --format '{{.Manifest.Digest}}'

# deps installs the Node toolchain used to rebuild the browser bundle
# (deterministically, from the committed lockfile).
deps:
	cd build/js && npm ci --no-audit --no-fund

clean:
	rm -rf $(DIST)
