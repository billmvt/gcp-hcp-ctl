#!/usr/bin/env bash
set -euo pipefail

# Run from gcp-hcp-ctl after merging your release changes into upstream/main.
read -r -p "Enter release tag version (for example v0.0.5): " release_tag
if [[ -z "$release_tag" ]]; then
    echo "A release tag version is required." >&2
    exit 1
fi
if [[ ! "$release_tag" =~ ^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$ ]]; then
    echo "Use a release tag such as v0.0.5 or v0.0.5-rc.1." >&2
    exit 1
fi
command -v gh >/dev/null

if [[ -n "$(git status --porcelain)" ]]; then
    echo "Finish your branch work and use a clean checkout first." >&2
    exit 1
fi

git fetch upstream --tags
git switch --detach upstream/main

# Keep the caller's project setting from overriding test fixture configuration.
env -u OSD_PROJECT -u GCPHCPCTL_PROJECT make test
make lint
make build "VERSION=$release_tag"
./bin/osd version

git tag -a "$release_tag" -m "Release $release_tag"
git push upstream "$release_tag"
gh release create "$release_tag" \
    --repo openshift-online/gcp-hcp-ctl \
    --verify-tag --generate-notes --title "$release_tag"
