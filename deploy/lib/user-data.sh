#!/usr/bin/env bash
# Prints cloud-init user data that installs Acnologia on first boot. Shared
# by hetzner.sh and digitalocean.sh; usable on its own for any other cloud:
#
#   deploy/lib/user-data.sh --domain key.example.com > user-data.yaml
#
# Same options as the installer's --domain and --email; any other option is
# passed through to install-server.sh as is. Not --anthropic-key: user data
# stays readable from the cloud's metadata service for the server's whole
# life, so the key is set over SSH once the server is up.
set -euo pipefail

INSTALLER_URL="${ACN_INSTALLER_URL:-https://raw.githubusercontent.com/sidharthpunathil/acnologia/main/deploy/install-server.sh}"

args=()
while [ $# -gt 0 ]; do
	case "$1" in
	--anthropic-key | --anthropic-key=*)
		echo "error: user data stays readable from the cloud's metadata service, so it never carries the Anthropic key." >&2
		echo "Set it once the server is up: ssh in, then run" >&2
		echo "  read -rs ANTHROPIC_API_KEY && export ANTHROPIC_API_KEY && sudo -E bash /root/acnologia-install.sh" >&2
		echo "(hetzner.sh and digitalocean.sh do this for you when given --anthropic-key)." >&2
		exit 2
		;;
	--domain | --email | --image | --ref | --port | --dir)
		args+=("$1" "${2:?$1 needs a value}")
		shift 2
		;;
	*)
		args+=("$1")
		shift
		;;
	esac
done

# Each argument single quoted for the shell cloud-init runs.
quoted=""
for a in ${args[@]+"${args[@]}"}; do
	quoted="$quoted '$(printf '%s' "$a" | sed "s/'/'\\\\''/g")'"
done

cat <<EOF
#cloud-config
# Installs Acnologia on first boot. Progress: tail -f /var/log/acnologia-install.log
runcmd:
  - |
    set -e
    umask 077
    touch /var/log/acnologia-install.log
    chmod 600 /var/log/acnologia-install.log
    exec >>/var/log/acnologia-install.log 2>&1
    curl -fsSL $INSTALLER_URL -o /root/acnologia-install.sh
    bash /root/acnologia-install.sh$quoted
EOF
