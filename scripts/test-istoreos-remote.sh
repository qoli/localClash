#!/usr/bin/env bash
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
tmp_dir="$(mktemp -d "${TMPDIR:-/tmp}/localclash-remote-test.XXXXXX")"
trap 'rm -rf "$tmp_dir"' EXIT
mkdir -p "$tmp_dir/bin" "$tmp_dir/remote root/scripts"
export LOCALCLASH_ISTOREOS_HOST=imac-test
export LOCALCLASH_ISTOREOS_REMOTE_ROOT="$tmp_dir/remote root"
export LOCALCLASH_ISTOREOS_STATE_DIR="$tmp_dir/state"
export MOCK_SSH_TRACE="$tmp_dir/ssh.trace"
export MOCK_LOCAL_QEMU="$tmp_dir/local-qemu-started"

cat > "$tmp_dir/bin/ssh" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
printf '%s\n' "$*" >> "$MOCK_SSH_TRACE"
[ "${MOCK_FAIL_SSH:-0}" = 0 ] || exit 42
for arg in "$@"; do
	if [ "$arg" = -fNT ]; then
		[ "${MOCK_FAIL_TUNNEL:-0}" = 0 ] || exit 43
		exit 0
	fi
done
case "$*" in *'sh -s -- wan-router') cat >/dev/null; exit 44 ;; esac
bash -c "${!#}"
EOF
cat > "$tmp_dir/bin/qemu-system-x86_64" <<'EOF'
#!/usr/bin/env bash
touch "$MOCK_LOCAL_QEMU"
exit 99
EOF
cat > "$tmp_dir/remote root/scripts/istoreos-qemu-host.sh" <<'EOF'
#!/usr/bin/env bash
printf 'remote-host:%s\n' "$*"
EOF
chmod +x "$tmp_dir/bin/ssh" "$tmp_dir/bin/qemu-system-x86_64" "$tmp_dir/remote root/scripts/istoreos-qemu-host.sh"
export PATH="$tmp_dir/bin:$PATH"
runner="$repo_root/scripts/istoreos-test-env.sh"

"$runner" start > "$tmp_dir/start.out"
grep -Fxq 'remote-host:start-wg' "$tmp_dir/start.out"
grep -Fq '127.0.0.1:18089:127.0.0.1:18089' "$MOCK_SSH_TRACE"
grep -Fq '127.0.0.1:12223:127.0.0.1:12223' "$MOCK_SSH_TRACE"
grep -Fq 'ExitOnForwardFailure=yes' "$MOCK_SSH_TRACE"

"$runner" bootstrap > "$tmp_dir/bootstrap.out"
grep -Fxq 'remote-host:bootstrap' "$tmp_dir/bootstrap.out"
if grep -q 'remote-host:wait' "$tmp_dir/bootstrap.out"; then
	printf 'bootstrap must allow console setup before LuCI is reachable\n' >&2; exit 1
fi
"$runner" wan-install > "$tmp_dir/install.out"
grep -Fxq 'remote-host:wait' "$tmp_dir/install.out"
grep -Fxq 'remote-host:wan-install' "$tmp_dir/install.out"
for command in wait wan-check; do
	if "$runner" "$command" > "$tmp_dir/not-ready.out" 2>&1; then
		printf 'missing upstream WAN unexpectedly passed %s\n' "$command" >&2; exit 1
	fi
	grep -Fq 'WireGuard WAN not verified' "$tmp_dir/not-ready.out"
done

if MOCK_FAIL_SSH=1 "$runner" start > "$tmp_dir/ssh-fail.out" 2>&1; then
	printf 'unreachable remote host unexpectedly succeeded\n' >&2; exit 1
else
	[ "$?" -eq 42 ]
fi
[ ! -e "$MOCK_LOCAL_QEMU" ]

if MOCK_FAIL_TUNNEL=1 "$runner" start > "$tmp_dir/tunnel-fail.out" 2>&1; then
	printf 'failed management forwarding unexpectedly succeeded\n' >&2; exit 1
else
	[ "$?" -eq 43 ]
fi
[ ! -e "$MOCK_LOCAL_QEMU" ]

printf 'first\000payload\n' > "$tmp_dir/payload"
"$runner" evidence run-1 nested/oracle.bin < "$tmp_dir/payload"
"$runner" evidence-cat run-1 nested/oracle.bin > "$tmp_dir/readback"
cmp "$tmp_dir/payload" "$tmp_dir/readback"
printf 'second\n' | "$runner" evidence-append run-1 nested/oracle.bin
printf 'second\n' >> "$tmp_dir/payload"
cmp "$tmp_dir/payload" "$tmp_dir/remote root/.runtime/istoreos-acceptance/run-1/nested/oracle.bin"
if printf 'bad' | "$runner" evidence run-1 ../outside > "$tmp_dir/traversal.out" 2>&1; then
	printf 'evidence path escaped its run directory\n' >&2; exit 1
fi
if printf 'bad' | "$runner" evidence ../run-1 oracle.log > "$tmp_dir/run-traversal.out" 2>&1; then
	printf 'run-id escaped the evidence root\n' >&2; exit 1
fi

literal='literal $(touch should-not-exist) `not-a-command` with spaces'
output="$("$runner" host-exec printf '%s' "$literal")"
[ "$output" = "$literal" ]
[ ! -e "$tmp_dir/remote root/should-not-exist" ]
printf 'iStoreOS remote control contract tests passed\n'
