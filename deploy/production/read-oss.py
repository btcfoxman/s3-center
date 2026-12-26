"""Read only the OSS origins and targets needed by the runner, never send credentials."""
import http.client
import json
import subprocess
import sys
import urllib.parse
from http.cookies import SimpleCookie


def request(method, path, body=None, headers=None):
    connection = http.client.HTTPConnection("127.0.0.1", 48080, timeout=150)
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

    def api(path, target=None):
        method = "GET" if target is None else "POST"
        payload = None if target is None else json.dumps({"action":"read","backend":target})
        status, _, raw = request(method, "/ui/api/"+path, payload, auth)
        if status != 200:
            raise SystemExit("Dashboard read failed HTTP %d" % status)
        return json.loads(raw)

    catalog = api("bucket-pools")
    shared = api("bucket-cors", "@all")
    vendor = api("bucket-cors", "@aliyun_oss")
    result = []
    for b in catalog["backends"]:
        if b["provider"] != "aliyun_oss":
            continue
        live = api("bucket-cors", b["name"])
        state = next((t["state"] for t in vendor["targets"] if t["name"] == b["name"]), "unknown")
        result.append(dict(bucket=b["bucket"], region=b["region"], domain=b["custom_domain"], state=state,
                           live=live["source"], rules=live["rules"], shared=shared["rules"], vendor=vendor["rules"]))
    print(json.dumps(result))


if __name__ == "__main__":
    try:
        main()
    except Exception as exc:
        raise SystemExit(type(exc).__name__) from None
