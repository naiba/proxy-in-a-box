#!/bin/sh
# CI and the runtime image must use the same verified browser release.
set -eu
prefix=${1:?installation prefix required}
version=v1.1.32
case "${2:-$(uname -m)}" in
    amd64|x86_64)
        arch=x86_64
        sha256=9f9327ad9214b6846e7a038a7411fbc9a3691388a8c177ae70e15677c19d556e ;;
    arm64|aarch64)
        arch=aarch64
        sha256=cb0a51db7e1e3e3b44fd6038781bc7aca2e4467489cbe962c4621fb71cc3a2b3 ;;
    *) echo 'Unsupported Moli architecture' >&2; exit 1 ;;
esac
archive_dir=$(mktemp -d)
trap 'rm -rf "$archive_dir"' EXIT
curl -fsSL --retry 3 --max-time 180 -o "$archive_dir/moli.tar.gz" \
    "https://github.com/lexmount/moli/releases/download/$version/moli-$arch-unknown-linux-gnu.tar.gz"
echo "$sha256  $archive_dir/moli.tar.gz" | sha256sum -c -
tar -xzf "$archive_dir/moli.tar.gz" --strip-components=1 -C "$archive_dir"
install -D -m 0755 "$archive_dir/moli" "$prefix/bin/moli"
mkdir -p "$prefix/share/doc/moli"
cp -R "$archive_dir"/LICENSE-* "$archive_dir/licenses" "$archive_dir/license-metadata.json" "$prefix/share/doc/moli/"
