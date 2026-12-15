#!/usr/bin/env bash
# Cross the SSH boundary with source only. All build products stay on the iMac.
set -euo pipefail
src="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
runner="$src/../istoreos-test-env.sh"
[ "$#" -eq 1 ] || { echo "usage: $0 <run-id>" >&2; exit 2; }
run="$("$runner" evidence-path "$1")"
out="${run#*:}/lan-client"
(cd "$src" && COPYFILE_DISABLE=1 tar -cf - go.mod go.sum ./*.go) |
	"$runner" host-exec bash -c '
		set -euo pipefail
		umask 077
		export LC_ALL=C GOWORK=off
		mkdir -p "$(dirname "$1")"
		mkdir "$1"
		cd "$1"
		tar -xf -
		mkdir -p build/tmp
		export GOCACHE="$1/build/cache" GOTMPDIR="$1/build/tmp"
		trap "rm -rf ./build" EXIT
		{
			"$2" version
			"$2" test -mod=readonly ./...
			"$2" build -mod=readonly -trimpath -o probe .
			shasum -a 256 probe go.mod go.sum *.go
		} 2>&1 | tee build.log
	' bash "$out" "${LOCALCLASH_ISTOREOS_GO:-go}"
printf 'Native LAN client on iMac: %s/probe\n' "$out"
