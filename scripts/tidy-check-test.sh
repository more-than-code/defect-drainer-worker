#!/bin/sh
# Checks that tidy-check.sh fails on a match even when the tree also holds a
# symlink whose target is missing, as the .claude/skills link is in a fresh
# clone. Run from the repo root: sh scripts/tidy-check-test.sh
set -eu

root=$(pwd)
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
cd "$tmp"
git init -q .
mkdir scripts
cp "$root/scripts/tidy-check.sh" scripts/
ln -s missing-target dangling
# Built in two parts so this file does not match the pattern itself.
printf 'path: /Use%s/someone\n' rs > leak.txt
git add -A

if sh scripts/tidy-check.sh >/dev/null 2>&1; then
	echo "tidy-check-test: tidy-check passed a tree with a leak" >&2
	exit 1
fi
git rm -q --cached leak.txt
rm leak.txt
if ! sh scripts/tidy-check.sh >/dev/null 2>&1; then
	echo "tidy-check-test: tidy-check failed a clean tree" >&2
	exit 1
fi
echo "tidy-check-test: ok"
