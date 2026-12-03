.PHONY: build test run prompt dry-run image

# Your own brief, if you've made one (cp prompt.example.md prompt.md);
# otherwise curio uses the example.
export PROMPT_FILE ?= $(wildcard prompt.md)

build:
	go build -o curio ./cmd/curio

test:
	go vet ./...
	go test -race -count=1 ./...

# The site on :8080 with a local database, curating at CURATE_AT (default 06:30).
run: build
	DATA_DIR=data ./curio serve

# What Claude would be asked today.
prompt: build
	DATA_DIR=data ./curio prompt

# Research today's picks with your own Claude Code login, without saving them.
dry-run: build
	DATA_DIR=data ./curio curate -dry-run

image:
	docker build -t curio:dev .
