#!/usr/bin/env bash
set -euo pipefail

# Like ROSA's original release-build.sh, build the binaries for an existing tag.
release_tag="${1:-$(git describe --tags --exact-match 2>/dev/null || true)}"
if [[ ! "$release_tag" =~ ^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$ ]]; then
    echo "Usage: $0 v0.0.5 (or run at a tagged commit without an argument)" >&2
    exit 1
fi
for required in git go tar zip awk; do
    command -v "$required" >/dev/null || { echo "Required command not found: $required" >&2; exit 1; }
done
if ! command -v sha256sum >/dev/null && ! command -v shasum >/dev/null; then
    echo "Required command not found: sha256sum (or shasum)" >&2
    exit 1
fi

repo_root=$(git rev-parse --show-toplevel)
release_commit=$(git rev-parse --verify "refs/tags/${release_tag}^{commit}")
release_dir="$repo_root/bin/releases/$release_tag"
build_dir=$(mktemp -d "${TMPDIR:-/tmp}/osd-release.XXXXXX")
staging_dir=
trap 'rm -rf "$build_dir"; if [[ -n "$staging_dir" ]]; then rm -rf "$staging_dir"; fi' EXIT
mkdir -p "$build_dir/source" "$repo_root/bin/releases"
staging_dir=$(mktemp -d "$repo_root/bin/releases/.${release_tag}.build.XXXXXX")

# Build the tagged source, even when this helper is on a different branch.
git archive "$release_commit" | tar -x -C "$build_dir/source"
go_version=$(awk '$1 == "go" { print $2; exit }' "$build_dir/source/go.mod")
if [[ "$go_version" =~ ^[0-9]+\.[0-9]+$ ]]; then
    go_version+=.0
fi
if [[ ! "$go_version" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
    echo "The tagged go.mod must specify a stable Go version." >&2
    exit 1
fi
printf 'Using Go %s from the tagged go.mod\n' "$go_version"
module=github.com/openshift-online/gcp-hcp-ctl
build_date=$(date -u '+%Y-%m-%dT%H:%M:%SZ')
ldflags="-X $module/pkg/cli.version=$release_tag -X $module/pkg/cli.commit=$release_commit -X $module/pkg/cli.date=$build_date -X $module/pkg/update.ReleaseBuild=true"
release_files=()

# Tags from before the osd rename still carry cmd/gcphcpctl. Build them with
# their historical binary, archive, and checksums names so a manual rebuild of
# an old release matches the assets that release originally published.
binary_base=osd
entry_point=./cmd/osd
if [[ -d "$build_dir/source/cmd/gcphcpctl" ]]; then
    binary_base=gcphcpctl
    entry_point=./cmd/gcphcpctl
    printf 'Pre-rename tag: building %s with historical gcphcpctl names\n' "$release_tag"
fi

for target_os in linux darwin windows; do
    archive_os="$target_os"
    # Pre-rename releases published darwin archives as "mac".
    if [[ "$target_os" == darwin && "$binary_base" == gcphcpctl ]]; then
        archive_os=mac
    fi
    for target_arch in amd64 arm64; do
        binary=$binary_base
        if [[ "$target_os" == windows ]]; then
            binary=$binary_base.exe
        fi
        platform_dir="$build_dir/${target_os}_${target_arch}"
        mkdir -p "$platform_dir"
        printf 'Building %s for %s/%s at %s\n' "$release_tag" "$target_os" "$target_arch" "$release_commit"
        (
            cd "$build_dir/source"
            # Disable inherited/persisted source overrides and pin the toolchain.
            env -u GOROOT -u GOEXPERIMENT -u GOAMD64 -u GOARM64 \
                GOENV=off GOFLAGS= GOWORK=off GOTOOLCHAIN="go$go_version" \
                CGO_ENABLED=0 GOOS="$target_os" GOARCH="$target_arch" \
                go build -mod=readonly -trimpath -buildvcs=false -ldflags "$ldflags" \
                -o "$platform_dir/$binary" "$entry_point"
        )
        archive="${binary_base}_${archive_os}_${target_arch}"
        if [[ "$target_os" == windows ]]; then
            archive+=.zip
            zip -q -j -X "$staging_dir/$archive" "$platform_dir/$binary"
        else
            archive+=.tar.gz
            COPYFILE_DISABLE=1 tar -czf "$staging_dir/$archive" -C "$platform_dir" "$binary"
        fi
        release_files+=("$archive")
    done
done

(
    cd "$staging_dir"
    if command -v sha256sum >/dev/null; then
        sha256sum "${release_files[@]}"
    else
        shasum -a 256 "${release_files[@]}"
    fi > "${binary_base}_${release_tag}_SHA256SUMS"
)

# Replace the output only after all builds succeed; preserve previous contents.
previous_dir=
if [[ -e "$release_dir" || -L "$release_dir" ]]; then
    previous_dir=$(mktemp -d "$repo_root/bin/releases/.${release_tag}.previous.XXXXXX")
    mv "$release_dir" "$previous_dir/artifacts"
fi
if ! mv "$staging_dir" "$release_dir"; then
    if [[ -n "$previous_dir" ]]; then
        mv "$previous_dir/artifacts" "$release_dir"
    fi
    exit 1
fi
staging_dir=
if [[ -n "$previous_dir" ]]; then
    printf 'Previous output saved separately: %s/artifacts\n' "$previous_dir"
fi
printf 'Release archives and checksums: %s\n' "$release_dir"
