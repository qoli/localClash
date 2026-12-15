#!/usr/bin/env bash
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
remote_host="${LOCALCLASH_ISTOREOS_HOST:-imac-monterey}"
remote_root="${LOCALCLASH_ISTOREOS_REMOTE_ROOT:-/Users/imac/localClash-test}"
state_dir="${LOCALCLASH_ISTOREOS_STATE_DIR:-${repo_root}/.runtime/istoreos-qemu}"
control_path="${state_dir}/imac-ssh.sock"
evidence_root="${remote_root}/.runtime/istoreos-acceptance"
luci_port="${LOCALCLASH_ISTOREOS_LUCI_PORT:-18089}"
ssh_port="${LOCALCLASH_ISTOREOS_SSH_PORT:-12223}"
mcp_port="${LOCALCLASH_ISTOREOS_MCP_PORT:-18766}"
controller_port="${LOCALCLASH_ISTOREOS_CONTROLLER_PORT:-19091}"
vnc_display="${LOCALCLASH_ISTOREOS_VNC_DISPLAY:-2}"
ssh_opts=(-o BatchMode=yes -o ConnectTimeout=10 -o LogLevel=ERROR)

usage() {
	cat <<EOF
usage: scripts/istoreos-test-env.sh <command> [arguments]

The single persistent iStoreOS VM runs on ${remote_host}.
  prepare | start | wait | status | console | stop | reset
  bootstrap                      Boot isolated for management and WAN setup
  wan-install                    Restore WireGuard in the isolated guest
  wan-check                      Require live WireGuard and upstream bypass
  tunnel                         Connect local management ports through SSH
  disconnect                     Close this environment's SSH tunnel
  host-exec <command> [args...]   Execute a native command on the iMac host
  evidence <run-id> <file>        Write stdin directly to iMac evidence storage
  evidence-append <run-id> <file> Append stdin to an evidence file
  evidence-cat <run-id> <file>    Read an evidence file
  evidence-path [run-id]          Print the remote evidence location

VM storage:       ${remote_root}/.runtime/istoreos-qemu
Evidence storage: ${evidence_root}
Local ports: LuCI ${luci_port}, SSH ${ssh_port}, MCP ${mcp_port}, controller ${controller_port}, VNC $((5900 + vnc_display))
EOF
}

die() { printf 'error: %s\n' "$*" >&2; exit 1; }

remote_run() {
	local command='' arg quoted
	for arg in "$@"; do
		printf -v quoted '%q' "$arg"
		command+="${quoted} "
	done
	ssh "${ssh_opts[@]}" "$remote_host" "$command"
}

host_run() {
	local -a env_args=(env)
	local name
	for name in LOCALCLASH_ISTOREOS_FIRMWARE_NAME LOCALCLASH_ISTOREOS_FIRMWARE_SHA256 \
		LOCALCLASH_ISTOREOS_FIRMWARE_URL LOCALCLASH_ISTOREOS_LUCI_PORT \
		LOCALCLASH_ISTOREOS_SSH_PORT LOCALCLASH_ISTOREOS_MCP_PORT \
		LOCALCLASH_ISTOREOS_CONTROLLER_PORT LOCALCLASH_ISTOREOS_VNC_DISPLAY \
		LOCALCLASH_ISTOREOS_DNS_PORT \
		LOCALCLASH_ISTOREOS_ACCELERATOR LOCALCLASH_ISTOREOS_CPU; do
		if [ -n "${!name:-}" ]; then env_args+=("${name}=${!name}"); fi
	done
	remote_run "${env_args[@]}" "${remote_root}/scripts/istoreos-qemu-host.sh" "$@"
}

tunnel_running() {
	[ -S "$control_path" ] && ssh "${ssh_opts[@]}" -S "$control_path" -O check "$remote_host" >/dev/null 2>&1
}

tunnel_start() {
	if tunnel_running; then return 0; fi
	mkdir -p "$state_dir"
	ssh "${ssh_opts[@]}" -M -S "$control_path" -fNT \
		-o ExitOnForwardFailure=yes -o ServerAliveInterval=30 -o ServerAliveCountMax=3 \
		-L "127.0.0.1:${luci_port}:127.0.0.1:${luci_port}" \
		-L "127.0.0.1:${ssh_port}:127.0.0.1:${ssh_port}" \
		-L "127.0.0.1:${mcp_port}:127.0.0.1:${mcp_port}" \
		-L "127.0.0.1:${controller_port}:127.0.0.1:${controller_port}" \
		-L "127.0.0.1:$((5900 + vnc_display)):127.0.0.1:$((5900 + vnc_display))" \
		"$remote_host"
	printf 'Management tunnel connected: %s\n' "$remote_host"
}

tunnel_stop() {
	if tunnel_running; then
		ssh "${ssh_opts[@]}" -S "$control_path" -O exit "$remote_host"
	fi
}

evidence_file() {
	local run_id="$1" file="$2"
	case "$run_id" in ''|.|..|*[!a-zA-Z0-9._-]*) die 'run-id must be a single directory name' ;; esac
	case "$file" in ''|/*|*[!a-zA-Z0-9._/-]*) die 'file must be a relative evidence path' ;; esac
	case "/${file}/" in */../*|*/./*) die 'file must stay within the run directory' ;; esac
	printf '%s/%s/%s' "$evidence_root" "$run_id" "$file"
}

command="${1:-}"
[ "$#" -eq 0 ] || shift
case "$command" in
	prepare|console) host_run "$command" "$@" ;;
	# A pre-WireGuard remote launcher must reject this command, not boot
	# an unprotected disk with its legacy "start" implementation.
	start) host_run start-wg "$@"; tunnel_start ;;
	bootstrap) host_run bootstrap; tunnel_start ;;
	wait) host_run wait; tunnel_start; bash "${repo_root}/scripts/istoreos-wan-check.sh" ;;
	wan-check) bash "${repo_root}/scripts/istoreos-wan-check.sh" ;;
	wan-install)
		host_run wait
		host_run wan-install < "${repo_root}/scripts/istoreos-wan-install.sh"
		;;
	status)
		host_run status
		printf 'host: %s\nevidence: %s\n' "$remote_host" "$evidence_root"
		if tunnel_running; then printf 'management tunnel: connected\n'; else printf 'management tunnel: disconnected (run tunnel)\n'; fi
		;;
	stop) host_run stop; tunnel_stop ;;
	reset) host_run reset; rm -f "${state_dir}/known_hosts"; tunnel_stop ;;
	tunnel) tunnel_start ;;
	disconnect) tunnel_stop ;;
	host-exec)
		[ "$#" -gt 0 ] || die 'host-exec needs a command'
		remote_run bash -c 'cd "$1"; shift; exec "$@"' bash "$remote_root" "$@"
		;;
	evidence|evidence-append|evidence-cat)
		[ "$#" -eq 2 ] || die "$command needs a run-id and relative file"
		path="$(evidence_file "$1" "$2")"
		if [ "$command" = evidence-cat ]; then
			remote_run cat -- "$path"
		else
			remote_run bash -c 'set -eu; umask 077; mkdir -p -- "$(dirname "$1")"; if [ "$2" = evidence-append ]; then cat >> "$1"; else cat > "$1"; fi' bash "$path" "$command"
		fi
		;;
	evidence-path)
		if [ "$#" -gt 0 ]; then
			path="$(evidence_file "$1" .location)"
			printf '%s:%s\n' "$remote_host" "${path%/.location}"
		else printf '%s:%s\n' "$remote_host" "$evidence_root"; fi
		;;
	-h|--help|help|'') usage ;;
	*) usage >&2; exit 2 ;;
esac
