.PHONY: all build test fmt vet cyclo ineffassign misspell staticcheck govulncheck lint check site hero

all: check

SOURCE_FILES = $(shell find . -path ./.claude -prune -o -path ./.git -prune -o -type f -print)

build:
	go build ./...

test:
	go test -race ./...

fmt:
	@output=$$(gofmt -s -d $(filter %.go,$(SOURCE_FILES))); \
	if [ -n "$$output" ]; then echo "$$output"; exit 1; fi

vet:
	go vet ./...

cyclo:
	gocyclo -over 15 .

ineffassign:
	ineffassign ./...

misspell:
	misspell -error $(filter-out ./theme/vendor/%,$(SOURCE_FILES))

staticcheck:
	staticcheck ./...

govulncheck:
	govulncheck ./...

lint: fmt vet cyclo ineffassign misspell staticcheck govulncheck

check: build test lint

# peekm.dev: site/ plus the app fonts and the README screenshot.
site:
	mkdir -p site/fonts && cp theme/fonts/*.woff2 site/fonts/ && cp assets/hero*.png site/

# README + peekm.dev screenshots: the demo session rendered by the real transcript handler (sitedemo_test.go).
hero:
	dir=$$(mktemp -d) && go test -count=1 -run '^TestSiteDemo$$' . -args -site-demo-out=$$dir/demo.html && node scripts/hero.mjs $$dir/demo.html assets/hero.png assets/hero-phone.png
