#!/bin/sh
# Fake apt-get for the prefill tests: checks the environment, argv and the
# private tree APT_CONFIG names, as the runner prepares them. An install of
# the package "fail" exits 100 and names a list file on stderr, as apt-get
# does (its name carries the run token as _r_<token>_).
tree=$(dirname "$APT_CONFIG")
[ "$HOME" = "$tree" ] || { echo "HOME is not the tree" >&2; exit 3; }
[ "$LC_ALL" = C ] || { echo "LC_ALL is not C" >&2; exit 3; }
[ "$PATH" = /usr/sbin:/usr/bin:/sbin:/bin ] || { echo "unexpected PATH" >&2; exit 3; }
grep -qx 'APT::Architecture "amd64";' "$APT_CONFIG" || { echo "no architecture" >&2; exit 3; }
[ -f "$tree/state/status" ] && [ ! -s "$tree/state/status" ] || { echo "no empty status file" >&2; exit 3; }
[ -d "$tree/state/lists/partial" ] && [ -d "$tree/archives/partial" ] || { echo "no partial directories" >&2; exit 3; }
grep -q '^deb \[trusted=yes arch=amd64\] http://127\.0\.0\.1:[0-9]*/r/[0-9a-f]*/ubuntu/ noble main universe$' "$tree/etc/sources.list" ||
	{ echo "unexpected sources.list" >&2; exit 3; }
case "$*" in
"-q update") exit 0 ;;
"-q install --download-only -y fail")
	token=$(sed -n 's|.*/r/\([0-9a-f]*\)/.*|\1|p' "$tree/etc/sources.list" | sed -n 1p)
	echo "E: Could not open file $tree/state/lists/127.0.0.1:1_r_${token}_ubuntu_dists_noble_InRelease" >&2
	exit 100
	;;
"-q install --download-only -y "*) exit 0 ;;
esac
echo "unexpected argv: $*" >&2
exit 3
