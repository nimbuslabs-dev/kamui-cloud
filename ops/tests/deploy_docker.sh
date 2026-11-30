#!/usr/bin/env sh
set -eu

# The daemon must already have docker:29-cli and busybox:1.37. The short-lived
# test runner alone mounts the Docker socket. The tested apps are unprivileged.
root=$(CDPATH='' cd -- "$(dirname -- "$0")/../.." && pwd)
scratch=$(mktemp -d "${TMPDIR:-/tmp}/kamui-deploy.XXXXXX")
trap 'rm -f "$scratch/deploy.test"; rmdir "$scratch"' EXIT
case "$(docker info --format '{{.Architecture}}')" in
  aarch64|arm64) arch=arm64 ;;
  x86_64|amd64) arch=amd64 ;;
  *) echo "unsupported Docker architecture" >&2; exit 1 ;;
esac
docker image inspect docker:29-cli busybox:1.37 >/dev/null
(
  cd "$root/api"
  CGO_ENABLED=0 GOOS=linux GOARCH="$arch" go test -c -o "$scratch/deploy.test" ./internal/http
)
docker run --rm --pull=never --mount type=bind,src=/var/run/docker.sock,dst=/var/run/docker.sock \
  --mount "type=bind,src=$scratch,dst=/test,readonly" -e KAMUI_TEST_DOCKER_DEPLOY=1 docker:29-cli \
  /test/deploy.test -test.v -test.run '^TestDockerGitDeployRollback$'
