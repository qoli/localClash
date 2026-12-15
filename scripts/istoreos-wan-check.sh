#!/usr/bin/env bash
# Read-only on the upstream router. Public probes originate inside the VM.
set -euo pipefail
root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
state="${LOCALCLASH_ISTOREOS_STATE_DIR:-$root/.runtime/istoreos-qemu}"
trust="${LOCALCLASH_ISTOREOS_KNOWN_HOSTS:-$state/known_hosts}"
opts=(-T -o BatchMode=yes -o StrictHostKeyChecking=yes -o UpdateHostKeys=no
	-o ConnectTimeout="${LOCALCLASH_SSH_CONNECT_TIMEOUT:-8}" -o LogLevel=ERROR)

die() { printf 'WireGuard WAN not verified: %s\n' "$*" >&2; exit 1; }

router_snapshot() {
	ssh "${opts[@]}" "${LOCALCLASH_ROUTER_SSH:-root@192.168.6.1}" sh -s -- wan-router <<'ROUTER'
set -eu
dev=wg_istore_wan
[ "$(uci -q get network.$dev.localclash_bypass)" = 1 ]
nft list set inet fw4 localclash_bypass_iif | grep -q "\"$dev\""
# The bypass must precede capture, not merely occur somewhere in the chain.
packets() {
	nft list chain inet fw4 "$1" | awk '
		$1 == "chain" { getline; if ($1 == "iifname" && $2 == "@localclash_bypass_iif" &&
			$3 == "counter" && $4 == "packets" && $8 == "return") { print $5; ok=1 } }
		END { exit !ok }'
}
tcp="$(packets localclash)"
mangle="$(packets localclash_mangle)"
dns="$(packets localclash_dns_redirect)"
peer="$(wg show "$dev" peers)"
[ "$(wg show "$dev" peers | wc -l)" -eq 1 ]
pair="$(printf '%s\n%s\n' "$(wg show "$dev" public-key)" "$peer" | sha256sum | cut -d' ' -f1)"
last="$(wg show "$dev" latest-handshakes | awk '{print $2}')"
bytes="$(wg show "$dev" transfer | awk '{print $2, $3}')"
echo "$pair $(($(date +%s) - last)) $bytes $tcp $mangle $dns"
ROUTER
}

guest_probe() {
	ssh "${opts[@]}" -o UserKnownHostsFile="$trust" -p "${LOCALCLASH_ISTOREOS_SSH_PORT:-12223}" \
		"${LOCALCLASH_ISTOREOS_SSH:-root@127.0.0.1}" sh -s -- wan-guest <<'GUEST'
set -eu
dev=wg_istore_wan
fail() { echo "guest WAN: $*" >&2; exit 1; }
[ -e /sys/class/net/br-lan/brif/eth1 ] && [ -e /sys/class/net/br-lan/brif/eth2 ] &&
	[ "$(cat /sys/class/net/eth2/address)" = 02:16:3e:1a:b3:22 ] || fail 'missing dedicated LAN port'
[ "$(wg show "$dev" peers | wc -l)" -eq 1 ] || fail 'missing WireGuard peer'
[ "$(wg show "$dev" fwmark)" = 0x7767 ] || fail 'unexpected WireGuard mark'
endpoint="$(uci -q get network.istore_wg_peer.endpoint_host)"
port="$(uci -q get network.istore_wg_peer.endpoint_port)"
[ "$(wg show "$dev" endpoints | awk '{print $2}')" = "$endpoint:$port" ] || fail 'wrong endpoint'
ip -4 route get "$endpoint" | grep -q 'via 10.0.2.2 dev eth0 ' || fail 'missing endpoint route'
[ "$(ip -4 route show default | awk '{print $2,$3}')" = "dev $dev" ] || fail 'wrong default route'
# LuCI and Mihomo can install policy routes to the guest's own TUN.
# Neither is an underlay. Reject ordinary v6 routing and any other default.
defaults="$(ip -6 route show table all default)"
if [ -n "$defaults" ]; then
	[ -f /sys/class/net/utun/tun_flags ] &&
		! printf '%s\n' "$defaults" | grep -Evq ' dev utun table (27747|2022) ' ||
		fail 'IPv6 default outside the takeover TUN'
fi
[ "$(cat /proc/sys/net/ipv6/conf/eth0/disable_ipv6)" = 1 ] &&
	[ -z "$(ip -6 route show default)" ] || fail 'IPv6 underlay enabled'
if ip -6 route get 2606:4700:4700::1111 >/dev/null 2>&1; then fail 'unmarked IPv6 egress'; fi
[ "$(uci -q get network.wan.proto)" = static ] && [ "$(uci -q get network.wan6.auto)" = 0 ] ||
	fail 'unprotected underlay'
rules="$(nft list chain inet fw4 istoreos_wan_guard)"
echo "$rules" | awk -v host="$endpoint" -v port="$port" '
	/type filter hook postrouting priority mangle; policy accept;/ { hook=1; next }
	hook && $1 != "}" {
		if ($1 != "oifname") bad=1
		n++
		if (n == 1 && $2 == "\"eth0\"" && $3 == "ip" && $4 == "daddr" && $5 == host &&
			$6 == "udp" && $7 == "dport" && $8 == port && $9 == "meta" && $10 == "mark" &&
			$11 == "0x00007767" && $NF == "accept") outer=1
		if (n == 2 && $2 == "\"eth0\"" && $3 == "counter" && $NF == "drop") drop=1
		if (n == 3 && $2 == "\"br-lan\"" && $5 == "192.168.101.3" && $NF == "drop") dns=1
		if (n == 4 && $2 == "\"br-lan\"" && $5 == "!=" && $6 == "192.168.101.0/24" && $NF == "drop") lan=1
	}
	END { exit !(outer && drop && dns && lan && !bad && n==4) }' || fail 'missing egress guard'
dns="$(uci -q get network.$dev.dns)"
[ "$(awk '$1=="nameserver"{print $2}' /tmp/resolv.conf.d/resolv.conf.auto)" = "$dns" ] ||
	fail 'unexpected automatic resolver'
for dst in "$dns" 223.5.5.5 9.9.9.9; do
	ip -4 route get "$dst" | grep -q "dev $dev " || fail 'public route outside WireGuard'
done
# Check actual DNS answers and an independently authenticated HTTPS response.
# Do not consult host DNS, HTTP proxy variables or the default curlrc.
nslookup -type=A one.one.one.one "$dns" | grep -Eq '^Address( [0-9]+)?:[[:space:]]+1\.(1\.1|0\.0)\.1$' ||
	fail 'DNS response'
answer="$(curl -q -4fsS --noproxy '*' --interface "$dev" --connect-timeout 5 --max-time 10 \
	'https://223.5.5.5/resolve?name=one.one.one.one&type=A')" || fail 'HTTPS request'
printf '%s' "$answer" | jsonfilter -e '@.Answer[*].data' | grep -Eq '^1\.(1\.1|0\.0)\.1$' ||
	fail 'HTTPS response'
last="$(wg show "$dev" latest-handshakes | awk '{print $2}')"
pair="$(printf '%s\n%s\n' "$(wg show "$dev" peers)" "$(wg show "$dev" public-key)" | sha256sum | cut -d' ' -f1)"
echo "$pair $(($(date +%s) - last))"
GUEST
}

before="$(router_snapshot)" || die 'upstream peer or LocalClash ingress bypass unavailable'
guest="$(guest_probe)" || die 'guest routing, guard or probe failed'
after="$(router_snapshot)" || die 'upstream bypass changed during probe'
# Compare the exact key pair without logging either public key. Reject stale
# handshakes, missing counters, ruleset reloads and zero-data tunnel sessions.
printf '%s\n' "$before" "$guest" "$after" | awk '
	NR==1 { if (NF!=7 || length($1)!=64) exit 1; pair=$1; for (i=3;i<=7;i++) base[i]=$i }
	NR==2 { if (NF!=2) exit 1; guest_age=$2 }
	NR==3 { if (NF!=7) exit 1; for (i=3;i<=7;i++) if ($i<=base[i]) exit 1 }
	{
		if (pair!=$1) exit 1
		for (i=2;i<=NF;i++) if ($i !~ /^[0-9]+$/) exit 1
		if (NR>1 && $2>210) exit 1
	}
	NR==3 { ok=1; age=$2; for (i=3;i<=7;i++) delta[i]=$i-base[i] }
	END {
		if (NR!=3 || !ok) exit 1
		printf "WireGuard WAN verified: handshake guest=%ss router=%ss; upstream rx=+%d tx=+%d; bypass tcp=+%d mangle=+%d dns=+%d; DNS+HTTPS verified\n", guest_age, age, delta[3], delta[4], delta[5], delta[6], delta[7]
	}' || die 'expected matching peers, fresh handshakes and increased upstream transfer and bypass counters'
