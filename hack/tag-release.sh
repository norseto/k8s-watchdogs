#!/bin/bash -xe

VERSION=$(grep 'RELEASE_VERSION\s*=' version.go  | awk -F= '{print $2}' | sed -e 's_"__g' -e 's/[[:space:]]//g')

if [[ ! "${VERSION}" =~ ^([0-9]+[.][0-9]+)[.]([0-9]+)(-(alpha|beta)[.]([0-9]+))?$ ]]; then
  echo "Version ${VERSION} must be 'X.Y.Z', 'X.Y.Z-alpha.N', or 'X.Y.Z-beta.N'"
  exit 1
fi

MINOR=${BASH_REMATCH[1]}
TAG="v${VERSION}"
TAG_REF="refs/tags/${TAG}"

RELEASE_BRANCH=''
if [[ "${VERSION}" =~ .0-beta.1$ ]]; then
  RELEASE_BRANCH="release-${MINOR}"
fi

if git show-ref --verify --quiet "${TAG_REF}"; then
  if [[ "$(git rev-parse "${TAG_REF}^{commit}")" != "$(git rev-parse HEAD)" ]]; then
    echo "Release tag ${TAG} already points to a different commit" >&2
    exit 1
  fi
  echo "Tag ${TAG} already exists"

  if [[ -n "${RELEASE_BRANCH}" ]]; then
    RELEASE_REF="refs/heads/${RELEASE_BRANCH}"
    REMOTE_BRANCH="$(git ls-remote origin "${RELEASE_REF}")"
    if [[ -z "${REMOTE_BRANCH}" ]]; then
      REMOTE_TAG="$(git ls-remote origin "${TAG_REF}")"
      EXPECTED_TAG="$(git rev-parse "${TAG_REF}")"$'\t'"${TAG_REF}"
      if [[ "${REMOTE_TAG}" != "${EXPECTED_TAG}" ]]; then
        echo "Cannot resume release ${TAG} without its matching tag on origin" >&2
        exit 1
      fi
      # Create the missing branch without moving it if another job creates it first.
      git push --force-with-lease="${RELEASE_REF}:" origin "HEAD:${RELEASE_REF}"
    fi
  fi
  exit 0
fi

git tag -a -m "Release ${VERSION}" "${TAG}"
git push origin "${TAG_REF}"

if [[ -z "${RELEASE_BRANCH}" ]]; then
  exit 0
fi

git branch "${RELEASE_BRANCH}"
git push origin "${RELEASE_BRANCH}"
