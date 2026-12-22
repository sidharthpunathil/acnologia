#!/usr/bin/env bash
# Checks that the cloud deploy path keeps secrets out of places other
# accounts on the server can read. Run from the repo root:
#
#   bash deploy/test/secrets_test.sh
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
fail=0
bad() { printf 'FAIL: %s\n' "$*" >&2; fail=1; }

# line_of FILE PATTERN prints the first line number matching PATTERN, or 0.
line_of() { grep -n -m1 -e "$2" "$1" | cut -d: -f1 || true; }

# The install log gets the installer's output, so it is made private before
# anything is written to it.
check_log_private() {
	local f="$1" what="$2" um lg ex
	um="$(line_of "$f" 'umask 077')"
	lg="$(line_of "$f" 'chmod 600 /var/log/acnologia-install.log')"
	ex="$(line_of "$f" 'exec >>/var/log/acnologia-install.log')"
	if [ -z "$um" ] || [ -z "$lg" ] || [ -z "$ex" ] || [ "$um" -ge "$ex" ] || [ "$lg" -ge "$ex" ]; then
		bad "$what: the install log is not made private before the redirect"
	fi
}
ud="$(mktemp)"
trap 'rm -f "$ud"' EXIT
"$root/deploy/lib/user-data.sh" --domain example.com >"$ud"
check_log_private "$ud" "user-data.sh"
check_log_private "$root/deploy/cloud-init.yaml" "cloud-init.yaml"

# The installer prints the access password only to a terminal, never into
# a log.
if ! awk '/\[ -t 1 \]/{t=1} /Access password: \$PASSWORD/{ if (!t) exit 1 }' "$root/deploy/install-server.sh"; then
	bad "install-server.sh prints the access password without checking for a terminal"
fi

# User data stays readable from the metadata service for the server's life,
# so the Anthropic key never goes in it.
if out="$("$root/deploy/lib/user-data.sh" --anthropic-key sk-test-123 2>/dev/null)"; then
	bad "user-data.sh accepts --anthropic-key"
fi
case "$out" in *sk-test-123*) bad "user-data.sh writes the Anthropic key into user data" ;; esac
if grep -q 'ANTHROPIC_API_KEY=' "$root/deploy/cloud-init.yaml"; then
	bad "cloud-init.yaml has an ANTHROPIC_API_KEY field"
fi
pub="$(mktemp)"
printf 'ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAItest test\n' >"$pub"
out="$(
	# shellcheck source=deploy/lib/provision.sh
	. "$root/deploy/lib/provision.sh"
	need() { :; }
	parse_common_args --anthropic-key sk-test-123 --ssh-key "$pub" --domain example.com
	write_user_data
)" || bad "provision.sh: write_user_data failed"
rm -f "$pub"
case "$out" in *sk-test-123*) bad "provision.sh puts the Anthropic key into user data" ;; esac

[ "$fail" = 0 ] && echo "ok"
exit "$fail"
