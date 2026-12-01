#!/bin/bash
# Pins silkd as sandbox's guest images carry it (the silkd carrier image); sourced by the cut scripts, or run as
# `silkd.sh fetch DIR` to pack the carrier's /silkd and /silkd-static into DIR (image/desk/vendor for a cut).
SILKD_VERSION=0.1.39
SILKD_IMAGE=ghcr.io/cocoonstack/sandbox/silkd:0.1.39-10cd885@sha256:659a4d8ab63f405f8b79be86def1a81c375e1a2fd202ba132d82ca387330aeb0
SILKD_SHA256=92b117a95e8cd39f4b49f668999e784ce3fa08c6949eef21fe38ad762419765b
SILKD_STATIC_SHA256=288a1435096074ca8c1c71cf8672065314aa52c1522743d05bb4b4acf332b426
SILKD_TARBALL="silkd-${SILKD_VERSION}-linux-x64.tar.gz"

# unpack_silkd DIR NAME OUT: writes NAME (silkd or silkd-static) of DIR's silkd tarball to OUT and checks it against its pin.
unpack_silkd() {
	local want=$SILKD_SHA256
	[ "$2" = silkd ] || want=$SILKD_STATIC_SHA256
	tar -xzf "$1/$SILKD_TARBALL" -O "$2" > "$3" || return
	echo "$want  $3" | sha256sum -c --quiet - || return
	chmod 0755 "$3"
}

if [ "${1:-}" = fetch ]; then
	set -euo pipefail
	work=$(mktemp -d)
	cid=$(docker create --platform linux/amd64 "$SILKD_IMAGE" /silkd)
	trap 'docker rm "$cid" >/dev/null; rm -rf "$work"' EXIT
	docker cp "$cid:/silkd" "$work/silkd"
	docker cp "$cid:/silkd-static" "$work/silkd-static"
	echo "$SILKD_SHA256  $work/silkd" | sha256sum -c --quiet -
	echo "$SILKD_STATIC_SHA256  $work/silkd-static" | sha256sum -c --quiet -
	tar -czf "$2/$SILKD_TARBALL" -C "$work" silkd silkd-static
fi
