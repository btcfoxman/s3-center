"""Read-only smoke check against the running application's loopback listener."""
import http.client
import json
import subprocess
import sys
import urllib.parse
from http.cookies import SimpleCookie


def request(method, path, body=None, headers=None):
    connection = http.client.HTTPConnection("127.0.0.1", 48080, timeout=25)
    try:
        connection.request(method, path, body, headers or {})
        response = connection.getresponse()
        return response.status, response.getheaders(), response.read()
    finally:
        connection.close()


def main():
    root, service = sys.argv[1:]
    container = subprocess.check_output(
        ["docker", "compose", "--env-file", ".env", "--env-file", ".image.env",
         "ps", "-q", service], cwd=root, text=True).strip()
    raw = subprocess.check_output(["docker", "inspect", "--format",
                                   "{{json .Config.Env}}", container], text=True)
    env = dict(s.split("=", 1) for s in json.loads(raw))
    form = urllib.parse.urlencode({"access_key": env["UI_ADMIN_KEY"], "secret_key": env["UI_ADMIN_SECRET"]})
    status, headers, _ = request("POST", "/ui/login", form, {"Content-Type": "application/x-www-form-urlencoded"})
    if status != 303:
        raise SystemExit(f"Dashboard login check failed (HTTP {status})")
    jar = SimpleCookie()
    for key, value in headers:
        if key.lower() == "set-cookie":
            jar.load(value)
    auth = {"Cookie": "; ".join(f"{k}={v.value}" for k, v in jar.items()),
            "X-CSRF-Token": jar["s3orch_csrf"].value, "Content-Type": "application/json"}
    status, _, html = request("GET", "/ui/", headers=auth)
    elements = ("storage-settings-btn", "ss-cors-source", "ss-life-heading", "ss-general-heading")
    if status != 200 or any(f'id="{name}"'.encode() not in html for name in elements):
        raise SystemExit("Settings entry or panels are missing")
    status, _, data = request("GET", "/ui/api/token-settings", headers=auth)
    if status != 200 or "tokens" not in json.loads(data):
        raise SystemExit(f"Token settings unavailable (HTTP {status})")
    print("Dashboard and Token registry verified.")
    status, _, data = request("GET", "/ui/api/bucket-cors", headers=auth)
    if status != 200:
        raise SystemExit(f"Bucket discovery failed (HTTP {status})")
    targets = json.loads(data)["backends"]
    if not targets:
        raise SystemExit("No bucket available for CORS")
    primary = next((t for t in targets if t["name"] == "r2-primary"), targets[0])
    status, _, data = request("POST", "/ui/api/bucket-cors",
                              json.dumps({"action": "read", "backend": primary["name"]}), auth)
    if status != 200:
        raise SystemExit(f"Primary CORS read failed (HTTP {status})")
    state = json.loads(data)
    if state.get("source") not in ("live", "snapshot") or not state.get("observed_at"):
        raise SystemExit("Primary bucket has no verified CORS view")
    rules = state["rules"]
    if state["source"] == "snapshot" and state.get("revision"):
        raise SystemExit("Read-only CORS view exposed an edit revision")
    upload = any(any(origin.startswith("https://*.") for origin in r["AllowedOrigins"]) and "PUT" in r["AllowedMethods"]
                 and "etag" in [s.lower() for s in (r.get("ExposeHeaders") or [])] for r in rules)
    print(f"Primary CORS verified: source={state['source']}, rules={len(rules)}, wildcard PUT with ETag={upload}")


if __name__ == "__main__":
    main()
