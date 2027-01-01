GO          ?= go
ARCH        ?= amd64
BIN         := bin
# What the programs report; empty: the one in internal/version. A release sets it from its tag
VERSION     ?=
LDFLAGS     := -s -w$(if $(VERSION), -X github.com/Danutu89/safepit/internal/version.Version=$(VERSION))
# Empty: the default of the template (scripts/build-rootfs.sh)
ROOTFS_SIZE ?=
TEMPLATE    ?= base
FORMAT      ?= ext4

.PHONY: dev test test-race vet fmt build build-linux build-guest rootfs clean bench fuzz

## dev: gateway + node + local runtime on http://localhost:8080 (no KVM needed)
dev:
	$(GO) run ./cmd/sp server --runtime=local --listen=:8080 --data-dir=.safepit-dev --egress-allow='*' --idle-timeout=10m

## test: unit + end-to-end tests (macOS/Linux, no root, no KVM)
test:
	$(GO) test ./...

test-race:
	$(GO) test -race ./...

## bench: measure a real server over HTTP, about 3 minutes (docs/PERFORMANCE.md)
##   make bench BENCH_OUT=new.json BENCH_OLD=old.json BENCH_FLAGS='-only exec/'
BENCH_OUT ?= $(BIN)/bench.json
bench:
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags '$(LDFLAGS)' -o $(BIN)/safepit-bench ./cmd/safepit-bench
	$(BIN)/safepit-bench run -o $(BENCH_OUT) $(BENCH_FLAGS)
	$(if $(BENCH_OLD),$(BIN)/safepit-bench compare $(BENCH_OLD) $(BENCH_OUT))

## fuzz: every Fuzz* test for FUZZTIME each, one after another (docs/TESTING.md)
##   make fuzz FUZZTIME=10m FUZZ='FuzzREST|FuzzMCP'
FUZZTIME ?= 30s
FUZZ     ?=
fuzz:
	GO='$(GO)' FUZZTIME='$(FUZZTIME)' FUZZ='$(FUZZ)' scripts/fuzz.sh

## notices: write THIRD_PARTY_NOTICES again, after a change of dependencies; a test compares it
.PHONY: notices
notices:
	$(GO) test ./scripts -run TestThirdPartyNotices -count=1 -update-notices

vet:
	$(GO) vet ./...

fmt:
	gofmt -w .

## build: Safepit and guest-agent for this machine
build:
	$(GO) build -o $(BIN)/sp ./cmd/sp
	$(GO) build -o $(BIN)/guest-agent ./cmd/guest-agent

## build-linux: static Safepit for Linux servers (ARCH=amd64|arm64)
build-linux:
	CGO_ENABLED=0 GOOS=linux GOARCH=$(ARCH) $(GO) build -trimpath -ldflags '$(LDFLAGS)' -o $(BIN)/safepit-linux-$(ARCH) ./cmd/sp

## build-guest: static guest-agent and init baked into the rootfs of every template
build-guest: $(BIN)/safepit-init-linux-$(ARCH)
	CGO_ENABLED=0 GOOS=linux GOARCH=$(ARCH) $(GO) build -trimpath -ldflags '$(LDFLAGS)' -o $(BIN)/guest-agent-linux-$(ARCH) ./cmd/guest-agent

# PID 1 of the VMs, in C. Not made again until its source changes.
$(BIN)/safepit-init-linux-%: cmd/guest-init/init.c scripts/build-init.sh
	mkdir -p $(BIN)
	sh scripts/build-init.sh $* $@

## kernel: Linux 6.12 LTS for the guests of Firecracker, from templates/base/kernel.config, as
##   bin/vmlinux-$(ARCH) (needs Docker; ARCH=amd64|arm64; CPUS=N builds with no more than N)
.PHONY: kernel
kernel:
	mkdir -p $(BIN)
	sh scripts/build-kernel.sh $(ARCH) $(BIN)/vmlinux-$(ARCH)

## image: the server's container image, as safepit:$(VERSION) or safepit:dev (needs Docker; ARCH=amd64|arm64)
.PHONY: image
image:
	rm -rf $(BIN)/image
	mkdir -p $(BIN)/image
	cp LICENSE THIRD_PARTY_NOTICES $(BIN)/image/
	CGO_ENABLED=0 GOOS=linux GOARCH=$(ARCH) $(GO) build -trimpath -ldflags '$(LDFLAGS)' -o $(BIN)/image/safepit-linux-$(ARCH) ./cmd/sp
	docker build --platform linux/$(ARCH) -f deploy/docker/Dockerfile --build-arg VERSION=$(or $(VERSION),dev) -t safepit:$(or $(VERSION),dev) $(BIN)/image

## rootfs: image of TEMPLATE=base|coding-agent|desktop|docker|github-runner|navi|t3os, FORMAT=ext4 (Firecracker; needs mkfs.ext4) or tar (gVisor); needs Docker; ARCH=amd64|arm64
rootfs:
	scripts/build-rootfs.sh --template $(TEMPLATE) --format $(FORMAT) --arch $(ARCH) --size "$(ROOTFS_SIZE)"

clean:
	rm -rf $(BIN) dist .safepit-dev

.PHONY: release

## release: dist/ with all that a server or a computer downloads, for amd64 and arm64: static Linux
##   binaries, the CLI for macOS, units, installers, the base template and SHA256SUMS (needs Docker,
##   or root on Linux; see scripts/build-rootfs.sh). AGENT_TEMPLATES=DIR adds the
##   coding-agent-rootfs-{amd64,arm64}.tar.gz of that directory, and those of docker if it has them
release:
	rm -rf dist
	mkdir -p dist
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 $(GO) build -trimpath -ldflags '$(LDFLAGS)' -o dist/safepit-linux-amd64 ./cmd/sp
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 $(GO) build -trimpath -ldflags '$(LDFLAGS)' -o dist/safepit-linux-arm64 ./cmd/sp
	CGO_ENABLED=0 GOOS=darwin GOARCH=amd64 $(GO) build -trimpath -ldflags '$(LDFLAGS)' -o dist/safepit-darwin-amd64 ./cmd/sp
	CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 $(GO) build -trimpath -ldflags '$(LDFLAGS)' -o dist/safepit-darwin-arm64 ./cmd/sp
	cp LICENSE THIRD_PARTY_NOTICES dist/
	cp scripts/install.sh dist/install.sh
	# The installers of a release install that release.
	for f in selfhost.sh node-install.sh install-cli.sh; do \
		sed 's/^  RELEASE=""$$/  RELEASE="$(if $(VERSION),v$(VERSION))"/' "scripts/$$f" > "dist/$$f" || exit 1; \
	done
	chmod 0755 dist/install.sh dist/install-cli.sh dist/selfhost.sh dist/node-install.sh
	set -e; for a in amd64 arm64; do \
		scripts/build-rootfs.sh --template base --format tar --arch $$a; \
		gzip -nc "$(BIN)/base-rootfs-$$a.tar" > "dist/base-rootfs-$$a.tar.gz"; \
		rm -f "$(BIN)/base-rootfs-$$a.tar"; \
	done
	$(if $(AGENT_TEMPLATES),cp "$(AGENT_TEMPLATES)/coding-agent-rootfs-amd64.tar.gz" "$(AGENT_TEMPLATES)/coding-agent-rootfs-arm64.tar.gz" dist/)
	$(if $(AGENT_TEMPLATES),if ls "$(AGENT_TEMPLATES)"/docker-rootfs-*.tar.gz >/dev/null 2>&1; then cp "$(AGENT_TEMPLATES)/docker-rootfs-amd64.tar.gz" "$(AGENT_TEMPLATES)/docker-rootfs-arm64.tar.gz" dist/; fi)
	@if [ -d deploy/systemd ]; then for f in deploy/systemd/*.service; do [ -f "$$f" ] || continue; cp "$$f" dist/; done; fi
	cd dist && set -- safepit-linux-amd64 safepit-linux-arm64 safepit-darwin-amd64 safepit-darwin-arm64 *-rootfs-*.tar.gz install.sh install-cli.sh selfhost.sh node-install.sh LICENSE THIRD_PARTY_NOTICES && for f in *.service; do [ -f "$$f" ] || continue; set -- "$$@" "$$f"; done && if command -v sha256sum >/dev/null 2>&1; then sha256sum "$$@" > SHA256SUMS; else shasum -a 256 "$$@" > SHA256SUMS; fi

.PHONY: selfhost

# As in rootfs, a list: TEMPLATES='base coding-agent'.
TEMPLATES ?= base
COMPRESS ?= gzip -nc
# For CI: a directory of images made before, which are taken as they are.
ROOTFS_CACHE ?=
SELFHOST = $(BIN)/safepit-selfhost-$(ARCH)

## selfhost: all that scripts/selfhost.sh, or node-install.sh, installs on one server, in one directory (needs Docker)
##   make selfhost ARCH=amd64|arm64 TEMPLATES='base coding-agent'
selfhost:
	rm -rf $(SELFHOST)
	mkdir -p $(SELFHOST)
	CGO_ENABLED=0 GOOS=linux GOARCH=$(ARCH) $(GO) build -trimpath -ldflags '$(LDFLAGS)' -o $(SELFHOST)/safepit-linux-$(ARCH) ./cmd/sp
	cp LICENSE scripts/install.sh scripts/selfhost.sh scripts/node-install.sh deploy/systemd/safepit-server.service deploy/systemd/safepit-node.service deploy/systemd/safepit-gateway@.service $(SELFHOST)/
	set -e; for t in $(TEMPLATES); do \
		f="$$t-rootfs-$(ARCH).tar"; \
		if [ -n "$(ROOTFS_CACHE)" ] && [ -f "$(ROOTFS_CACHE)/$$f.gz" ]; then cp "$(ROOTFS_CACHE)/$$f.gz" $(SELFHOST)/; continue; fi; \
		scripts/build-rootfs.sh --template "$$t" --format tar --arch $(ARCH); \
		$(COMPRESS) "$(BIN)/$$f" > "$(SELFHOST)/$$f.gz"; \
		rm -f "$(BIN)/$$f"; \
		if [ -n "$(ROOTFS_CACHE)" ]; then mkdir -p "$(ROOTFS_CACHE)"; cp "$(SELFHOST)/$$f.gz" "$(ROOTFS_CACHE)/"; fi; \
	done
	cd $(SELFHOST) && if command -v sha256sum >/dev/null 2>&1; then sha256sum -- * > ../SHA256SUMS.tmp; else shasum -a 256 -- * > ../SHA256SUMS.tmp; fi && mv ../SHA256SUMS.tmp SHA256SUMS
	@echo "$(SELFHOST) is ready; on the server: sudo sh selfhost.sh"
