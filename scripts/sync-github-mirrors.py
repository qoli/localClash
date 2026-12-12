"""Sync the standalone LuCI bootstrap defaults from Core's embedded mirror catalog."""
import argparse
from pathlib import Path
import re

root = Path(__file__).resolve().parents[1]
parser = argparse.ArgumentParser(description=__doc__)
parser.add_argument("--luci", type=Path, default=root.parent / "localclash-luci")
parser.add_argument("--check", action="store_true")
args = parser.parse_args()
helper = args.luci / "openwrt/luci-app-localclash/root/usr/libexec/rpcd/localclash"
original = text = helper.read_text()
upstreams = dict(api="api.github.com", release="github.com", raw="raw.githubusercontent.com")
for line in (root / "internal/updatehttp/mirrors.conf").read_text().splitlines():
    kind, *hosts = line.split()
    key = "GITHUB_" + kind.upper() + "_MIRRORS"
    urls = ["https://" + host + ("" if host.endswith(".jsdelivr.net/gh") else "/https://" + upstreams[kind])
            for host in hosts]
    definition = key + '="${LOCALCLASH_' + key + ':-' + " ".join(urls) + '}"'
    text, count = re.subn("^" + key + "=.*$", definition, text, flags=re.MULTILINE)
    if count != 1:
        raise SystemExit(f"expected exactly one {key} in {helper}")
if original != text:
    if args.check:
        raise SystemExit("LuCI mirror catalog differs from Core. Run scripts/sync-github-mirrors.py")
    helper.write_text(text)
