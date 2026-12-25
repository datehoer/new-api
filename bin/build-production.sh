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
  [[ ${url%.git} == "https://github.com/$owner/new-api" || ${url%.git} == "git@github.com:$owner/new-api" ]] || {
    echo "Unexpected $remote repository" >&2
    exit 1
  }
  GIT_TERMINAL_PROMPT=0 git fetch --quiet --no-tags "$remote" "refs/heads/main:refs/remotes/$remote/main"
  if [[ $remote == origin && $(git rev-parse origin/main) != "$revision" ]]; then
    echo "Synchronize local main and GitHub datehoer/new-api main before building" >&2
    exit 1
  fi
  git merge-base --is-ancestor "$remote/main" "$revision" || {
    echo "Integrate and verify $remote/main before building" >&2
    exit 1
  }
done
tag="new-api:fork-${revision:0:12}"
docker build --label "org.opencontainers.image.revision=$revision" \
  --label org.opencontainers.image.source=https://github.com/datehoer/new-api \
  --tag "$tag" .
check_tree
remote_head=$(GIT_TERMINAL_PROMPT=0 git ls-remote --exit-code origin refs/heads/main | cut -f1)
[[ $remote_head == "$revision" ]] || {
  echo "GitHub main changed during the build. Verify and rebuild before deploying" >&2
  exit 1
}
[[ $(docker image inspect "$tag" --format '{{index .Config.Labels "org.opencontainers.image.revision"}}') == "$revision" ]]
docker image inspect "$tag" --format '{{.Id}}'
printf 'Verified GitHub fork image %s at %s\n' "$tag" "$revision"
