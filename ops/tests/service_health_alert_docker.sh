#!/bin/sh
# Run against an isolated test container with a preloaded busybox:1.37.
set -eu
repo=$(CDPATH='' cd -- "$(dirname -- "$0")/../.." && pwd)
tag="kamui-sre-test:$(uuidgen | tr '[:upper:]' '[:lower:]')"
cleanup() {
    docker image rm --no-prune "$tag" >/dev/null 2>&1 || :
}
trap cleanup EXIT
docker image inspect busybox:1.37 >/dev/null
docker build --pull=false --network=none --tag "$tag" - <<'DOCKERFILE'
FROM busybox:1.37
HEALTHCHECK --interval=1s --timeout=500ms --retries=1 CMD wget -q -O /dev/null http://127.0.0.1:8080/health || exit 1
CMD ["sh", "-ec", "touch /tmp/health; exec httpd -f -p 8080 -h /tmp"]
DOCKERFILE
cd "$repo/api"
DOCKER_HOST=${DOCKER_HOST:-$(docker context inspect --format '{{.Endpoints.docker.Host}}')}
export DOCKER_HOST
KAMUI_TEST_DOCKER_ALERT_IMAGE="$tag" go test -count=1 -v ./internal/ops -run '^TestDockerServiceHealthAlert$'
