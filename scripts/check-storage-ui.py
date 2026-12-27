"""Exercise the embedded admin UI in a clean browser with fixture-only APIs."""
import os
from pathlib import Path
from urllib.parse import urlparse

from playwright.sync_api import sync_playwright

static = Path("internal/transport/ui/static").resolve()
fixture = Path(os.environ["S3C_TEST_DASHBOARD"])
catalog = {
    "revision": "test", "tokens": [], "readonly": {"oss-only": True},
    "pools": {"oss-only": {"id": "oss-only", "name": "OSS", "providers": ["aliyun_oss"]}},
    "backends": [{"provider": "aliyun_oss", "bucket": "media", "name": "test-oss", "custom_domain": "https://wrong.example.org"}],
}
writes = []
cors_rules = {
    "test-oss":[{"AllowedOrigins":["https://web.example.org"], "AllowedMethods":["GET","HEAD","PUT"],
                 "AllowedHeaders":["Content-Type","x-oss-meta-upload-id"], "ExposeHeaders":["ETag"], "MaxAgeSeconds":600}],
    "test-r2":[{"ID":"snapshot-ID", "AllowedOrigins":["https://preview.example.org"],"AllowedMethods":["HEAD"]}],
}
cors_writes = []


def respond(route):
    req = route.request
    path = urlparse(req.url).path
    if path == "/ui/":
        return route.fulfill(path=fixture, content_type="text/html; charset=utf-8")
    if path.startswith("/ui/static/"):
        file = static / Path(path).name
        if file.is_file():
            return route.fulfill(path=file)
    if req.method == "POST":
        writes.append(req.post_data_json)
    if path.endswith("/cloudflare-onboarding/start") and req.post_data_json["provider"] == "cloudflare_r2":
        return route.fulfill(json={"session": {"id":"r2-session","profile_id":"cf-test","proxy":"direct","expires_at":"2035-01-01T00:00:00Z"}})
    if path.endswith("/cloudflare-onboarding/status") and urlparse(req.url).query == "id=r2-session":
        return route.fulfill(json={"session":{"status":"authorized","accounts":[
            {"name":"Existing","id":"a"*32,"buckets":[{"name":"new-bucket"},{"name":"existing"}]}]}})
    if path.endswith("/cloudflare-onboarding/start"):
        return route.fulfill(json={"session": {"id":"oss-session","profile_id":"oss-test","proxy":"direct","expires_at":"2035-01-01T00:00:00Z"}})
    if path.endswith("/cloudflare-onboarding/status"):
        return route.fulfill(json={"session":{"status":"authorized","can_store_oss_key":True,
            "accounts":[{"name":"Fixture","id":"oss-12345678","buckets":[{"name":"images","location":"cn-hangzhou"}]}]}})
    if path.endswith("/cloudflare-onboarding/complete"):
        return route.fulfill(json={"ok":True})
    if path.endswith("/bucket-pools"):
        return route.fulfill(json=catalog)
    if path.endswith("/presign-settings"):
        return route.fulfill(json={"access_url_expiration_hours":12})
    if path.endswith("/token-settings"):
        return route.fulfill(json={"revision": "test", "buckets": ["assets"], "can_store_secret": True,
            "secret_hints":{"client":"demo••••••••1234"},
            "tokens":[{"name":"client","pools":["oss-only"],"buckets":["assets"],"scopes":["objects:list"]},
                      {"name":"legacy","pools":["oss-only"]}]})
    if path.endswith("/token-secret"):
        assert req.method == "POST" and req.post_data_json == {"name":"client","revision":"test"}
        return route.fulfill(json={"secret":"demo-clipboard-test-value-1234"})
    if path.endswith("/oss-native-endpoint"):
        return route.fulfill(status=204)
    if path.endswith("/bucket-cors"):
        if req.method == "GET":
            return route.fulfill(json={"shared": True, "backends": catalog["backends"] + [
                {"name":"test-r2","bucket":"secondary","provider":"cloudflare_r2"}]})
        data = req.post_data_json
        target = data["backend"]
        shared = target.startswith("@")
        rules = cors_rules.setdefault(target, [])
        if target == "test-r2" and data.get("cloudflare_token") != "fixture-target":
            assert data["action"] == "read"
            return route.fulfill(json={"source":"snapshot","rules":rules})
        if data["action"] == "create":
            assert data["revision"] == "rev-" + target
            assert not data["rule"].get("ID")
            assert data.get("cloudflare_token") == ("fixture-target" if target=="test-r2" else "")
            cors_writes.append(data)
            rules.append(dict(data["rule"],ID="shared-new" if shared else None))
            if not shared:
                return route.fulfill(status=204)
        else:
            assert data["action"] == "read"
        return route.fulfill(json={"source":"shared" if shared else "live", "rules":rules,
                                   "revision":"rev-"+target, "targets":[]})
    return route.fulfill(json={})


with sync_playwright() as pw:
    browser = pw.chromium.launch(channel=os.getenv("S3C_BROWSER") or None)
    page = browser.new_page()
    errors = []
    page.on("pageerror", lambda e: errors.append(str(e)))
    page.route("**/*", respond)
    page.set_default_timeout(4000)
    page.add_init_script("""Object.defineProperty(navigator, 'clipboard', {value:{
      async write(items) { window.copied = await (await items[0].getType('text/plain')).text(); },
      async writeText(text) { window.copied = text; }
    }});""")
    page.goto("https://s3c.test/ui/")
    page.click("#storage-settings-btn")
    page.select_option("#ss-backend", "@aliyun_oss")
    assert page.is_hidden("#ss-oss-native")
    page.select_option("#ss-backend", "test-oss")
    page.once("dialog", lambda dialog: dialog.accept())
    with page.expect_response("**/oss-native-endpoint"):
        page.click("#ss-oss-native")
    page.wait_for_selector("#ss-oss-native", state="hidden")
    assert writes[-1] == {"backend":"test-oss", "expected_domain":"https://wrong.example.org", "origin":"https://web.example.org"}
    page.click(".ss-copy-rule")
    assert page.locator("#ss-copy-target option[value=test-oss]").count() == 0
    assert page.input_value("#ss-origins") == "https://web.example.org"
    page.select_option("#ss-copy-target", "@all")
    assert page.is_visible("#ss-copy-markers")
    page.click("#ss-copy-cancel")
    assert not cors_writes
    page.click(".ss-copy-rule")
    page.select_option("#ss-copy-target", "@aliyun_oss")
    assert page.is_hidden("#ss-copy-markers")
    assert "media" in page.inner_text("#ss-copy-scope") and "secondary" not in page.inner_text("#ss-copy-scope")
    page.click("#ss-cors-save")
    page.wait_for_selector("#ss-cors-form",state="hidden")
    assert page.input_value("#ss-backend") == "@aliyun_oss"
    assert len(cors_writes) == 1 and cors_writes[0]["rule"] == cors_rules["test-oss"][0]
    page.click(".ss-copy-rule")
    page.select_option("#ss-copy-target", "test-oss")
    page.fill("#ss-headers", "X-Oss-Meta-Upload-Id, content-type")
    page.click("#ss-cors-save")
    page.wait_for_function("document.querySelector('#ss-status').textContent.includes('未重复添加')")
    assert len(cors_writes) == 1
    page.select_option("#ss-copy-target", "test-r2")
    page.click("#ss-copy-add-headers")
    assert "x-amz-meta-upload-id" in page.input_value("#ss-headers")
    page.click("#ss-cors-save")
    page.wait_for_function("document.querySelector('#ss-status').textContent.includes('只读')")
    assert len(cors_writes) == 1
    page.fill("#ss-copy-credential","fixture-target")
    page.click("#ss-cors-save")
    page.wait_for_selector("#ss-cors-form",state="hidden")
    assert page.input_value("#ss-backend") == "test-r2" and len(cors_writes) == 2
    assert page.input_value("#ss-copy-credential") == ""
    page.locator(".ss-copy-rule").first.click()
    page.select_option("#ss-copy-target", "@all")
    page.click("#ss-cors-save")
    page.wait_for_selector("#ss-cors-form",state="hidden")
    assert len(cors_writes) == 3 and cors_writes[-1]["backend"] == "@all"
    assert page.input_value("#ss-cf-token") == ""
    assert len(cors_rules["test-oss"]) == len(cors_rules["@aliyun_oss"]) == 1
    page.select_option("#ss-backend","test-r2")
    page.locator(".ss-copy-rule").first.click()
    page.select_option("#ss-copy-target","@tencent_cos")
    assert "快照" in page.inner_text("#ss-copy-scope")
    page.fill("#ss-origins", "https://edited.example.org")
    page.click("#ss-cors-save")
    page.wait_for_selector("#ss-cors-form",state="hidden")
    assert cors_writes[-1]["rule"]["AllowedOrigins"] == ["https://edited.example.org"]
    assert cors_rules["test-r2"][0]["AllowedOrigins"] == ["https://preview.example.org"]
    page.click("#ss-pool-tab")
    page.click("#pool-add")
    page.fill("#pool-id", "private")
    page.fill("#pool-name", "Private")
    page.select_option("#pool-mode", "backends")
    page.check("#pool-members input")
    assert "media" in page.inner_text("#pool-preview")
    page.click("#pool-actions button[type=submit]")
    page.click("#ss-token-tab")
    assert writes[-1]["pool"]["backends"] == ["test-oss"]
    page.locator("#ss-token-list button").last.click()
    assert page.is_disabled("#ss-copy")
    page.locator("#ss-token-list button").first.click()
    assert page.get_attribute("#ss-secret", "placeholder") == "demo••••••••1234"
    assert page.input_value("#ss-secret") == "" and "demo-clipboard" not in page.content()
    page.click("#ss-copy")
    page.wait_for_function("window.copied === 'demo-clipboard-test-value-1234'")
    assert page.input_value("#ss-secret") == "" and "demo-clipboard" not in page.content()
    page.fill("#ss-secret", "new-draft")
    assert page.inner_text("#ss-copy") == "复制新值"
    page.click("#ss-copy")
    page.wait_for_function("window.copied === 'new-draft'")
    page.fill("#ss-secret", "")
    assert page.inner_text("#ss-copy") == "复制原值"
    page.click("#ss-token-new")
    page.fill("#ss-name", "example")
    page.click("#ss-generate")
    page.locator("#ss-scopes input").first.check()
    page.check("#ss-token-pools input")
    assert "media" in page.inner_text("#ss-token-preview")
    page.click("#ss-token-form button[type=submit]")
    page.click("#ss-general-tab")
    assert writes[-1]["policy"]["pools"] == ["oss-only"]
    assert "已保存 R2 管理凭据" in page.inner_text("#ss-general")
    page.get_by_role("button", name="补充管理授权").click()
    assert page.is_disabled("#cloud-provider")
    assert page.input_value("#oauth-existing-account") == "a"*32
    page.click("#oauth-start")
    page.wait_for_selector("#oauth-bucket")
    assert page.input_value("#oauth-bucket") == "existing"
    assert page.inner_text("#oauth-complete") == "确认管理授权"
    page.select_option("#oauth-bucket", "new-bucket")
    assert page.inner_text("#oauth-complete") == "授权并接入新桶"
    page.click("#account-cancel")
    page.click("#account-add-btn")
    for provider in ("aliyun_oss", "tencent_cos", "cloudflare_r2"):
        page.select_option("#cloud-provider", provider)
        page.click("#manual-tab")
        assert page.is_visible("input[name=region]") == (provider != "cloudflare_r2"), (provider,errors)
        page.click("#oauth-tab")
        assert page.is_visible("#oauth-start")
    page.select_option("#cloud-provider", "aliyun_oss")
    page.fill("#oauth-identity-label", "OSS only")
    page.click("#oauth-start")
    page.wait_for_selector("#oss-mode")
    page.select_option("#oss-mode", "existing")
    count = len(writes)
    page.once("dialog", lambda dialog: dialog.dismiss())
    page.click("#oauth-complete")
    assert len(writes) == count
    page.once("dialog", lambda dialog: dialog.accept())
    with page.expect_response("**/cloudflare-onboarding/complete"):
        page.click("#oauth-complete")
    assert writes[-1]["store_oss_key"] and writes[-1]["bucket"] == "images"
    assert not errors, errors
    browser.close()
    print("Storage UI smoke test passed")
