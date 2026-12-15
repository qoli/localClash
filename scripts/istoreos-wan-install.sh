#!/usr/bin/env bash
# Streamed to the iMac by wan-install, only while both QEMU NICs are isolated.
set -euo pipefail
runtime="$1"
port="$2"

profile() {
	# Validate the complete supported profile. Never source it, pass key
	# material in argv or echo the parser's exception (which can include it).
	python3 - "$runtime/wireguard/client.conf" <<'PY'
import base64
import configparser
import ipaddress
import os
import shlex
import stat
import sys

def read_profile(path):
    with os.fdopen(os.open(path, os.O_RDONLY | os.O_NOFOLLOW)) as f:
        info = os.fstat(f.fileno())
        if not stat.S_ISREG(info.st_mode) or info.st_uid != os.getuid() or info.st_mode & 0o077:
            sys.exit("client.conf must be a private file owned by the iMac user")
        config = configparser.ConfigParser(interpolation=None, delimiters=("=",))
        config.read_file(f)
    interface, peer = config["Interface"], config["Peer"]
    if (config.defaults() or set(config.sections()) != {"Interface", "Peer"}
            or set(interface) != {"address", "dns", "privatekey"}
            or set(peer) != {"publickey", "endpoint", "allowedips", "persistentkeepalive"}):
        raise ValueError
    address = ipaddress.IPv4Interface(interface["address"])
    dns = ipaddress.IPv4Address(interface["dns"])
    endpoint, port = peer["endpoint"].split(":")
    endpoint = ipaddress.IPv4Address(endpoint)
    keepalive = int(peer["persistentkeepalive"])
    if (address.network.prefixlen != 32 or not address.ip.is_private or
            not dns.is_global or not endpoint.is_private or endpoint.is_loopback or
            endpoint.is_unspecified or peer["allowedips"] != "0.0.0.0/0" or
            not 1 <= int(port) <= 65535 or not 1 <= keepalive <= 65535):
        raise ValueError
    for key in [interface["privatekey"], peer["publickey"]]:
        raw = base64.b64decode(key, validate=True)
        if len(raw) != 32 or not any(raw):
            raise ValueError
    return dict(address=address, resolver=dns, endpoint=endpoint, port=int(port),
                keepalive=keepalive, private_key=interface["privatekey"], public_key=peer["publickey"])

try:
    values = read_profile(sys.argv[1])
except (OSError, ValueError, KeyError, configparser.Error):
    sys.exit("invalid or unsupported WireGuard client.conf on iMac")
for name, value in values.items():
    print(name + "=" + shlex.quote(str(value)))
PY
}

guest_setup() {
	profile || return 1
	cat <<'GUEST'
set -eu
umask 077
guard=/etc/nftables.d/15-istoreos-test-wan.nft
marker='# Managed by istoreos-test-env.sh wan-install'
fail() { echo "WAN install: $*" >&2; exit 1; }

# Only touch the shared router. Never replace an unowned WireGuard peer,
# pending LuCI edits, other WAN arrangements, or the management network.
[ "$(cat /sys/class/net/eth0/address)" = 02:16:3e:1a:b3:20 ] &&
[ "$(cat /sys/class/net/eth1/address)" = 02:16:3e:1a:b3:21 ] &&
[ "$(uci get network.lan.ipaddr)" = 192.168.101.1 ] &&
[ "$(uci get network.wan.device)" = eth0 ] &&
[ "$(uci get network.wan6.device)" = eth0 ] || fail 'unexpected router topology'
[ -z "$(uci changes network)" ] && [ -z "$(uci changes firewall)" ] || fail 'pending UCI changes'
bridge="$(uci -q show network | sed -n "s/^network\.\([^.=]*\)\.name='br-lan'$/\1/p")"
[ -n "$bridge" ] && [ "$(uci get "network.$bridge.type")" = bridge ] || fail 'missing LAN bridge'
ports="$(uci get "network.$bridge.ports")"
case "$ports" in
	eth1|'eth1 eth2') ;;
	*) fail 'unexpected LAN bridge members' ;;
esac
zone="$(uci -q show firewall | sed -n "s/^firewall\.\([^.=]*\)\.name='wan'$/\1/p")"
[ -n "$zone" ] && [ "$(uci get "firewall.$zone.masq")" = 1 ] || fail 'missing WAN masquerade zone'
[ ! -L "$guard" ] || fail 'unexpected guard link'
if [ -e "$guard" ]; then
	[ "$(head -n 1 "$guard")" = "$marker" ] || fail 'unmanaged firewall include'
else
	[ "$(uci get network.wan.proto)" = dhcp ] || fail 'unmanaged WAN configuration'
	for section in wg_istore_wan istore_wg_peer istore_wg_route; do
		if uci -q get "network.$section" >/dev/null; then fail 'unmanaged WireGuard configuration'; fi
	done
fi
[ -z "$(uci -q get network.wan.gateway || :)" ] && [ -z "$(uci -q get network.wan.dns || :)" ] ||
	fail 'unmanaged WAN gateway or DNS'
command -v wg >/dev/null && [ -x /lib/netifd/proto/wireguard.sh ] || fail 'missing WireGuard support'

backup="$(mktemp -d /tmp/istoreos-wan.XXXXXX)"
cp -p /etc/config/network /etc/config/firewall "$backup/"
if [ -f "$guard" ]; then cp -p "$guard" "$backup/guard"; fi
rollback() {
	uci -q revert network || :
	uci -q revert firewall || :
	cp -p "$backup/network" "$backup/firewall" /etc/config/
	if [ -f "$backup/guard" ]; then cp -p "$backup/guard" "$guard"; else rm -f "$guard"; fi
	fw4 reload >/dev/null 2>&1 || :
	ubus call network reload >/dev/null 2>&1 || :
	rm -rf "$backup"
	echo 'WAN provisioning failed. Restored guest configuration in isolation.' >&2
}
trap rollback EXIT
trap 'exit 1' HUP INT TERM
for section in wg_istore_wan istore_wg_peer istore_wg_route; do
	if uci -q get "network.$section" >/dev/null; then uci delete "network.$section"; fi
done
# The underlay has exactly one external /32 and no DHCP, RA or DNS.
# A separate mark identifies WireGuard's outer packets, including rekeys.
uci -q batch <<UCI
set network.wan.proto='static'
set network.wan.ipaddr='10.0.2.15'
set network.wan.netmask='255.255.255.0'
set network.wan.defaultroute='0'
set network.wan.peerdns='0'
set network.wan.ipv6='0'
set network.wan6.auto='0'
set network.istore_wg_route=route
set network.istore_wg_route.interface='wan'
set network.istore_wg_route.target='$endpoint/32'
set network.istore_wg_route.gateway='10.0.2.2'
set network.wg_istore_wan=interface
set network.wg_istore_wan.proto='wireguard'
set network.wg_istore_wan.private_key='$private_key'
set network.wg_istore_wan.nohostroute='1'
set network.wg_istore_wan.fwmark='0x7767'
add_list network.wg_istore_wan.addresses='$address'
add_list network.wg_istore_wan.dns='$resolver'
set network.istore_wg_peer=wireguard_wg_istore_wan
set network.istore_wg_peer.public_key='$public_key'
set network.istore_wg_peer.endpoint_host='$endpoint'
set network.istore_wg_peer.endpoint_port='$port'
set network.istore_wg_peer.persistent_keepalive='$keepalive'
set network.istore_wg_peer.route_allowed_ips='1'
add_list network.istore_wg_peer.allowed_ips='0.0.0.0/0'
UCI
case " $(uci get "firewall.$zone.network") " in
	*' wg_istore_wan '*) ;;
	*) uci add_list "firewall.$zone.network=wg_istore_wan" ;;
esac
# eth2 is the private Ethernet socket, attached only on normal boot.
if [ "$ports" = eth1 ]; then uci add_list "network.$bridge.ports=eth2"; fi
# Also guard forwarded traffic and misconfigured routes. Keep the native
# management/oracle LAN, excluding slirp's DNS alias and off-subnet traffic.
cat > "$guard" <<NFT
$marker
chain istoreos_wan_guard {
	type filter hook postrouting priority mangle; policy accept;
	oifname "eth0" ip daddr $endpoint udp dport $port meta mark 0x7767 counter accept
	oifname "eth0" counter drop
	oifname "br-lan" ip daddr 192.168.101.3 counter drop
	oifname "br-lan" ip daddr != 192.168.101.0/24 counter drop
}
NFT
uci commit network
chmod 600 /etc/config/network
uci commit firewall
fw4 check >/dev/null 2>&1 || fail 'fw4 check failed'
fw4 reload >/dev/null 2>&1 || fail 'fw4 reload failed'
ubus call network reload >/dev/null
for n in $(seq 1 20); do
	if [ "$(wg show wg_istore_wan peers 2>/dev/null)" = "$public_key" ] &&
		[ "$(wg show wg_istore_wan fwmark)" = 0x7767 ] &&
		ip -4 route get "$endpoint" | grep -q 'via 10.0.2.2 dev eth0 ' &&
		ip -4 route get "$resolver" | grep -q 'dev wg_istore_wan ' &&
		nft list chain inet fw4 istoreos_wan_guard | grep -q 'oifname "eth0" counter .* drop'; then
		sync
		trap - EXIT HUP INT TERM
		rm -rf "$backup"
		echo 'guest-wan-installed'
		exit 0
	fi
	sleep 1
done
fail 'WireGuard, endpoint route or firewall did not converge'
GUEST
}

guest_setup | ssh -T -i "$runtime/id_ed25519" -p "$port" \
	-o BatchMode=yes -o IdentitiesOnly=yes -o ConnectTimeout=8 \
	-o StrictHostKeyChecking=yes -o UpdateHostKeys=no -o UserKnownHostsFile="$runtime/known_hosts" \
	root@127.0.0.1 sh -s
