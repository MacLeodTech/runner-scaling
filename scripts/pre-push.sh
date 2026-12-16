#!/bin/sh
# Runs the checks CI runs first, so a push does not fail on gofmt, vet or a race. Install once:
#   ln -s ../../scripts/pre-push.sh .git/hooks/pre-push
# Skip in an emergency with: git push --no-verify
set -eu
cd "$(git rev-parse --show-toplevel)"
bad=$(gofmt -l .)
if [ -n "$bad" ]; then echo "gofmt needed on:"; echo "$bad"; exit 1; fi
go vet ./...
go test -race -count=1 ./...
CGO_ENABLED=0 go test -c -o /dev/null ./internal/fence
