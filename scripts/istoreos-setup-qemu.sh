#!/usr/bin/env bash
set -euo pipefail

# Run on the iMac host after installing the signed UTM 5.0.9 distribution.
repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
app="${LOCALCLASH_ISTOREOS_UTM_APP:-${HOME}/Applications/UTM.app}"
launcher="${repo_root}/tools/QEMULauncher"
frameworks="${app}/Contents/Frameworks"
source_launcher="${app}/Contents/XPCServices/QEMUHelper.xpc/Contents/MacOS/QEMULauncher.app/Contents/MacOS/QEMULauncher"
version="$(/usr/bin/plutil -extract CFBundleShortVersionString raw -o - "${app}/Contents/Info.plist")"
build="$(/usr/bin/plutil -extract CFBundleVersion raw -o - "${app}/Contents/Info.plist")"
[ "$version" = 5.0.9 ] && [ "$build" = 132 ] || {
	printf 'expected UTM 5.0.9 build 132 (v5.0.9-2), found %s build %s\n' "$version" "$build" >&2
	exit 1
}
/usr/bin/codesign --verify --deep --strict "$app"
mkdir -p "${repo_root}/tools/bin" "${repo_root}/.runtime"
cp "$source_launcher" "$launcher"
cat > "${repo_root}/tools/qemu-cli.entitlements" <<'EOF'
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
<key>com.apple.security.hypervisor</key><true/>
<key>com.apple.security.cs.allow-jit</key><true/>
</dict></plist>
EOF
# The original launcher inherits its XPC parent's sandbox. This private CLI
# copy runs independently; leave the signed application itself intact.
/usr/bin/codesign --force --sign - --entitlements "${repo_root}/tools/qemu-cli.entitlements" "$launcher"
for tool in qemu-system-x86_64 qemu-img; do
	if [ "$tool" = qemu-img ]; then framework=qemu-img; else framework=qemu-x86_64-softmmu; fi
	{
		printf '#!/usr/bin/env bash\nset -euo pipefail\n'
		printf 'export DYLD_FRAMEWORK_PATH=%q\n' "$frameworks"
		printf 'exec -a %q %q %q' "$tool" "$launcher" "${frameworks}/${framework}.framework/Versions/A/${framework}"
		if [ "$tool" != qemu-img ]; then printf ' -L %q' "${app}/Contents/Resources/qemu"; fi
		printf ' "$@"\n'
	} > "${repo_root}/tools/bin/${tool}"
	chmod 755 "${repo_root}/tools/bin/${tool}"
done
if [ ! -f "${repo_root}/.runtime/istoreos-qemu.env" ]; then
	{
		printf 'LOCALCLASH_ISTOREOS_QEMU_SYSTEM=%q\n' "${repo_root}/tools/bin/qemu-system-x86_64"
		printf 'LOCALCLASH_ISTOREOS_QEMU_IMG=%q\n' "${repo_root}/tools/bin/qemu-img"
		printf ': "${LOCALCLASH_ISTOREOS_ACCELERATOR:=hvf}"\n'
		printf ': "${LOCALCLASH_ISTOREOS_CPU:=Haswell,+invtsc,-hypervisor}"\n'
	} > "${repo_root}/.runtime/istoreos-qemu.env"
	chmod 600 "${repo_root}/.runtime/istoreos-qemu.env"
fi
"${repo_root}/tools/bin/qemu-system-x86_64" --version
"${repo_root}/tools/bin/qemu-system-x86_64" -accel help
"${repo_root}/tools/bin/qemu-img" --version
