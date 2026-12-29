.PHONY: all build test test-race test-integration check-test-tools lint lint-windows tools fmt clean install run release release-all \
       build-windows build-darwin build-linux check check-gitattributes check-shell-style check-docs check-terms

# Go parameters
GOCMD=go
GOBUILD=$(GOCMD) build
GOCLEAN=$(GOCMD) clean
GOTEST=$(GOCMD) test
GOGET=$(GOCMD) get
GOMOD=$(GOCMD) mod
GOFMT=$(GOCMD) fmt

# Linting. One file names the linter version — .golangci-lint-version, read here
# and by both CI jobs (golangci-lint-action, install-mode: goinstall) — so the pin
# cannot drift between the three. misc/run-golangci-lint.sh runs it, preferring an
# installed binary that satisfies both halves of the pin (the version, and a
# toolchain no older than go.mod declares: a golangci-lint built by an older Go
# cannot read this module at all) and falling back to `go run pkg@version`, which
# compiles the pinned tag with this module's toolchain the way CI does — the
# command for each path lives in that script. `make tools` installs the preferred
# binary.
GOLANGCI_LINT_VERSION=$(shell cat .golangci-lint-version)

# Binary names
MAIN_BINARY=alayacore

# Build flags
VERSION=$(shell git describe --tags --always --dirty 2>/dev/null || echo "dev")
LDFLAGS=-ldflags "-X github.com/alayacore/alayacore/internal/version.Version=$(VERSION)"
RELEASE_LDFLAGS=-ldflags "-s -w -X github.com/alayacore/alayacore/internal/version.Version=$(VERSION)"
BUILDTAGS=-tags netgo

all: test build

## build: Build main binary for the current OS (static)
build:
	CGO_ENABLED=0 $(GOBUILD) $(BUILDTAGS) $(LDFLAGS) -o $(MAIN_BINARY) .

## build-windows: Build for Windows (amd64 + arm64)
build-windows:
	CGO_ENABLED=0 GOOS=windows GOARCH=amd64 $(GOBUILD) $(BUILDTAGS) $(LDFLAGS) -o $(MAIN_BINARY)-windows-amd64.exe .
	CGO_ENABLED=0 GOOS=windows GOARCH=arm64 $(GOBUILD) $(BUILDTAGS) $(LDFLAGS) -o $(MAIN_BINARY)-windows-arm64.exe .

## build-darwin: Build for macOS (amd64 + arm64)
build-darwin:
	CGO_ENABLED=0 GOOS=darwin GOARCH=amd64 $(GOBUILD) $(BUILDTAGS) $(LDFLAGS) -o $(MAIN_BINARY)-darwin-amd64 .
	CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 $(GOBUILD) $(BUILDTAGS) $(LDFLAGS) -o $(MAIN_BINARY)-darwin-arm64 .

## build-linux: Build for Linux (amd64, arm64, arm, 386, riscv64, loong64, ppc64le, s390x)
build-linux:
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 $(GOBUILD) $(BUILDTAGS) $(LDFLAGS) -o $(MAIN_BINARY)-linux-amd64 .
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 $(GOBUILD) $(BUILDTAGS) $(LDFLAGS) -o $(MAIN_BINARY)-linux-arm64 .
	CGO_ENABLED=0 GOOS=linux GOARCH=arm GOARM=7 $(GOBUILD) $(BUILDTAGS) $(LDFLAGS) -o $(MAIN_BINARY)-linux-arm .
	CGO_ENABLED=0 GOOS=linux GOARCH=386 $(GOBUILD) $(BUILDTAGS) $(LDFLAGS) -o $(MAIN_BINARY)-linux-386 .
	CGO_ENABLED=0 GOOS=linux GOARCH=riscv64 $(GOBUILD) $(BUILDTAGS) $(LDFLAGS) -o $(MAIN_BINARY)-linux-riscv64 .
	CGO_ENABLED=0 GOOS=linux GOARCH=loong64 $(GOBUILD) $(BUILDTAGS) $(LDFLAGS) -o $(MAIN_BINARY)-linux-loong64 .
	CGO_ENABLED=0 GOOS=linux GOARCH=ppc64le $(GOBUILD) $(BUILDTAGS) $(LDFLAGS) -o $(MAIN_BINARY)-linux-ppc64le .
	CGO_ENABLED=0 GOOS=linux GOARCH=s390x $(GOBUILD) $(BUILDTAGS) $(LDFLAGS) -o $(MAIN_BINARY)-linux-s390x .

## release: Build optimized release binary for the current OS (stripped)
release:
	CGO_ENABLED=0 $(GOBUILD) $(BUILDTAGS) $(RELEASE_LDFLAGS) -o $(MAIN_BINARY) .

## release-all: Build optimized release binaries for all platforms
release-all:
	CGO_ENABLED=0 GOOS=windows GOARCH=amd64 $(GOBUILD) $(BUILDTAGS) $(RELEASE_LDFLAGS) -o $(MAIN_BINARY)-windows-amd64.exe .
	CGO_ENABLED=0 GOOS=windows GOARCH=arm64 $(GOBUILD) $(BUILDTAGS) $(RELEASE_LDFLAGS) -o $(MAIN_BINARY)-windows-arm64.exe .
	CGO_ENABLED=0 GOOS=darwin GOARCH=amd64 $(GOBUILD) $(BUILDTAGS) $(RELEASE_LDFLAGS) -o $(MAIN_BINARY)-darwin-amd64 .
	CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 $(GOBUILD) $(BUILDTAGS) $(RELEASE_LDFLAGS) -o $(MAIN_BINARY)-darwin-arm64 .
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 $(GOBUILD) $(BUILDTAGS) $(RELEASE_LDFLAGS) -o $(MAIN_BINARY)-linux-amd64 .
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 $(GOBUILD) $(BUILDTAGS) $(RELEASE_LDFLAGS) -o $(MAIN_BINARY)-linux-arm64 .
	CGO_ENABLED=0 GOOS=linux GOARCH=arm GOARM=7 $(GOBUILD) $(BUILDTAGS) $(RELEASE_LDFLAGS) -o $(MAIN_BINARY)-linux-arm .
	CGO_ENABLED=0 GOOS=linux GOARCH=386 $(GOBUILD) $(BUILDTAGS) $(RELEASE_LDFLAGS) -o $(MAIN_BINARY)-linux-386 .
	CGO_ENABLED=0 GOOS=linux GOARCH=riscv64 $(GOBUILD) $(BUILDTAGS) $(RELEASE_LDFLAGS) -o $(MAIN_BINARY)-linux-riscv64 .
	CGO_ENABLED=0 GOOS=linux GOARCH=loong64 $(GOBUILD) $(BUILDTAGS) $(RELEASE_LDFLAGS) -o $(MAIN_BINARY)-linux-loong64 .
	CGO_ENABLED=0 GOOS=linux GOARCH=ppc64le $(GOBUILD) $(BUILDTAGS) $(RELEASE_LDFLAGS) -o $(MAIN_BINARY)-linux-ppc64le .
	CGO_ENABLED=0 GOOS=linux GOARCH=s390x $(GOBUILD) $(BUILDTAGS) $(RELEASE_LDFLAGS) -o $(MAIN_BINARY)-linux-s390x .

## The external tool the suite tests against: tmux is the terminal replay test's
## reference terminal. This list is the requirement — `make test` refuses to run
## without it, because `go test` shows a skip only with -v and a run that was
## meant to be complete must not quietly lose a file's worth of tests. `go test
## ./...` on its own still skips those tests, which is what a box without it
## should do.
##
## .github/actions/test-deps/action.yml installs it, from the same list.
TEST_TOOLS=tmux

## check-test-tools: Refuse to run the suite when a tool it tests against is absent
check-test-tools:
	@for t in $(TEST_TOOLS); do \
		command -v $$t >/dev/null 2>&1 || { \
			echo "make test needs $$t: install it, or run 'go test ./...' to skip the tests that need it (CI installs it via .github/actions/test-deps)" >&2; \
			exit 1; \
		}; \
	done

## test: Run all tests, in a shuffled order (the order CI uses)
test: check-test-tools
	$(GOTEST) -shuffle=on -v ./...

## test-race: The same suite under the race detector (also needs the tools)
test-race: check-test-tools
	$(GOTEST) -race -shuffle=on ./...

# The suite that reaches real provider APIs. It needs credentials no CI holds, so
# a hand runs it and each test skips when its own provider's keys are absent —
# which is the normal case, and must not read as a pass. What keeps it alive
# between runs is `vet` above: the tag is what makes the compiler read the file,
# and a suite that does not compile is worse than one that skips.
## test-integration: The provider suite against real APIs (needs its own keys; each test skips without them)
test-integration:
	$(GOTEST) -tags=integration -v ./internal/chat/providers/

## bench: Run every benchmark once, comparing nothing (the CI smoke check)
bench:
	$(GOTEST) -run='^$$' -bench=. -benchtime=1x ./...

## test-coverage: Run tests with coverage
test-coverage:
	$(GOTEST) -v -coverprofile=coverage.out ./...
	$(GOCMD) tool cover -html=coverage.out -o coverage.html

## tools: Install the pinned golangci-lint, built with this module's toolchain (needs the network once)
tools:
	$(GOCMD) install github.com/golangci/golangci-lint/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION)

## lint: Run golangci-lint (the version CI runs, built with this module's toolchain)
lint:
	./misc/run-golangci-lint.sh

## lint-windows: Lint the whole tree for GOOS=windows (the run CI's windows job makes)
##
## `make lint` reads no //go:build windows file on Linux — the constraint removes
## the file from the package before the linter is handed one — and `vet-windows`
## compiles them without having an opinion on import order, so a goimports finding
## in a `*_windows_test.go` import block reaches CI and nowhere earlier. Same
## scope as the CI step, same pin.
lint-windows:
	GOOS=windows ./misc/run-golangci-lint.sh

## fmt: Format code
fmt:
	$(GOFMT) ./...

# A build tag only adds files, so vetting with the tag type-checks strictly more
# than vetting without. The providers' integration suite sits behind `integration`
# and no other gate here passed the tag, so a callback signature change left it
# uncompilable with every gate green.
## vet: Run go vet, the build-tagged files included
vet:
	$(GOCMD) vet -tags=integration ./...

## vet-windows: Type-check every package, test files included, for GOOS=windows
##
## `go vet` on this host reads no Windows file, and `GOOS=windows go build` reads
## only the non-test ones — so a mistake in a `*_windows_test.go` reaches CI's
## windows job and nowhere earlier. This is the check that compiles them, and it
## carries the same tag CI's windows job does: a local half that reads less than
## the job it stands in for is a green local run and a red build.
vet-windows:
	GOOS=windows $(GOCMD) vet -tags=integration ./...

## clean: Clean build artifacts
clean:
	$(GOCLEAN)
	rm -f $(MAIN_BINARY) $(MAIN_BINARY).exe
	rm -f $(MAIN_BINARY)-windows-amd64.exe $(MAIN_BINARY)-windows-arm64.exe
	rm -f $(MAIN_BINARY)-darwin-amd64 $(MAIN_BINARY)-darwin-arm64
	rm -f $(MAIN_BINARY)-linux-amd64 $(MAIN_BINARY)-linux-arm64 $(MAIN_BINARY)-linux-arm $(MAIN_BINARY)-linux-386 $(MAIN_BINARY)-linux-riscv64 $(MAIN_BINARY)-linux-loong64 $(MAIN_BINARY)-linux-ppc64le $(MAIN_BINARY)-linux-s390x
	rm -f coverage.out coverage.html

## install: Install main binary to GOPATH/bin
install:
	CGO_ENABLED=0 $(GOCMD) install $(BUILDTAGS) $(LDFLAGS) .

## mod: Download and tidy modules
mod:
	$(GOMOD) download
	$(GOMOD) tidy

## run: Run the main binary
run:
	CGO_ENABLED=0 $(GOBUILD) $(BUILDTAGS) -o $(MAIN_BINARY) .
	./$(MAIN_BINARY)

## check-gitattributes: Assert .gitattributes still does what it says (misc/check-gitattributes.sh)
check-gitattributes:
	./misc/check-gitattributes.sh

## check-shell-style: Assert shell scripts indent with tabs, like Go (misc/check-shell-style.sh)
check-shell-style:
	./misc/check-shell-style.sh

## check-docs: Assert the docs hold nothing the build can decide (misc/check-docs.sh)
check-docs:
	./misc/check-docs.sh

## check-terms: Assert one concept has one name, per docs/vocabulary.md (misc/check-terms.sh)
check-terms:
	./misc/check-terms.sh

## check-yaml-block-scalars: Re-verify our block scalars against yaml.v3 (misc/check-yaml-block-scalars.sh; needs yaml.v3 on disk, so it is not in `check`)
check-yaml-block-scalars:
	./misc/check-yaml-block-scalars.sh

## check: Run all checks (attributes, shell style, doc links, terms, fmt, vet, windows vet, lint, windows lint, test, bench)
check: check-gitattributes check-shell-style check-docs check-terms fmt vet vet-windows lint lint-windows test bench

## pre-commit: Run checks before committing
##
## lint-windows is here and `lint` is not — a GOOS=windows finding is the one
## nothing else on this machine can see before a push (see lint-windows above).
pre-commit: fmt vet vet-windows lint-windows test

## help: Show this help
help:
	@echo "Usage: make [target]"
	@echo ""
	@echo "Targets:"
	@sed -n 's/^## //p' $(MAKEFILE_LIST) | column -t -s ':'
