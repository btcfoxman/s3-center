# 多云账号、直传和物理桶池

## 选择接入方式

在「设置 → 账号与配置 → 新增存储账号」选择 Cloudflare R2、阿里云 OSS 或腾讯云 COS。每次接入一个已有桶。快捷接入使用 Connector 2.2.1（兼容已安装的 2.2），通过管理端下载并运行安装包内的 install.ps1。已安装 2.1 的机器也需更新，原有 Chrome Profile 保留。现有 cloudflare_oauth.enabled 开关控制隔离浏览器入口。

1. 填写身份备注和可选代理，创建登录通道，使用本机专属 Chrome 登录官方控制台并完成 MFA。再次接入同账号请用「登录 / 添加 Bucket」，切换代理后会使用新 Profile。
2. R2 使用[原有的引导 Token 流程](R2-ACCOUNT-MANAGEMENT.md)。OSS 打开 RAM，COS 打开 CAM。在官方页面准备专用授权，在本机控制页核对 S3C 接收地址后导入一组引导凭据。STS 凭据同时填写安全令牌。不要提供主账号密钥。登录 Cookie 留在本机。
3. S3C 在短期会话内使用该凭据列出桶及地域。选择桶，按需填写绑定到该桶的 HTTPS 源站域名和容量上限。选择「创建桶级身份」时系统为该桶创建专用身份和策略。只有 OSS 权限的 RAM 用户可按下方说明使用已有密钥。验证桶权限并同步共享 CORS 后加入调度，存储密钥和代理加密保存。
4. 引导密钥仅从 S3C 会话清除。**仅用于引导的长期 RAM / CAM 密钥在完成、超时或放弃后请到云平台撤销。已保存为 OSS 存储凭据的密钥需保留。**不要删除本次生成的桶级身份。失败时系统尝试逆序回收本次创建的资源，如提示回收未完成或流程中断，在云端按创建时间检查 s3c- 前缀的用户、策略及密钥。

### 仅有 OSS 权限时使用已有密钥

在专属 Profile 导入专用 RAM 用户的长期 AccessKey。发现桶后，在「OSS 凭据方式」选择「使用已有 OSS 密钥」，核对桶名并确认加密保存。这个选项不创建 RAM 用户、策略或新密钥。STS 临时凭据只用于引导。自动创建失败不会自动转存引导密钥。

- 自动发现需要 [oss:ListBuckets](https://help.aliyun.com/zh/oss/developer-reference/listbuckets)。无法列桶时可通过手动凭据页面指定地域和桶。
- 检查目标桶需要 [oss:GetBucketInfo](https://help.aliyun.com/zh/oss/developer-reference/getbucketinfo)。跨域设置需要相应的 [CORS 管理权限](https://help.aliyun.com/zh/oss/developer-reference/cors-11)。业务读写权限请按实际操作限制在目标桶内。
- 选择一个桶不会改变密钥在阿里云侧的授权范围。不要保存主账号密钥或具有 RAM 管理权限的引导密钥。
- 同一会话中如收到 `ram:CreateUser` 等操作的拒绝提示，且导入的是仅授权 OSS 的长期密钥，可切换凭据方式再提交。

### 引导权限清单

| 云平台 | 枚举 | 创建及回收 |
|---|---|---|
| 阿里云 | oss:ListBuckets | ram:CreateUser、DeleteUser、CreatePolicy、DeletePolicy、AttachPolicyToUser、DetachPolicyFromUser、CreateAccessKey、DeleteAccessKey |
| 腾讯云 | cos:GetService | cam:AddUser、DeleteUser、CreatePolicy、DeletePolicy、AttachUserPolicy、DetachUserPolicy |

表内后续操作沿用对应 ram: 或 cam: 前缀。将授权范围限制到专用引导身份和云平台支持的目标资源。创建身份与策略属于高权限操作，无法授权时可选择手工接入，直接提供单桶凭据。业务 Bearer Token 与这些云密钥分别管理。参考[阿里云 RAM](https://help.aliyun.com/zh/ram/developer-reference/api-ram-2015-05-01-createaccesskey/)和[腾讯云 CAM](https://cloud.tencent.com/document/product/598/33155)。

## YAML 示例

将以下项合并到现有配置。密钥通过服务端 Secret 注入。OSS 填主账号 UID，COS 桶名包含 APPID。容量单位为字节，0 表示不限额。配置自定义域名前请在厂商侧绑定桶、证书和 DNS，确保源站支持 PUT、GET、HEAD、DELETE 及分片操作。受默认公网域名限制的 OSS 桶必须使用可用的自定义域名。

```yaml
backends:
  - name: hangzhou-media
    provider: aliyun_oss
    account_id: "1234567890123456"
    region: cn-hangzhou
    bucket: example-media
    custom_domain: https://media.example.com
    access_key_id: "${OSS_ACCESS_KEY_ID}"
    secret_access_key: "${OSS_ACCESS_KEY_SECRET}"
    quota_bytes: 107374182400
  - name: guangzhou-files
    provider: tencent_cos
    region: ap-guangzhou
    bucket: example-files-1250000000
    access_key_id: "${COS_SECRET_ID}"
    secret_access_key: "${COS_SECRET_KEY}"

direct_upload:
  pools:
    - id: media
      name: 指定媒体桶
      backends: [hangzhou-media, guangzhou-files]
    - id: china
      name: OSS 与 COS
      providers: [aliyun_oss, tencent_cos]
  tokens:
    - name: media-app
      token: "${S3_CENTER_MEDIA_TOKEN}"
      scopes: ["uploads:write", "uploads:read", "objects:read", "objects:list"]
      buckets: [assets]
      prefixes: ["media/"]
      pools: [media]
```

## 桶池与跨域规则

- 预置池为 `r2-only`、`oss-only`、`cos-only`、`oss-cos`、`all-clouds`。厂商池自动加入该厂商的新桶，固定池绑定唯一 Backend 名称，请勿把已有 Backend 名称重用于其他物理桶。YAML 定义的池在后台只读，后台新增的池和 Token 编辑即时生效。被引用的池不可删除。
- 多个池取并集。Scope、逻辑 Bucket、前缀和桶池必须同时满足。历史未指定池的凭据保持原有 R2 和通用 S3 范围。新建 Token 需要选择至少一个池，显式的空列表 `pools: []` 无效。旧版会话没有归属信息，原未绑池的 Token 可在原权限内继续查询、幂等重试、续传或完成上传。旧会话结束前不要为该 Token 改绑桶池。升级后新建的会话会绑定发起 Token。已签发的 URL 可持续至原到期时间。
- 新上传仅在池内按现有容量策略调度，暂停写入不影响历史读取。空池或无容量返回 507，共享规则待验证返回 503。改池不会迁移文件。其他池已占用的同名 Key 不能覆盖。
- Cloudflare R2 首次接入后，账号级管理凭据与桶级密钥分开加密保存。旧账号请在「设置 → 账号与配置 → 补充管理授权」选择已接入的桶。日常设置复用管理授权，新增桶仍需原 Profile。详见 [R2 账号管理](R2-ACCOUNT-MANAGEMENT.md)。
- 在「桶 CORS」选择所有桶、单一厂商或单桶。全局规则与厂商规则合并后同步，保留本地规则。旧全局 PUT 规则如果明确允许 x-amz-meta-upload-id，同步到 OSS 或 COS 时会补上对应的上传标记头。为浏览器配置可信 Origin、所需 PUT/GET/HEAD、Content-Type、x-amz-meta-upload-id、x-oss-meta-upload-id、x-cos-meta-upload-id 以及响应头 ETag。按返回的签名请求核对其他必要 Header。不要在前端暴露长期 Token。
- 在「设置 → 桶 CORS」中点击规则旁的「复制到…」，选择其他单桶、厂商或所有桶。可先调整副本，跨厂商直传可按提示补齐上传头。点击「确认复制」后只向目标追加规则，目标已有相同规则时会跳过。源规则不变，规则 ID 和管理凭据不会随之复制。只读快照可用作来源，目标单桶需要可写权限。共享规则的保存与各桶的同步分开显示。
- 接入真实业务前，使用独立测试桶和测试 Token 验证小文件 PUT、分片、完成、跨域读取、续签、删除和拒绝跨池覆盖。失败时暂停对应账号的新写入，保留读取、清理及回滚能力。
