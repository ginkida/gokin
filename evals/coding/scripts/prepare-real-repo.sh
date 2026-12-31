#!/usr/bin/env sh
set -eu

if [ "$#" -ne 1 ]; then
  echo "usage: $0 FIXTURES_DIRECTORY" >&2
  exit 64
fi

repo=$(git -C "$(dirname "$0")" rev-parse --show-toplevel)
base=0ae0c6d696749062cf58f334ee24870f3efacd2f
regression=e0396eeba9d7ed07164e2c4b79addbef13180895
root=$1
case "$root" in
  /*) ;;
  *) root="$(pwd)/$root" ;;
esac
mkdir -p "$root"
target="$root/gokin-0ae0c6d"
lock="$root/.gokin-0ae0c6d.lock"
if ! mkdir "$lock"; then
  echo "could not reserve fixture destination: $target" >&2
  exit 1
fi
stage=
cleanup() {
  if [ -n "$stage" ]; then
    rm -rf "$stage"
  fi
  rmdir "$lock"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

if [ -e "$target" ] || [ -L "$target" ]; then
  echo "fixture already exists: $target" >&2
  exit 1
fi

stage=$(mktemp -d "$root/.gokin-fixture.XXXXXX")
mkdir "$stage/tree"
git -C "$repo" archive --format=tar --output="$stage/base.tar" "$base"
tar -xf "$stage/base.tar" -C "$stage/tree"
test_file=internal/app/headless_denial_completion_test.go
git -C "$repo" show "$regression:$test_file" > "$stage/tree/$test_file"
mv "$stage/tree" "$target"
printf '%s\n' "$target"
