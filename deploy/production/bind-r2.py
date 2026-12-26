"""One-time R2 pool selection through the admin API. No secret rotation or service restart."""
import uuid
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

    def check(ok, message):
        if not ok:
            raise SystemExit(message)

    def api(route, payload=None):
        status, _, data = request("POST" if payload else "GET", "/ui/api/" + route,
                                  json.dumps(payload) if payload else None, auth)
        check(status == 200, f"Dashboard {route} HTTP {status}")
        return json.loads(data)

    def validate_fleet():
        catalog = api("bucket-pools")
        check(catalog["pools"]["r2-only"]["providers"] == ["cloudflare_r2"], "R2 pool mismatch")
        targets = catalog["backends"]
        n = sum(b["provider"] == "cloudflare_r2" for b in targets)
        print(f"Pool members: {n} R2 backends of {len(targets)}")
        check(n == len(targets) == 2, "Unexpected fleet")
        return catalog

    validate_fleet()
    keys = {"production": "DIRECT_UPLOAD_TOKEN", "ai-print3d": "S3_CENTER_TOKEN_PRINT3D",
            "lib2api": "S3_CENTER_TOKEN_LIB2API"}

    def policies(state):
        return {p["name"]: p for p in state["tokens"]}

    state = api("token-settings")
    original = policies(state)
    print(f"Policies: {len(original)}, unbound: {sum(not t.get('pools') for t in original.values())}")
    check(original.keys() == keys.keys(), "Unexpected token names")
    check(all(not p.get("pools") or p["pools"] == ["r2-only"] for p in original.values()), "Pool already assigned")
    target = {n: dict(p, pools=["r2-only"]) for n, p in original.items()}

    def sql(query):
        return subprocess.check_output(
            ["docker", "compose", "--env-file", ".env", "--env-file", ".image.env", "exec", "-T",
             "postgres", "psql", "-XAtq", "-v", "ON_ERROR_STOP=1", "-U", "s3_center", "-d", "s3_center",
             "-c", query], cwd=root, text=True, timeout=15).strip()

    counts = sql("""SELECT count(*), count(*) FILTER (WHERE idempotency_key NOT LIKE 'pool2:%')
                    FROM upload_sessions WHERE status IN ('url_issued','reserved') AND expires_at > now()""")
    active, old = map(int, counts.split("|"))
    print(f"Active sessions: {active}, untagged: {old}")
    check(old == 0, "Existing untagged sessions still active")

    def probe():
        results = {}
        signed = 0
        for name, variable in keys.items():
            policy = original[name]
            headers = {"Authorization":"Bearer " + env[variable], "Content-Type":"application/json"}
            status, _, _ = request("GET", "/v1/uploads/du_" + uuid.uuid4().hex, headers=headers)
            check(status == (404 if "uploads:read" in policy["scopes"] else 401), "Upload query scope mismatch")
            prefix = (policy["prefixes"] or [""])[0]
            params = urllib.parse.urlencode(dict(bucket="assets", prefix=prefix, max_keys=1))
            listing, _, data = request("GET", "/v1/objects?" + params, headers=headers)
            check(listing == (200 if "objects:list" in policy["scopes"] else 401), "Listing scope mismatch")
            grant = None
            if listing == 200 and json.loads(data)["objects"]:
                key = json.loads(data)["objects"][0]["key"]
                payload = json.dumps({"bucket":"assets","key":key,"method":"HEAD"})
                grant, _, data = request("POST", "/v1/objects/presign", payload, headers)
                check(grant == 200, "HEAD grant unavailable")
                host = urllib.parse.urlparse(json.loads(data)["request"]["url"]).hostname
                check(host.endswith(".r2.cloudflarestorage.com"), "Unexpected presign destination")
                signed += 1
            results[name] = status, listing, grant
        print(f"Bearer probes: {len(results)}, R2 HEAD grants: {signed}")
        return results

    baseline = probe()
    for name in keys:
        if original[name] == target[name]:
            continue
        state = api("token-settings", dict(action="update", original_name=name,
                    revision=state["revision"], policy=target[name], secret=""))
        check(policies(state)[name] == target[name], "Unexpected policy after save")
    check(policies(api("token-settings")) == target, "Policy readback mismatch")
    check(policies(validate_fleet()) == target, "Pool membership readback mismatch")
    check(probe() == baseline, "Bearer access changed")
    print("Verified 3/3 explicit r2-only assignments; unchanged scopes, logical buckets and prefixes.")


if __name__ == "__main__":
    try:
        main()
    except Exception as exc:
        raise SystemExit("Binding stopped: " + type(exc).__name__) from None
