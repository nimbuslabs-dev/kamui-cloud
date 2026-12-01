#!/bin/sh
set -eu
repo=$(CDPATH= cd -- "$(dirname -- "$0")/../.." && pwd)
scratch=$(mktemp -d "${TMPDIR:-/tmp}/kamui-remote-train.XXXXXX")
mkdir -p "$scratch/rust"
cp "$repo/ops/tests/train_worker.py" "$scratch/check.py"
nonce=$(openssl rand -hex 5)
coordinator=kamui-remote-train-coordinator-$nonce
worker=kamui-remote-train-worker-$nonce
mkdir -p "$scratch/data" "$scratch/state"
export KAMUI_TOKEN=$(openssl rand -hex 32)
export KAMUI_ADMIN_PASSWORD=$(openssl rand -hex 16)
export KAMUI_TRAIN_IMAGE=$(docker image inspect busybox:1.37 --format '{{index .RepoDigests 0}}')
case "$(docker info --format '{{.Architecture}}')" in
  aarch64|arm64) arch=arm64 ;;
  x86_64|amd64) arch=amd64 ;;
  *) echo "unsupported Docker architecture" >&2; exit 1 ;;
esac
cleanup() {
   docker rm -f "$worker" "$coordinator" >/dev/null 2>&1 || true
   if [ -f "$scratch/state/worker.json" ]; then
      id=$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["worker_id"])' "$scratch/state/worker.json")
      for container in $(docker ps -aq --filter "label=dev.nimbuslabs.kamui.worker=$id"); do docker rm -f "$container"; done
   fi
}
trap 'cleanup; rm -rf -- "$scratch"' EXIT
docker run --rm --pull=never --mount "type=bind,src=$repo/agent,dst=/agent,readonly" \
    --mount "type=bind,src=$scratch,dst=/fixture" -w /agent rust:1.88-slim \
    cargo build --locked --target-dir /fixture/rust
docker run --rm --pull=never --entrypoint cat docker:29-cli /usr/local/bin/docker > "$scratch/docker"
chmod 755 "$scratch/docker"
(cd "$repo/api" && CGO_ENABLED=0 GOOS=linux GOARCH="$arch" go build -o "$scratch/api" ./cmd/api)
docker run -d --pull=never --name "$coordinator" --network none -e KAMUI_TOKEN -e KAMUI_ADMIN_PASSWORD -e KAMUI_CORE_EXECUTOR=local   -e KAMUI_CORE_DATA_FILE=/fixture/data/core.sqlite -e KAMUI_WORKSPACE_DATA_FILE=/fixture/data/workspaces.json   --mount "type=bind,src=$scratch,dst=/fixture" --mount type=bind,src=/var/run/docker.sock,dst=/var/run/docker.sock   docker:29-cli /fixture/api >/dev/null
check() {
  docker run --rm --pull=never --network "container:$coordinator" -e KAMUI_TOKEN -e KAMUI_TRAIN_IMAGE     --mount "type=bind,src=$scratch,dst=/fixture,readonly" python:3.12-alpine python /fixture/check.py "$@"
}
enrollment=$(check enroll)
docker run --rm --pull=never --network "container:$coordinator" -e "KAMUI_AGENT_HOME=$scratch/state"   --mount "type=bind,src=$scratch,dst=$scratch" rust:1.88-slim "$scratch/rust/debug/kamui-agent"   enroll --url http://127.0.0.1:8080 --name training-qa --token "$enrollment"
docker run -d --pull=never --name "$worker" --network "container:$coordinator" -e "KAMUI_AGENT_HOME=$scratch/state"   --mount "type=bind,src=$scratch,dst=$scratch" --mount "type=bind,src=$scratch/docker,dst=/usr/local/bin/docker,readonly"   --mount type=bind,src=/var/run/docker.sock,dst=/var/run/docker.sock   rust:1.88-slim "$scratch/rust/debug/kamui-agent" worker >/dev/null
if ! check training; then
  docker logs --tail 30 "$worker"
  docker logs --tail 30 "$coordinator"
  exit 1
fi
