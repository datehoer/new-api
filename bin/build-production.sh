#!/usr/bin/env bash
# Build the canonical local fork. This command never switches the running service.
set -euo pipefail
cd /srv/projects/new-api-src
[[ $(git rev-parse --show-toplevel) == "$PWD" && $(git branch --show-current) == main ]] || {
  echo "Run from the local production main checkout" >&2
  exit 1
}
revision=$(git rev-parse HEAD)
check_tree() {
  [[ $(git rev-parse HEAD) == "$revision" && -z $(git status --porcelain --untracked-files=all) ]] || {
    echo "The local build needs a clean, unchanged revision" >&2
    exit 1
  }
}
check_tree
for remote in origin upstream; do
  owner=datehoer
  if [[ $remote == upstream ]]; then owner=QuantumNous; fi
  url=$(git remote get-url "$remote")
  [[ ${url%.git} == *github.com[:/]"$owner/new-api" ]] || {
    echo "Unexpected $remote repository" >&2
    exit 1
  }
  GIT_TERMINAL_PROMPT=0 git fetch --quiet --no-tags "$remote" "refs/heads/main:refs/remotes/$remote/main"
  git merge-base --is-ancestor "$remote/main" "$revision" || {
    echo "Integrate and verify $remote/main before building" >&2
    exit 1
  }
done
tag="new-api:local-${revision:0:12}"
docker build --label "org.opencontainers.image.revision=$revision" \
  --label org.opencontainers.image.source=https://github.com/datehoer/new-api \
  --tag "$tag" .
check_tree
[[ $(docker image inspect "$tag" --format '{{index .Config.Labels "org.opencontainers.image.revision"}}') == "$revision" ]]
docker image inspect "$tag" --format '{{.Id}}'
printf 'Verified local image %s at %s\n' "$tag" "$revision"
