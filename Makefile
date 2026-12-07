# webtile-scrape build, test, and quality-gate targets.

MODULE  := github.com/webtile-oss/scrape
BIN     := bin/webtile-scrape
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT  ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo unknown)
DATE    ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
LDFLAGS := -s -w -X $(MODULE)/internal/version.Version=$(VERSION) -X $(MODULE)/internal/version.Commit=$(COMMIT) -X $(MODULE)/internal/version.Date=$(DATE)
ALLOWED_LICENSES := MIT,BSD-2-Clause,BSD-3-Clause,Apache-2.0,ISC,Unlicense

.PHONY: build test test-race test-stress test-e2e test-live check-install bench lint vet fmt fmt-check tidy-check vuln check-licenses clean check

build:
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o $(BIN) ./cmd/webtile-scrape

test:
	go test ./...

test-race:
	go test -race ./...

# test-stress repeats every package under the race detector to expose flaky, order-dependent and racy tests.
test-stress:
	go test -race -count=5 ./...

# test-e2e builds the binary into a scratch directory under TMPDIR, runs the end-to-end suite against it, and removes the
# binary and the directory afterwards. It needs Linux and a Chromium binary (WEBTILE_SCRAPE_BROWSER_BIN, default /usr/bin/brave-browser).
test-e2e:
	@test -n "$(TMPDIR)" || { echo "test-e2e needs TMPDIR, the disk-backed scratch directory" >&2; exit 1; }
	dir=`mktemp -d -p "$(TMPDIR)"` && \
	trap 'rm -f "$$dir/webtile-scrape"; rmdir "$$dir"' EXIT && \
	CGO_ENABLED=0 go build -o "$$dir/webtile-scrape" ./cmd/webtile-scrape && \
	WEBTILE_SCRAPE_E2E_BIN="$$dir/webtile-scrape" WEBTILE_SCRAPE_TEST_BROWSER=1 WEBTILE_SCRAPE_BROWSER_BIN="$(or $(WEBTILE_SCRAPE_BROWSER_BIN),/usr/bin/brave-browser)" \
		go test -tags e2e -race -count=1 -timeout 15m ./internal/e2e/

# test-live runs the opt-in live web accuracy suite against real origins. It is never part of check or CI.
test-live:
	go test -v -tags live -count=1 -timeout 20m ./internal/livetest/

# check-install verifies scripts/install.sh offline against a local fake release archive. It is not part of check.
check-install:
	@test -n "$(TMPDIR)" || { echo "check-install needs TMPDIR, the disk-backed scratch directory" >&2; exit 1; }
	sh scripts/install_test.sh

bench:
	go test -run xxx -bench . -benchmem ./...

lint:
	golangci-lint run ./...

vet:
	go vet ./...

fmt:
	gofmt -s -w .

fmt-check:
	@test -z "$$(gofmt -s -l .)" || { gofmt -s -l .; echo "gofmt: run make fmt"; exit 1; }

# tidy-check fails when go.mod or go.sum is not what go mod tidy would write.
tidy-check:
	go mod tidy -diff

vuln:
	govulncheck ./...

# The bogdanfinn modules are BSD-3-Clause but go-licenses cannot classify them (tls-client has a
# non-standard disclaimer typo, fhttp ships no LICENSE file). They are verified by hand and attributed
# in THIRD_PARTY_NOTICES.md.
check-licenses:
	go run github.com/google/go-licenses@v1.6.0 check ./... --allowed_licenses=$(ALLOWED_LICENSES) --ignore github.com/bogdanfinn/tls-client --ignore github.com/bogdanfinn/fhttp

clean:
	rm -rf bin

check: fmt-check tidy-check vet lint test-race build
