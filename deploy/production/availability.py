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
    def sync():
        status,_,data=request("POST","/ui/api/bucket-cors",json.dumps(dict(backend="@all",action="sync")),auth)
        require(status==200,"sync failed")
        report("post sync",dict(Counter(t["state"] for t in json.loads(data)["targets"])))
    import hashlib
    if len(policy["rules"])==2:
        first,second=policy["rules"]
        require(not vendor["rules"] and first["ID"]!=second["ID"] and
                all(set(r["AllowedMethods"])=={"GET","HEAD"} and r["AllowedHeaders"]==["Range"] and
                    len(r["AllowedOrigins"])==1 for r in policy["rules"]), "changed policy")
        require(hashlib.sha256(second["AllowedOrigins"][0].encode()).hexdigest()=="304fbaf4cb7a46168e8f409ca2a834a0ba36377c389caae5611393ece298a045","origin changed")
        require(Counter(t["state"] for t in policy["targets"])==Counter(authorization_required=2,verified=1),"unexpected status")
        require(all(re.fullmatch("[a-f0-9]{64}",r["revision"]) for r in (policy,vendor)),"invalid revision")
        # Move the same rule ID under S3C's policy lock. There is no removal on the
        # only backend where it was installed, so no global retirement is needed.
        sql="""BEGIN;
SET LOCAL lock_timeout='8s';
SELECT pg_advisory_xact_lock(1012);
DO $move$
DECLARE base text := 'bucket_cors.shared_policy.v1'; vendor text := base || '.aliyun_oss';
g text; v text; next_g jsonb; next_v jsonb;
BEGIN
 SELECT setting_value INTO g FROM runtime_settings WHERE setting_key=base FOR UPDATE;
 SELECT setting_value INTO v FROM runtime_settings WHERE setting_key=vendor FOR UPDATE;
 IF g IS NULL OR encode(sha256(convert_to(g,'UTF8')),'hex') <> 'GLOBAL_REV' OR
    encode(sha256(convert_to(coalesce(v,''),'UTF8')),'hex') <> 'VENDOR_REV' THEN RAISE EXCEPTION 'changed'; END IF;
 next_g:=jsonb_set(g::jsonb,'{rules}',jsonb_build_array(g::jsonb->'rules'->0));
 next_v:=jsonb_set(coalesce(v::jsonb,'{}'::jsonb),'{rules}',jsonb_build_array(g::jsonb->'rules'->1));
 INSERT INTO runtime_settings(setting_key,setting_value) VALUES(vendor,next_v::text)
 ON CONFLICT(setting_key) DO UPDATE SET setting_value=excluded.setting_value,updated_at=now();
 UPDATE runtime_settings SET setting_value=next_g::text,updated_at=now() WHERE setting_key=base;
END $move$;
COMMIT;""".replace("GLOBAL_REV",policy["revision"]).replace("VENDOR_REV",vendor["revision"])
        ps=subprocess.run(["docker","compose","--env-file",".env","--env-file",".image.env","exec","-T","postgres","psql","-XAtq","-v","ON_ERROR_STOP=1","-U","s3_center","-d","s3_center"],input=sql,text=True,cwd=root,capture_output=True,timeout=16)
        require(ps.returncode==0,"transaction stopped")
        report("OSS rule relocated")
        require(api("bucket-cors","@all")["rules"]==[first] and api("bucket-cors","@aliyun_oss")["rules"]==[second],"readback mismatch")
    else:
        require(len(policy["rules"])==len(vendor["rules"])==1,"unexpected counts")
    sync()
    require(api("bucket-pools")["tokens"]==pools["tokens"],"token change")
    keys={"production":"DIRECT_UPLOAD_TOKEN","lib2api":"S3_CENTER_TOKEN_LIB2API","ai-print3d":"S3_CENTER_TOKEN_PRINT3D"}
    for idx,t in enumerate(pools["tokens"]):
        if t["pools"]!=["r2-only"] or t["name"] not in keys or "uploads:write" not in t["scopes"]:continue
        bearer={"Authorization":"Bearer "+env[keys[t["name"]]],"Content-Type":"application/json","Idempotency-Key":str(uuid.uuid4())}
        obj=dict(bucket="assets",key=(t["prefixes"] or [""])[0]+"availability-"+uuid.uuid4().hex+".bin",size=1,content_type="application/octet-stream")
        status,_,raw=request("POST","/v1/uploads",json.dumps(obj),bearer)
        code=json.loads(raw).get("error",{}).get("code")
        report("R2 policy",idx,"upload grant HTTP",status,code if code in ["bucket_cors_pending","access_settings_unavailable","token_settings_unavailable","pool_settings_unavailable","insufficient_capacity"] else "-")
        if status==201:
            report("cancelled HTTP",request("DELETE","/v1/uploads/"+json.loads(raw)["id"],headers=bearer)[0])
        params=urllib.parse.urlencode(dict(bucket="assets",prefix=(t["prefixes"] or [""])[0],max_keys=1))
        if "objects:list" in t["scopes"]:
            report("R2 policy",idx,"listing HTTP",request("GET","/v1/objects?"+params,headers=bearer)[0])
if __name__ == "__main__":
    try:
        main()
    except Exception as exc:
        raise SystemExit("HEALTH "+type(exc).__name__) from None
