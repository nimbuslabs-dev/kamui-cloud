import hashlib
import json
import os
import sys
import time
import urllib.error
import urllib.request

base = "http://127.0.0.1:8080"
token = os.environ["KAMUI_TOKEN"]
project = "/v1/projects/default"
training = project + "/training"

def request(path, expected, data=None, *, authorized=True, raw=False):
    headers = {"Authorization": "Bearer " + token} if authorized else {}
    if data is not None:
        headers["Content-Type"] = "application/json"
        data = json.dumps(data).encode()
    req = urllib.request.Request(base + path, data, headers)
    try:
        response = urllib.request.urlopen(req, timeout=6)
    except urllib.error.HTTPError as error:
        response = error
    with response:
        body = response.read()
        if response.status != expected:
            raise AssertionError((path, expected, response.status, body if "enrollments" not in path else "redacted"))
        return body if raw else json.loads(body)

if sys.argv[1] == "enroll":
    for _ in range(60):
        try:
            request("/healthz", 200, raw=True)
            break
        except OSError:
            time.sleep(.25)
    print(request("/v1/workers/enrollments", 201, {"name": "training-qa", "auto_approve": True})["token"])
    sys.exit()

with open("/fixture/state/worker.json") as stream:
    worker_id = json.load(stream)["worker_id"]
for _ in range(40):
    worker = request("/v1/workers/" + worker_id, 200)
    if worker["state"] == "online":
        break
    time.sleep(.5)
else:
    raise AssertionError(("worker did not become ready", worker))

script = r"""
step=0 weight=0 velocity=0
if [ -n "${KAMUI_CHECKPOINT_PATH:-}" ]; then
    read -r step weight velocity < "$KAMUI_CHECKPOINT_PATH"
    test "$step" = "$KAMUI_CHECKPOINT_STEP"
    echo "resuming step=$step weight=$weight velocity=$velocity"
fi
while [ "$step" -lt 8 ]; do
    step=$((step + 1))
    target=$((62 + 4 * (step % 2)))
    velocity=$((velocity / 2 + (target - weight) / 4))
    weight=$((weight + velocity))
    error=$((target - weight))
    if [ "$step" = 4 ]; then printf '%s %s %s\n' "$step" "$weight" "$velocity" > /out/checkpoint; fi
    printf '{"step":%s,"metric":"squared_error","value":%s}\n' "$step" "$((error * error))" >> /out/metrics.jsonl
done
printf '{"weights":[%s],"bias":0}\n' "$weight" > /out/model
"""
def collect(job):
    assert job["state"] == "queued", job
    path = training + "/" + job["id"]
    for _ in range(100):
        live = request(path, 200)
        if live["job"]["state"] == "succeeded":
            break
        if live["job"]["state"] in ("failed", "cancelled"):
            raise AssertionError(live)
        time.sleep(.5)
    else:
        raise AssertionError((live, request("/v1/workloads/" + job["workload_id"], 200)))
    workload = request("/v1/workloads/" + job["workload_id"], 200)
    assert workload["submission"]["worker_id"] == worker_id, workload
    outputs = request(path + "/collect", 200, {})["outputs"]
    return path, live, outputs

def blob(artifact):
    data = request(project + "/artifacts/" + artifact["id"] + "/content", 200, raw=True)
    assert artifact["checksum"] == "sha256:" + hashlib.sha256(data).hexdigest(), artifact
    return data

original = request(training, 202, {"name": "rust-original", "image": os.environ["KAMUI_TRAIN_IMAGE"], "args": ["sh", "-ec", script],
                                  "checkpoint_resume": True, "placement": "manual", "worker_id": worker_id})
path, _, outputs = collect(original)
checkpoint = outputs["/out/checkpoint"]
checkpoint_bytes = blob(checkpoint)
registered = request(path + "/checkpoints", 201, {"artifact_id": checkpoint["id"], "step": 4})
request(path + "/resume", 401, {"name": "unauthorized", "checkpoint_id": registered["id"]}, authorized=False)
resumed = request(path + "/resume", 202, {"name": "rust-continued", "checkpoint_id": registered["id"]})
assert resumed["checkpoint_step"] == 4, resumed
_, final, continued = collect(resumed)
assert blob(outputs["/out/model"]) == blob(continued["/out/model"])
lines = [json.loads(x) for x in blob(continued["/out/metrics.jsonl"]).splitlines()]
assert [line["step"] for line in lines] == [5, 6, 7, 8], lines
assert "resuming step=4 weight=61 velocity=10" in json.dumps(final["logs"]), final
print(json.dumps({"checkpoint": checkpoint_bytes.decode().strip(), "checkpoint_sha256": checkpoint["checksum"],
                  "continued_model_sha256": continued["/out/model"]["checksum"], "continued_metrics": lines,
                  "worker_id": worker_id, "unauthorized_resume": 401}))
