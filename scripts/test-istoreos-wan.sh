#!/usr/bin/env bash
# Offline provisioning contract. No VM, real keys, SSH or network access.
set -euo pipefail
src="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
tmp="$(mktemp -d "${TMPDIR:-/tmp}/istoreos-wan.XXXXXX")"
trap 'rm -rf "$tmp"' EXIT
umask 077
vm="$tmp/.runtime/istoreos-qemu"
profile="$vm/wireguard/client.conf"
host="$tmp/scripts/istoreos-qemu-host.sh"
install="$src/istoreos-wan-install.sh"
mkdir -p "$tmp/scripts" "$tmp/bin" "$vm/wireguard"
cp "$src/istoreos-qemu-host.sh" "$host"
touch "$vm/istoreos-test.qcow2"
export PATH="$tmp/bin:$PATH" MOCK_VM="$vm" MOCK_PID="$$"

cat > "$tmp/bin/qemu-system-x86_64" <<'EOF'
#!/usr/bin/env bash
printf '%s\n' "$*" > "$MOCK_VM/argv"
printf '%s\n' "$MOCK_PID" > "$MOCK_VM/qemu.pid"
EOF
cat > "$tmp/bin/ps" <<'EOF'
#!/usr/bin/env bash
cat "$MOCK_VM/argv"
EOF
cat > "$tmp/bin/stat" <<'EOF'
#!/usr/bin/env bash
# Emulate Darwin's stat -f on non-Mac CI hosts.
python3 -c 'import os,sys; s=os.stat(sys.argv[1]); print(s.st_dev,s.st_ino)' "$3"
EOF
cat > "$tmp/bin/ssh" <<'EOF'
#!/usr/bin/env bash
set -eu
[[ "$*" == *'StrictHostKeyChecking=yes'*'UserKnownHostsFile='*'root@127.0.0.1 sh -s' ]]
[[ "$*" != *'AQEBAQEBAQ'* ]]
payload="$(cat)"
[[ "$payload" == *'private_key=AQEBAQEBAQ'*'set network.wan.defaultroute='*'istoreos_wan_guard'* ]]
[ "${MOCK_GUEST_FAILURE:-0}" = 0 ] || exit 17
echo 'guest-wan-installed'
EOF
chmod +x "$tmp/bin/"*
python3 - "$profile" <<'PY'
import base64, sys
with open(sys.argv[1], "w") as f:
    f.write("""[Interface]
Address = 10.66.67.2/32
DNS = 1.1.1.1
PrivateKey = %s
[Peer]
PublicKey = %s
Endpoint = 192.168.6.1:51821
AllowedIPs = 0.0.0.0/0
PersistentKeepalive = 25
""" % tuple(base64.b64encode(bytes([n])*32).decode() for n in [1,2]))
PY

reject() {
	if "$host" "$@" >> "$tmp/output" 2>&1; then
		printf 'unexpected success: %s\n' "$*" >&2
		exit 1
	fi
}
reject start
[ ! -e "$vm/argv" ]
reject wan-install < "$install"
"$host" bootstrap >> "$tmp/output"
grep -q 'id=wan,restrict=on,ipv6=off' "$vm/argv"
grep -q 'id=lan,restrict=on,ipv6=off' "$vm/argv"
! grep -q 'lan-client.sock' "$vm/argv" || exit 1
reject wan-install </dev/null
chmod 644 "$profile"
reject wan-install < "$install"
chmod 600 "$profile"
cp "$profile" "$tmp/good"
printf '\nPostUp = touch %s/unexpected\n' "$tmp" >> "$profile"
reject wan-install < "$install"
[ ! -e "$tmp/unexpected" ]
cp "$tmp/good" "$profile"
MOCK_GUEST_FAILURE=1 reject wan-install < "$install"
[ ! -e "$vm/wireguard/provisioned" ]
"$host" wan-install < "$install" >> "$tmp/output" 2>&1
[ -s "$vm/wireguard/provisioned" ]
reject start
rm "$vm/qemu.pid"
"$host" start-wg >> "$tmp/output"
grep -q 'id=wan,restrict=off,ipv6=off' "$vm/argv"
grep -q 'id=lan,restrict=on,ipv6=off' "$vm/argv"
grep -q 'lan-client.sock' "$vm/argv"
grep -q 'virtio-net-pci,netdev=lan-peer,mac=02:16:3e:1a:b3:22' "$vm/argv"
if grep -q 'hubport' "$vm/argv"; then echo 'slirp must not share unicast traffic' >&2; exit 1; fi
reject bootstrap
reject wan-install < "$install"
rm "$vm/qemu.pid"
printf '\n' >> "$profile"
reject start
cp "$tmp/good" "$profile"
mv "$vm/istoreos-test.qcow2" "$tmp/old"
touch "$vm/istoreos-test.qcow2"
reject start
if grep -q 'AQEBAQEBAQ' "$tmp/output" "$vm/argv" "$vm/wireguard/provisioned"; then
	echo 'private key leaked into logs, QEMU arguments or provisioning stamp' >&2
	exit 1
fi
printf 'iStoreOS WAN provisioning contract tests passed\n'
