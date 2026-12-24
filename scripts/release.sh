#!/usr/bin/env bash
# Builds the files for one release into dist/: a program for each system, the
# schema as SQL files, checksums and the Homebrew formula. It uploads nothing.
#
#   scripts/release.sh 0.1.0
set -euo pipefail
cd "$(dirname "$0")/.."

version="${1:-}"
if ! [[ "$version" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
  echo "usage: scripts/release.sh MAJOR.MINOR.PATCH" >&2
  exit 2
fi
if [ -n "$(git status --porcelain)" ]; then
  echo "commit or set aside your changes first: a release is built from a commit" >&2
  exit 1
fi

package=./cmd/pgengram
targets="darwin/arm64 darwin/amd64 linux/arm64 linux/amd64"
rm -rf dist
mkdir -p dist/work

# The licences of the libraries compiled into the program require their
# notices to travel with it.
notices=dist/work/THIRD_PARTY_NOTICES
echo "pgengram includes the Go standard library and the libraries below." > "$notices"
{
  printf '\n==== Go standard library ====\n\n'
  cat "$(go env GOROOT)/LICENSE"
} >> "$notices"
for target in $targets; do
  GOOS="${target%/*}" GOARCH="${target#*/}" CGO_ENABLED=0 \
    go list -deps -f '{{with .Module}}{{if not .Main}}{{.Path}}|{{.Version}}|{{.Dir}}{{end}}{{end}}' "$package"
done | sort -u | while IFS='|' read -r module_path module_version module_directory; do
  licence_count=0
  for licence_file in "$module_directory"/LICENSE* "$module_directory"/LICENCE* "$module_directory"/COPYING* "$module_directory"/NOTICE*; do
    [ -f "$licence_file" ] || continue
    licence_count=$((licence_count + 1))
    printf '\n==== %s %s (%s) ====\n\n' "$module_path" "$module_version" "$(basename "$licence_file")"
    cat "$licence_file"
  done
  if [ "$licence_count" -eq 0 ]; then
    echo "no licence file found for $module_path" >&2
    exit 1
  fi
done >> "$notices"

for target in $targets; do
  name="pgengram_${version}_${target%/*}_${target#*/}"
  mkdir "dist/work/$name"
  GOOS="${target%/*}" GOARCH="${target#*/}" CGO_ENABLED=0 go build -trimpath \
    -ldflags "-s -w -X github.com/philmcc/pgengram/internal/cli.Version=$version" \
    -o "dist/work/$name/pgengram" "$package"
  cp LICENSE README.md "$notices" "dist/work/$name/"
  # No user name, group or macOS extras from this computer in the archive.
  COPYFILE_DISABLE=1 tar --uid 0 --gid 0 --uname root --gname root -czf "dist/$name.tar.gz" -C "dist/work/$name" pgengram LICENSE README.md THIRD_PARTY_NOTICES
done

# The schema for a host application, the same for every system.
schema_name="pgengram-schema-$version"
go run "$package" schema export --dir "dist/work/$schema_name" >/dev/null
cp LICENSE "dist/work/$schema_name/"
COPYFILE_DISABLE=1 tar --uid 0 --gid 0 --uname root --gname root -czf "dist/$schema_name.tar.gz" -C dist/work "$schema_name"
rm -rf dist/work
(cd dist && shasum -a 256 ./*.tar.gz | sed 's| \./| |' > checksums.txt)

checksum() { awk -v file="pgengram_${version}_$1.tar.gz" '$2 == file { print $1 }' dist/checksums.txt; }
address="https://github.com/philmcc/pgengram/releases/download/v$version/pgengram_${version}"
cat > dist/pgengram.rb <<FORMULA
class Pgengram < Formula
  desc "Shared working memory for coding agents, in your own PostgreSQL"
  homepage "https://pgengram.com"
  license "Apache-2.0"

  on_macos do
    on_arm do
      url "${address}_darwin_arm64.tar.gz"
      sha256 "$(checksum darwin_arm64)"
    end
    on_intel do
      url "${address}_darwin_amd64.tar.gz"
      sha256 "$(checksum darwin_amd64)"
    end
  end

  on_linux do
    on_arm do
      url "${address}_linux_arm64.tar.gz"
      sha256 "$(checksum linux_arm64)"
    end
    on_intel do
      url "${address}_linux_amd64.tar.gz"
      sha256 "$(checksum linux_amd64)"
    end
  end

  def install
    bin.install "pgengram"
    prefix.install "THIRD_PARTY_NOTICES"
  end

  def caveats
    <<~EOS
      pgengram needs a PostgreSQL 16, 17 or 18 database. Next steps:
        https://pgengram.com/set-up
    EOS
  end

  test do
    assert_match version.to_s, shell_output("#{bin}/pgengram version")
  end
end
FORMULA
ls -l dist
