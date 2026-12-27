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
    import hashlib, uuid
    checks=[]
    suffix=None
    def examine(scope, data):
        nonlocal suffix
        report(scope,data["source"],len(data["rules"]))
        for idx,r in enumerate(data["rules"]):
            if "PUT" not in r["AllowedMethods"]:continue
            for o in r["AllowedOrigins"]:
                parsed=urllib.parse.urlsplit(o)
                if parsed.scheme=="https" and parsed.hostname:
                    host=parsed.hostname
                    parent=host.partition(".")[2]
                    if hashlib.sha256(parent.encode()).hexdigest()=="cfc9132e6662becb06cf0b0f4d5b5ea2a8cd5c25b1ea3a5c2ca4e1c0654c6a7f":
                        suffix=parent
                        if host not in ("*."+parent,"3d."+parent):continue
                        label="wild" if host.startswith("*") else "exact"
                    else:continue
                elif o=="*":label="all"
                else:continue
                h={x.lower() for x in r.get("AllowedHeaders") or []}
                known={"content-type","x-amz-meta-upload-id","x-oss-meta-upload-id","x-cos-meta-upload-id","*","x-amz-*","x-oss-*","x-amz-meta-*","x-oss-meta-*"}
                report(scope,idx+1,label,"headers",sorted(h&known),"extra",len(h-known),"etag","etag" in [v.lower() for v in r.get("ExposeHeaders") or []],"age",r.get("MaxAgeSeconds"),"origins",len(r["AllowedOrigins"]))
    for name in ("@all","@cloudflare_r2","@aliyun_oss"):
        examine(name,api("bucket-cors",name))
    for b in api("bucket-pools")["backends"]:
        if b["provider"] not in ("cloudflare_r2","aliyun_oss"):continue
        label=b["provider"]+("-primary" if b["name"]=="r2-primary" else "-other")
        examine(label,api("bucket-cors",b["name"]))
        if not re.fullmatch("[a-z0-9.-]+",b["bucket"]):continue
        if b["provider"]=="cloudflare_r2":
            if not re.fullmatch("[a-f0-9]{32}",b["account_id"]):continue
            checks.append([label,b["account_id"]+".r2.cloudflarestorage.com","/"+b["bucket"],"x-amz-meta-upload-id"])
        elif re.fullmatch("[a-z0-9-]+",b["region"]):
            checks.append([label,b["bucket"]+".oss-"+b["region"]+".aliyuncs.com","","x-oss-meta-upload-id"])
    if not suffix:raise SystemExit("HEALTH domain not in snapshot")
    for label,host,path,marker in checks:
        for tag,origin in [("exact","https://3d."+suffix),("sibling","https://test-"+uuid.uuid4().hex+"."+suffix),("control","https://s3c-control.invalid")]:
            con=http.client.HTTPSConnection(host, timeout=6)
            try:
                con.request("OPTIONS",path+"/__objects/cors-"+uuid.uuid4().hex,headers={"Origin":origin,"Access-Control-Request-Method":"PUT","Access-Control-Request-Headers":"content-type,"+marker})
                r=con.getresponse()
                def fields(name):return set(x.strip().lower() for x in r.getheader("Access-Control-"+name,"").split(","))
                report(label,tag,r.status,"origin",r.getheader("Access-Control-Allow-Origin") in (origin,"*"),"PUT","put" in fields("Allow-Methods"),"headers",{"content-type",marker}<=fields("Allow-Headers") or "*" in fields("Allow-Headers"),"etag","etag" in fields("Expose-Headers"))
            except Exception as exc:
                report(label,tag,type(exc).__name__)
            finally:con.close()
if __name__ == "__main__":
    try:
        main()
    except Exception as exc:
        raise SystemExit("HEALTH "+type(exc).__name__) from None
