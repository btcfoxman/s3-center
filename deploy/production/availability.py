"""Aggregate production availability. Never emit raw log, credential or path data."""
import re
from collections import Counter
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

    def report(*fields):
        print("HEALTH", *fields, flush=True)
    def api(route, target=None):
        payload=json.dumps({"action":"read","backend":target}) if target else None
        status,_,data=request("POST" if target else "GET","/ui/api/"+route,payload,auth)
        if status!=200:
            raise SystemExit("HEALTH dashboard failure HTTP %d"%status)
        return json.loads(data)
    import uuid,datetime
    pools=api("bucket-pools")
    policy=api("bucket-cors","@all")
    def require(cond,label):
        if not cond:raise SystemExit("HEALTH "+label)
    vendor=api("bucket-cors","@aliyun_oss")
    report("scope counts",len(policy["rules"]),len(vendor["rules"]),"sync",dict(Counter(t["state"] for t in policy["targets"])))
    verified=0
    keys={"production":"DIRECT_UPLOAD_TOKEN","lib2api":"S3_CENTER_TOKEN_LIB2API","ai-print3d":"S3_CENTER_TOKEN_PRINT3D"}
    for idx,t in enumerate(pools["tokens"]):
        if t["pools"]!=["r2-only"] or t["name"] not in keys or "uploads:write" not in t["scopes"]:continue
        bearer={"Authorization":"Bearer "+env[keys[t["name"]]],"Content-Type":"application/json","Idempotency-Key":str(uuid.uuid4())}
        obj=dict(bucket="assets",key=(t["prefixes"] or [""])[0]+"availability-"+uuid.uuid4().hex+".bin",size=1,content_type="application/octet-stream")
        status,_,raw=request("POST","/v1/uploads",json.dumps(obj),bearer)
        code=json.loads(raw).get("error",{}).get("code")
        report("R2 policy",idx,"upload grant HTTP",status,code if code in ["bucket_cors_pending","access_settings_unavailable","token_settings_unavailable","pool_settings_unavailable","insufficient_capacity"] else "-")
        if status==201:
            grant=json.loads(raw)
            try:
                u=urllib.parse.urlsplit(grant["upload"]["url"])
                require(u.scheme=="https" and u.hostname.endswith(".r2.cloudflarestorage.com") and not u.port,"invalid target")
                headers={k:v[0] if isinstance(v,list) else v for k,v in grant["upload"]["headers"].items()}
                conn=http.client.HTTPSConnection(u.hostname,timeout=12)
                try:
                    conn.request("PUT",u.path+"?"+u.query,body=b"x",headers=headers)
                    response=conn.getresponse()
                    report("R2 signed PUT",response.status,"etag",bool(response.getheader("ETag")))
                    require(response.status//100==2 and response.getheader("ETag"),"signed PUT failed")
                finally:
                    conn.close()
            finally:
                cancelled=request("DELETE","/v1/uploads/"+grant["id"],headers=bearer)[0]
                report("cancelled HTTP",cancelled)
                require(cancelled==204,"cancel failed")
            verified+=1
        params=urllib.parse.urlencode(dict(bucket="assets",prefix=(t["prefixes"] or [""])[0],max_keys=1))
        if "objects:list" in t["scopes"]:
            report("R2 policy",idx,"listing HTTP",request("GET","/v1/objects?"+params,headers=bearer)[0])
    require(verified==3,"not all R2 grants verified")
    report("all R2 checks passed")

if __name__ == "__main__":
    try:
        main()
    except Exception as exc:
        raise SystemExit("HEALTH "+type(exc).__name__) from None
