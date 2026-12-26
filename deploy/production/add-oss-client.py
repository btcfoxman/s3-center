"""Add an OSS client through the runtime registry without rotating any other key."""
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


    data = json.load(sys.stdin.buffer)
    name, secret = data["name"], data["secret"]
    check(name.isascii() and name.replace("-", "").isalnum(), "Invalid name")
    check(len(secret) >= 64 and secret.startswith(name + "_"), "Missing key")
    policy = dict(name=name, buckets=["assets"], prefixes=[name + "/"], pools=["oss-only"],
                  scopes=["uploads:write", "uploads:read", "objects:read", "objects:list"])
    catalog = api("bucket-pools")
    pool = catalog["pools"]["oss-only"]
    check(pool["providers"] == ["aliyun_oss"] and not pool.get("backends"), "Unexpected OSS pool")
    check(any(b["provider"]=="aliyun_oss" for b in catalog["backends"]), "OSS pool empty")
    state = api("token-settings")
    check("assets" in state["buckets"], "Logical bucket missing")
    def policies(res):
        return {p["name"]: p for p in res["tokens"]}
    old = policies(state)
    check(old == policies(catalog), "Stale catalog")
    check(name not in old or old[name] == policy, "Existing name with different permissions")
    if name not in old:
        api("token-settings", dict(action="create", revision=state["revision"], policy=policy, secret=secret))
        print("Created one OSS policy")
    expected = dict(old)
    expected[name] = policy
    after = api("bucket-pools")
    check(policies(api("token-settings")) == policies(after) == expected, "Token check failed")
    check(catalog["pools"] == after["pools"], "Pools changed")
    print("Verified OSS-only scope, exact prefix and bucket. Existing R2 policies unchanged:",
          sum(p.get("pools")==["r2-only"] for p in old.values()))
    params = urllib.parse.urlencode(dict(bucket="assets",prefix=name+"/",max_keys=1))
    status,_,_ = request("GET","/v1/objects?"+params,headers={"Authorization":"Bearer "+secret})
    check(status == 200, "List check HTTP %d" % status)
    print("Bearer authentication and list passed")


if __name__ == "__main__":
    try:
        main()
    except Exception as exc:
        raise SystemExit("Provision check stopped: " + type(exc).__name__) from None
