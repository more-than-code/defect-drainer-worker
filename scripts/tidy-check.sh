#!/bin/sh
# Fails if the tracked tree holds personal paths, private hosts or names that
# must not be published (docs/worker-repo-split.md criterion 7 in the control
# plane). Run from the repo root: sh scripts/tidy-check.sh
set -eu

pattern='/Users/|tutored|ttd-|10\.0\.|192\.168\.|supabase|\bpi[0-9]+\b|binartist'

# Every tracked file except this script, which has to spell the pattern out.
# git grep reads a symlink's own text, so a link whose target is missing (the
# .claude/skills link in a fresh clone) is no error. Exit 0 is a match, 1 is
# none, and anything else is an error, which fails too.
status=0
git grep -I -n -i -E -e "$pattern" -- . ':!:scripts/tidy-check.sh' || status=$?
case $status in
0)
	echo "tidy-check: the matches above must not be published" >&2
	exit 1
	;;
1) echo "tidy-check: clean" ;;
*)
	echo "tidy-check: git grep failed (exit $status)" >&2
	exit 1
	;;
esac
