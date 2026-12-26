"""Restore only a matching legacy value and verify settings without logging secrets."""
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
    before = api("token-settings")
    check(before.get("can_store_secret"), "Encrypted storage unavailable")
    def policies(state):
        return {t["name"]: t for t in state["tokens"]}
    old = policies(before)
    check(name in old and old[name]["pools"] == ["oss-only"] and old[name]["prefixes"] == [name+"/"], "Policy mismatch")
    sources = {"production":env["DIRECT_UPLOAD_TOKEN"],"lib2api":env["S3_CENTER_TOKEN_LIB2API"],
               "ai-print3d":env["S3_CENTER_TOKEN_PRINT3D"], name:secret}
    check(set(old)==set(sources), "Unexpected client list")
    check(all(old[n]["pools"]==["r2-only"] for n in sources if n!=name), "R2 policy mismatch")
    route = "/ui/api/token-secret"
    payload = json.dumps(dict(name=name,revision=before["revision"]))
    check(request("POST",route,payload,{"Content-Type":"application/json"})[0]==401, "Session check failed")
    check(request("POST",route,payload,{"Content-Type":"application/json","Cookie":auth["Cookie"]})[0]==403, "CSRF check failed")
    check(request("GET",route,headers=auth)[0]==405, "Method check failed")
    print("Verified session, CSRF and method restrictions")
    if name not in before["secret_hints"]:
        api("token-settings", dict(action="restore",original_name=name,revision=before["revision"],secret=secret))
        print("Restored matching legacy credential with encryption")
    after = api("token-settings")
    catalog = api("bucket-pools")
    check(policies(after)==old==policies(catalog), "Changed token policy")
    check(all(value not in json.dumps([before,after,catalog],ensure_ascii=False) for value in sources.values()),"Unexpected list contents")
    for n,expected in sources.items():
        hint = after["secret_hints"].get(n)
        check(hint==expected[:4]+"•"*8+expected[-4:], "Mask mismatch")
        status,headers,body = request("POST",route,json.dumps(dict(name=n,revision=after["revision"])),auth)
        check(status==200 and json.loads(body).get("secret")==expected,"Original mismatch")
        check(any(k.lower()=="cache-control" and "no-store" in v for k,v in headers),"Cache check failed")
    print("Verified four masked hints and matching originals, no-store, unchanged policies and no plaintext in lists")
    params = urllib.parse.urlencode(dict(bucket="assets",prefix=name+"/",max_keys=1))
    status,_,_ = request("GET","/v1/objects?"+params,headers={"Authorization":"Bearer "+secret})
    check(status == 200, "List check failed")
    print("OSS client access verified")


if __name__ == "__main__":
    try:
        main()
    except Exception as exc:
        raise SystemExit("Credential check stopped: " + type(exc).__name__) from None
