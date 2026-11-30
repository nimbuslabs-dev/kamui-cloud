"""Run the short-idle browser acceptance against an isolated HTTPS Compose stack."""
import os
import subprocess

from stack import BrowserSession, env_file, root, url

public = BrowserSession()
public.request("/healthz", {200})
public.request("/api/workspaces", {401})
public.login()
assert public.request("/api/workspaces", {200}) == [], "Test project must start with no workspaces."
subprocess.run(
    ["node", str(root / "ops/tests/browser.cjs")],
    env={
        **os.environ,
        "KAMUI_TEST_URL": url.geturl(),
        "KAMUI_TEST_ENV": str(env_file),
        "KAMUI_TEST_IDLE_SECONDS": "12",
    },
    check=True,
    timeout=165,
)
