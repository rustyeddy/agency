#!/usr/bin/env bash
# Smoke tests of the Go checks image. It runs inside the container and writes
# only below a new directory in TMPDIR (default /tmp): see test.sh.
set -euo pipefail

fail() {
	echo "smoke: FAIL: $*" >&2
	exit 1
}

# expect_fail STATUS COMMAND... requires the command to exit with STATUS.
expect_fail() {
	local want=$1 got=0
	shift
	"$@" >"$work/out" 2>&1 || got=$?
	[ "$got" -eq "$want" ] || {
		cat "$work/out" >&2
		fail "$* exited $got, not $want"
	}
}

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
export HOME="$work/home" GOCACHE="$work/gocache" GOPATH="$work/gopath"
export GOPROXY=off GOFLAGS=-mod=readonly
mkdir "$HOME"

echo "smoke: no network"
# /proc/net/dev has two header lines, then one line for each interface.
interfaces=$(awk -F: 'NR > 2 { gsub(/ /, "", $1); print $1 }' /proc/net/dev)
[ "$interfaces" = lo ] || fail "interfaces other than lo: $interfaces (run with --network=none)"

echo "smoke: tools"
for tool in bash git go gofmt gcc make rsync zstd flock tar gzip sha256sum golangci-lint; do
	command -v "$tool" >/dev/null || fail "$tool is missing"
done
for tool in ls grep sed awk find diff; do
	"$tool" --version 2>&1 | grep -q GNU || fail "$tool is not the GNU one"
done
[[ "$(go version)" == "go version go1.25.1 "* ]] || fail "$(go version)"
golangci-lint version | grep -q 'has version 2\.13\.0 ' || fail "$(golangci-lint version)"

echo "smoke: Go build, format, vet, test and race detector"
mkdir "$work/mod"
cd "$work/mod"
printf 'module example.com/smoke\n\ngo 1.25.1\n' >go.mod
cat >count.go <<'EOF'
// Package smoke counts concurrently.
package smoke

import "sync"

// Count returns n, counted by n goroutines.
func Count(n int) int {
	var (
		mu    sync.Mutex
		wg    sync.WaitGroup
		total int
	)
	for range n {
		wg.Go(func() {
			mu.Lock()
			defer mu.Unlock()
			total++
		})
	}
	wg.Wait()
	return total
}
EOF
cat >count_test.go <<'EOF'
package smoke

import "testing"

func TestCount(t *testing.T) {
	if got := Count(100); got != 100 {
		t.Fatalf("Count(100) = %d", got)
	}
}
EOF
printf 'check:\n\ttest -z "$$(gofmt -l .)"\n\tgo vet ./...\n\tgo test -race -count=1 ./...\n' >Makefile
make check
golangci-lint run ./...

# The race detector and the linter must also be able to fail.
cat >race_test.go <<'EOF'
//go:build racy

package smoke

import "testing"

func TestRace(t *testing.T) {
	n, done := 0, make(chan struct{})
	go func() {
		n++
		close(done)
	}()
	n++
	<-done
	t.Log(n)
}
EOF
expect_fail 1 go test -race -count=1 -tags=racy ./...
grep -q 'WARNING: DATA RACE' "$work/out" || fail "the race was not reported"
rm race_test.go
printf 'package smoke\n\nimport "os"\n\nfunc drop() { os.Remove("x") }\n' >lint.go
expect_fail 1 golangci-lint run ./...
grep -q errcheck "$work/out" || fail "lint failed without the expected finding"
rm lint.go

echo "smoke: git"
git init -q -b main .
git add .
git -c user.name=smoke -c user.email=smoke@example.com commit -q -m smoke
git diff --quiet HEAD || fail "the work tree differs from its commit"

echo "smoke: backup and restore"
cd "$work"
mkdir -p data/reports "data/with space" backup restore
printf 'alpha\n' >data/reports/a.txt
printf 'beta\n' >"data/with space/b.txt"
head -c 1048576 /dev/urandom >data/blob.bin
chmod 0600 data/blob.bin
ln -s reports/a.txt data/latest
(cd data && find . -type f -print0 | sort -z | xargs -0 sha256sum) >manifest

(
	flock -n 9 || fail "cannot take the lock"
	# Another open of the lock file must not get it while it is held.
	expect_fail 1 flock -n backup.lock true
	rsync -a --delete data/ backup/
	tar -C backup -cf - . | zstd -q -o backup.tar.zst
) 9>backup.lock
flock -n backup.lock true || fail "the lock was not released"

zstd -q -t backup.tar.zst
zstd -q -dc backup.tar.zst | tar -C restore -xf -
(cd restore && sha256sum --quiet -c ../manifest)
diff -r --no-dereference data restore
[ "$(stat -c %a restore/blob.bin)" = 600 ] || fail "the mode was not restored"
[ "$(readlink restore/latest)" = reports/a.txt ] || fail "the link was not restored"
[ -z "$(rsync -rlpt --checksum --dry-run --itemize-changes --delete data/ restore/)" ] ||
	fail "rsync sees differences after the restore"

echo "smoke: PASS"
