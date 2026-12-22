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

[ "$fail" = 0 ] && echo "ok"
exit "$fail"
