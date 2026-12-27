# S3 Center 索引模式第三方接入 API

版本：`v1`

生产控制端点：`https://s3-api.aiid.qzz.io`

逻辑 Bucket：`assets`

本文是第三方系统接入 S3 Center **索引模式**的公开契约。索引模式下，S3 Center 只负责身份验证、逻辑目录、R2、OSS、COS 或其他 S3 存储选址、容量预留和限时授权；文件内容始终由调用方直接上传到、下载自实际的上游 R2、OSS、COS 或其他 S3 存储。

机器可读定义见 [`index-mode-openapi.yaml`](index-mode-openapi.yaml)。

## 1. 接入参数

第三方只需要以下配置：

| 配置 | 值或来源 | 用途 |
|---|---|---|
| Control API Base URL | `https://s3-api.aiid.qzz.io` | 创建授权、查询索引、提交上传 |
| Bearer Token | 由 S3 Center 管理员分配 | 鉴权及 Bucket/前缀隔离 |
| Logical Bucket | `assets` | 逻辑命名空间 |
| Object Prefix | 由管理员分配，例如 `partners/acme/` | 该调用方可操作的键前缀 |

索引模式没有提供给客户端填写的 S3 `Region`、`Access Key ID`、`Secret Access Key`、`Path-Style` 或“公开访问基址”。这些是标准 S3 代理模式的参数；在零数据代理模式下使用固定 S3 Endpoint 无法把同一个 SigV4 请求无损改签并分发到多个 R2 Account。

所有控制请求使用：

```http
Authorization: Bearer <S3_CENTER_TOKEN>
Content-Type: application/json
```

Token 应只保存在服务端或可信客户端。不要把长期 Bearer Token 写入公开网页、桌面安装包或移动端包中。

### 1.1 管理员为第三方签发 Token

物理存储范围由管理员在「桶池管理」和「Bearer Token」中维护。详见[多云账号、授权与桶池](MULTICLOUD.md)。客户端继续提交逻辑 Bucket 和 Key。禁止把云厂商、物理桶、域名或池 ID 加入业务请求。返回的 URL、签名参数及 Header 随厂商而变，必须原样使用，不得替换域名。

只有当前 Token 有权访问的物理副本可以列出、读取和续签。覆盖或删除需要所有现有副本都在授权范围内。将 Token 换池不会搬迁对象。升级后新建的上传会话绑定发起 Token，同一个幂等键在不同 Token 下相互独立。升级前的会话沿用旧权限，仅未绑池的原有 Token 可在原权限范围内继续操作。

每个第三方使用独立 Token，并在服务端配置中限制逻辑 Bucket、对象前缀和最小权限：

```yaml
direct_upload:
  tokens:
    - name: partner-acme
      token: "${S3_CENTER_TOKEN_ACME}"
      scopes: ["uploads:write", "uploads:read", "objects:read", "objects:list", "objects:delete"]
      buckets: ["assets"]
      pools: ["r2-only"]
      prefixes: ["partners/acme/"]
```

只读系统可只分配 `objects:read`、`objects:list`；无需删除时不要分配 `objects:delete`。真实 Token 只写入服务器 Secret/`.env`，不能提交到 Git。直接修改 YAML 时需要重启服务。管理员也可在「设置 → Bearer Token」新增、编辑或删除凭据；弹窗中的改动保存在数据库，下一次控制 API 请求即生效。仅改权限时密钥可留空，已签发的上游 URL 按原有效期到期。

管理员在「设置 → Bearer Token」选择凭据后，密钥栏显示首尾各四位。点击「复制原值」会将当前密钥写入剪贴板。填写或生成新密钥后，按钮改为「复制新值」，只有保存才会轮换密钥。清空输入可保留原值。请在受信任的设备上通过 HTTPS 使用此功能。

配置文件提供的密钥可从当前配置读取。启用托管后端后，新建或轮换的密钥还会用托管主密钥加密保存，鉴权仍使用摘要。请妥善备份主密钥。仅有摘要的旧密钥无法直接复制，原有授权仍然有效。管理员复制密钥时会产生审计记录，记录中不包含密钥原值。

## 2. 数据路径

```text
第三方系统 ──小型 JSON 控制请求──> S3 Center ──索引/配额──> PostgreSQL
     │                                  │
     │                                  └─ HEAD / DELETE / Multipart finalize
     │
     └──────── 文件字节 PUT / GET ───────────────────────> 实际 R2、OSS、COS 或其他 S3 存储
```

- 上传响应里的 `upload.url`、下载响应里的 `request.url` 是上游真实预签名 URL，域名可能因对象所在的 R2 Account/S3 Provider 而不同。
- 对象内容不会经过 `s3-api.aiid.qzz.io`，S3 Center 不保存 R2 副本或缓存。
- S3 Center 仍会发起不包含对象响应体的控制调用，例如 `HEAD` 校验、`DELETE`、创建/完成 Multipart。
- URL 仅在响应的 `expires_at` 前有效，不能当作永久公开链接保存。每次访问前重新申请即可。

## 3. 单文件上传（不超过 256 MiB）

### 3.1 创建并预留容量

```http
POST /v1/uploads
Authorization: Bearer <token>
Content-Type: application/json
Idempotency-Key: <UUID>

{
  "bucket": "assets",
  "key": "partners/acme/2026/report.pdf",
  "size": 482913,
  "content_type": "application/pdf"
}
```

`size` 必须是最终对象的精确字节数。`Idempotency-Key` 必填；同一业务上传重试时必须复用原值，不同文件必须使用新值。

成功返回 `201`：

```json
{
  "id": "du_4a6d...",
  "status": "url_issued",
  "declared_bytes": 482913,
  "expires_at": "2026-09-01T15:10:00Z",
  "upload": {
    "method": "PUT",
    "url": "https://<account>.r2.cloudflarestorage.com/<bucket>/__objects/du_4a6d....pdf?...",
    "headers": {
      "Content-Type": ["application/pdf"],
      "X-Amz-Meta-Upload-Id": ["du_4a6d..."]
    },
    "expires_at": "2026-09-01T15:10:00Z"
  }
}
```

### 3.2 直接 PUT 到上游

严格使用响应中的 `method`、`url` 和全部 `headers`；不能修改 URL、Host、查询参数或已签名 Header。

```bash
curl --fail-with-body -X PUT '<upload.url>' \
  -H 'Content-Type: application/pdf' \
  -H 'X-Amz-Meta-Upload-Id: du_4a6d...' \
  --data-binary @report.pdf
```

上游返回 2xx 后，文件字节已经在实际 R2、OSS、COS 或其他 S3 存储，但逻辑目录尚未生效。

### 3.3 提交逻辑索引

```http
POST /v1/uploads/{id}/complete
Authorization: Bearer <token>
```

S3 Center 会 `HEAD` 上游对象，验证字节数、Content-Type 与会话标记后，原子提交索引和配额。成功返回 `200`：

```json
{
  "id": "du_4a6d...",
  "status": "committed",
  "logical_key": "assets/partners/acme/2026/report.pdf",
  "declared_bytes": 482913,
  "expires_at": "2026-09-01T15:10:00Z"
}
```

提交超时可安全重试。放弃未提交上传可调用 `DELETE /v1/uploads/{id}`。

## 4. 大文件原生 Multipart 上传

当前最大声明对象为 5 TiB、最多 10,000 个 Part。建议采用 8–64 MiB 的固定分片，最后一片可小于 5 MiB。

### 4.1 创建 Multipart

```http
POST /v1/multipart
Authorization: Bearer <token>
Content-Type: application/json
Idempotency-Key: <UUID>

{
  "bucket": "assets",
  "key": "partners/acme/videos/demo.mp4",
  "size": 734003200,
  "content_type": "video/mp4"
}
```

返回 `201`，其中 `id` 是 S3 Center 会话 ID。上游 Multipart Upload ID 不会暴露。

### 4.2 为每个 Part 申请 URL 并直传

```http
POST /v1/multipart/{id}/parts/presign
Authorization: Bearer <token>
Content-Type: application/json

{"part_number": 1}
```

成功返回：

```json
{
  "part_number": 1,
  "request": {
    "method": "PUT",
    "url": "https://<actual-upstream>/...?partNumber=1&...",
    "headers": {},
    "expires_at": "2026-09-01T15:10:00Z"
  }
}
```

调用方直接 PUT 该 Part，并保存上游响应头 `ETag`（包括其实际值，提交时原样回传）。Part 可并行、可覆盖重传；完成清单必须按 `part_number` 严格升序且不能重复。

### 4.3 完成 Multipart

```http
POST /v1/multipart/{id}/complete
Authorization: Bearer <token>
Content-Type: application/json

{
  "parts": [
    {"part_number": 1, "etag": "\"etag-part-1\""},
    {"part_number": 2, "etag": "\"etag-part-2\""}
  ]
}
```

S3 Center 请求上游组装后再执行 `HEAD`，仅当最终大小等于创建时的 `size` 才提交索引。完成请求超时可原样重试。放弃时调用：

```http
DELETE /v1/multipart/{id}/abort
Authorization: Bearer <token>
```

## 5. 查询逻辑索引

```http
GET /v1/objects?bucket=assets&prefix=partners/acme/&max_keys=100&start_after=<last-key>
Authorization: Bearer <token>
```

返回来自 S3 Center 数据库的逻辑目录，不扫描上游、不读取文件内容：

```json
{
  "bucket": "assets",
  "prefix": "partners/acme/",
  "objects": [
    {
      "key": "partners/acme/2026/report.pdf",
      "size_bytes": 482913,
      "updated_at": "2026-09-01T12:03:12Z"
    }
  ],
  "is_truncated": false,
  "next_start_after": ""
}
```

`max_keys` 范围为 1–1000。若 Token 限制了前缀，查询的 `prefix` 也必须位于该授权前缀之下。

## 6. 直接访问文件

### 6.1 申请 GET 或 HEAD

```http
POST /v1/objects/presign
Authorization: Bearer <token>
Content-Type: application/json

{
  "bucket": "assets",
  "key": "partners/acme/2026/report.pdf",
  "method": "GET"
}
```

`method` 只能是 `GET` 或 `HEAD`。`expires_seconds` 省略或为 `0` 时使用管理员当前设置；本生产环境当前设置为 **12 小时（43,200 秒）**。产品在未配置时的默认值是 **3 小时**，管理员可在管理端的“临时链接”弹窗中设置 1–168 个整小时，保存后立即影响新签发链接且重启后保留。

调用方可填写更小的正整数主动缩短单次授权，例如 `expires_seconds: 1800` 表示 30 分钟。显式值不能超过管理员当前设置，即使 OpenAPI 允许的协议绝对上限为 604,800 秒（7 天）；超过时返回 `400`。已经签发的 URL 不会因管理员修改设置而改变或提前失效，准确截止时间始终以响应中的 `request.expires_at` 为准。

返回 `200`：

```json
{
  "bucket": "assets",
  "key": "partners/acme/2026/report.pdf",
  "size_bytes": 482913,
  "request": {
    "method": "GET",
    "url": "https://<actual-upstream>/__objects/du_4a6d....pdf?...",
    "headers": {},
    "expires_at": "2026-09-01T15:08:12Z"
  }
}
```

调用方随后直接请求 `request.url`：

```bash
curl --fail-with-body -X GET '<request.url>' -o report.pdf
```

这个 URL 就是本次临时访问链接。它对应索引中实际保存该对象的某个 R2、OSS、COS 或其他 S3 存储，不经过 S3 Center。它不是固定公开链接，过期后需重新申请。

### 6.2 删除

```http
POST /v1/objects/delete
Authorization: Bearer <token>
Content-Type: application/json

{"bucket":"assets","key":"partners/acme/2026/report.pdf"}
```

成功返回 `204`。S3 Center 协调删除实际上游对象和逻辑索引；删除没有对象响应体，因此仍属于控制平面操作。

管理员还可以在管理端为逻辑 Bucket 或目录启用小时级自动清理。它以索引 `created_at` 为基准，每 5 分钟扫描一次，并复用相同的上游删除、额度释放和失败重试链路。调用方无需改造，但必须将自动清理时间视为对象最长保留期；对象删除后，尚未到期的预签名 URL 也会因上游对象不存在而返回 `404`。

### 6.3 管理员按目录删除

第三方 Bearer Token 只能按对象删除，避免一个业务调用误删整棵目录。管理员可以在管理端对象浏览器选择 **删除目录**，或使用 Admin API：

```bash
curl -X DELETE \
  -H "X-Admin-Token: $ADMIN_API_TOKEN" \
  "https://s3-api.aiid.qzz.io/admin/api/objects?prefix=assets/partners/acme/2026/"
```

目录删除以逻辑 Key 前缀为范围。S3 Center 从索引定位每个对象的实际 R2、OSS、COS 或其他 S3 存储和物理 Key，通过各账号配置的代理调用上游删除 API，并同步释放索引额度；临时失败的物理副本会进入 Cleanup Queue 重试。文件内容不会先下载到 S3 Center。

## 7. 服务端调用示例

### JavaScript / TypeScript

```javascript
const control = "https://s3-api.aiid.qzz.io";
const auth = {Authorization: `Bearer ${process.env.S3_CENTER_TOKEN}`};

async function download(bucket, key) {
  const grant = await fetch(`${control}/v1/objects/presign`, {
    method: "POST",
    headers: {...auth, "Content-Type": "application/json"},
    body: JSON.stringify({bucket, key, method: "GET"}),
  });
  if (!grant.ok) throw new Error(await grant.text());
  const {request} = await grant.json();
  const objectResponse = await fetch(request.url, {
    method: request.method,
    headers: request.headers,
  });
  if (!objectResponse.ok) throw new Error(`upstream HTTP ${objectResponse.status}`);
  return objectResponse;
}
```

### Python

```python
import os
import requests

CONTROL = "https://s3-api.aiid.qzz.io"
AUTH = {"Authorization": f"Bearer {os.environ['S3_CENTER_TOKEN']}"}

grant = requests.post(
    f"{CONTROL}/v1/objects/presign",
    headers=AUTH,
    json={"bucket": "assets", "key": "partners/acme/2026/report.pdf",
          "method": "GET"},
)
grant.raise_for_status()
request = grant.json()["request"]

with requests.request(request["method"], request["url"],
                      headers=request.get("headers", {}), stream=True) as source:
    source.raise_for_status()
    with open("report.pdf", "wb") as target:
        for chunk in source.iter_content(1024 * 1024):
            target.write(chunk)
```

## 8. 浏览器和 CORS

浏览器从预签名 URL 直传或下载时，请管理员在每个可选的上游 Bucket 配置相同的 CORS 策略。单文件上传至少允许 `PUT`、签名响应返回的 Header，并暴露 Multipart 所需的 `ETag`：

```json
[
  {
    "AllowedOrigins": ["https://app.example.com"],
    "AllowedMethods": ["GET", "HEAD", "PUT"],
    "AllowedHeaders": ["Content-Type", "x-amz-meta-upload-id"],
    "ExposeHeaders": ["ETag"],
    "MaxAgeSeconds": 3600
  }
]
```

管理员可在「设置 → 桶 CORS → 所有桶（含后续新增）」维护共享规则，并查看每个物理桶的核验结果。规则更新会合并到已接入的桶，后台每五分钟重试未完成的同步。新桶通过管理页接入时先同步再加入调度。已接入桶的 CORS 同步状态不影响申请直传或分片上传地址。分配仍受 Token 权限、桶池、暂停状态、文件大小和配额限制。浏览器直传前应确认目标来源、方法和请求头已在实际桶生效。

若某个 R2 桶显示「待账号授权」，在「账号与配置」对该账号点「登录 / 添加 Bucket」并选择已接入的桶，即可用本次授权同步该账号的全部已接入桶。选择已有桶会复用原后端。物理桶下仍可独立维护站点专用规则。

第三方网页不应直接持有长期 S3 Center Token。推荐由第三方自己的后端调用控制 API，再把短时上游请求转交给已登录的浏览器。因为对象可能分布在多个 Account/Bucket，CORS 必须在所有可选上游上保持一致。

## 9. 错误、重试和安全约定

错误统一为：

```json
{"error":{"code":"object_not_found","message":"..."}}
```

| HTTP | 常见 `code` | 处理建议 |
|---|---|---|
| 400 | `invalid_request` | 修正字段、Part 清单或过期时间 |
| 401 | `unauthorized` | Token 缺失、错误或无所需 scope |
| 403 | `resource_forbidden` | 逻辑 Bucket、前缀或物理桶不在授权范围 |
| 404 | `object_not_found` / `session_not_found` | 逻辑对象或会话不存在 |
| 409 | `session_conflict` | 大小不符、状态冲突；查询会话后决定重试或重建 |
| 410 | `session_expired` | 使用新的 Idempotency-Key 创建上传 |
| 507 | `insufficient_capacity` | 授权池中的所有额度组均不可写（包括账号被管理员暂停），稍后重试或联系管理员恢复/扩容 |

- 控制 API 的 5xx、网络断开可以指数退避重试；创建上传必须复用同一个 `Idempotency-Key`。
- 上游预签名请求失败时，不要把带签名的完整 URL 写入日志；它在过期前等同临时凭据。
- 不要向上游请求附加未在响应中要求的 `x-amz-*` Header。
- 逻辑 Key 不应包含 `..`，也不要以 `/` 开头。
- 管理员应为每个第三方签发独立 Token，并限制 `scopes`、`buckets` 和 `prefixes`，以便独立轮换与吊销。

## 10. 不支持的标准 S3 行为

索引模式不提供固定 S3 Endpoint，因此 AWS CLI、rclone、boto3、AWS SDK `S3Client` 等不能仅靠填写 Endpoint 直接使用。第三方必须实现本文的两阶段控制流程，或使用后续提供的适配器。

当前控制 API 不实现 Bucket 创建/删除、Bucket Policy、ACL、Versioning、对象复制、永久公共 URL，也不向调用方暴露上游 R2 凭据。若业务必须使用完全不改造的标准 S3 客户端，只能启用 S3 Center 数据代理模式；该模式的数据流量会经过 S3 Center，与本部署目标不同。
