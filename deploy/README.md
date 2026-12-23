# 部署

内网测试服务器（ADR 0003）和日后的香港 VPS 用同一套：`compose.yaml` 跑 API（`server/`）、PostGIS 和 RustFS。身份认证只来自 Polaris（[认证决策](../docs/adr/0019-polaris-sole-identity-provider.md)），山应服务本身不签发凭据。

## 启动

```sh
cd deploy
cp .env.example .env         # 填 POSTGRES_PASSWORD、S3_*、第三方凭据和 POLARIS_*；值里有空格就加引号（脚本会 source 它）
mkdir -p images && sudo chown 65532 images  # 队伍对话的图片；API 以 nonroot（65532）运行
docker compose up -d --build # 改了 server/ 之后重跑同一条
curl localhost:8080/v1/health   # {"postgis":"3.5.x","status":"ok"}
curl localhost:8080/v1/version  # {"api":"v1","minClientVersion":<MIN_CLIENT_VERSION>}
```

`POLARIS_ISSUER`、`POLARIS_AUDIENCE`、`POLARIS_CLIENT_ID` 必填；`POLARIS_WEBHOOK_SECRET` 用于 `user.deleted` 通知，生产环境必须配置。旧的 `SMS_*`、`TEST_LOGINS`、固定验证码和 Trail Echo 会话已从服务端与部署配置中移除；历史 `TEST_LOGINS` 只在一次性迁移工具里作为隔离材料使用（见 [polaris-migration.md](polaris-migration.md)）。

## 按环境登记 Polaris

每个环境（隔离测试、将来的生产）各自有一个固定 HTTPS issuer。变更 issuer 会让已签发令牌和绑定失效；一旦上线不要再改。

1. **Polaris 实例**：HTTPS 证书有效；`https://<ISSUER>/.well-known/openid-configuration` 与其中的 `jwks_uri` 从山应 API 所在主机都能直接访问（API 用 Go SDK 验签 access token，不信任请求里传来的地址）。实例打开注册（`openRegistration: true`），填好用户协议/隐私政策 URL 与 `termsVersion`，配置短信 Channel（如阿里云短信，凭据只留在 Polaris 管理端，不进山应仓库、API 或 APK）。
2. **注册山应 API**：在 Polaris 管理端或 Management API 创建 API，标识符即 `aud`，例如 `urn:trail-echo:api`；山应服务的 `POLARIS_AUDIENCE` 必须一字不差。可用 `PUT /v1/management/apis/<urlencode(audience)>`，请求体 `{"name":"山应"}`。
3. **创建原生 public Application**：类型 `public`，名称如「山应 Android」，`clientId` 如 `trail-echo-android`，`defaultApi` 指向上面的山应 API，`refreshTokens: true`，`redirectUris`/`postLogoutRedirectUris` 可为空（原生直连登录），不要设置 `requireRole`（首次登录即开通，不要求预授角色）。`loginMethods` 设为 `{"methods":["sms"],"providers":[]}`（仅 +86 短信第一因素；两步验证/绑定手机号/设密仍按 Polaris 流程）。服务端 `POLARIS_CLIENT_ID` 填该 `clientId`。
4. **Android 包名与签名指纹**：在该 Application 的 `androidApps` 登记 `com.starsdom.trail` 和发布签名证书的 SHA-256 指纹（调试构建可另登记 debug 指纹；多个指纹空格分隔或分条）。用 `keytool -list -v -keystore <keystore> -alias starsdom` 或 `apksigner verify --print-certs <apk>` 取 SHA-256，格式 `AB:CD:…`。确认 `https://<ISSUER>/.well-known/assetlinks.json` 返回该包名和指纹（Passkey/凭据关联文件）。iOS 同时登记 `appleAppIds`（`TeamID.com.starsdom.trail`）并核对 `/.well-known/apple-app-site-association`。
5. **删除通知与密钥**：同一 Application 配置 `webhookUrl: https://<API_HOST>/v1/webhooks/polaris` 与独立 `webhookSecret`（`whsec_<base64>` 或原始字节均可，与 `POLARIS_WEBHOOK_SECRET` 一致；不要与其他 Application 共用，不写入仓库、APK 或日志）。服务端只按 `(POLARIS_ISSUER, sub)` 处理验签后的 `user.deleted`，与 `DELETE /v1/me` 共用幂等清理；运维按 [polaris-migration.md](polaris-migration.md#07-删除通知运维polaris-userdeleted) 监控并处理 `webhook.failed`。
6. **网关**：`https://<API_HOST>` 反向代理到 API，必须支持 HTTPS；队伍的 WebSocket（`/v1/teams/{id}/live`）要转发 `Upgrade`，见下方 nginx 配置。`/v1/health`、`/v1/version` 和匿名地图/搜索/天气/公开轨迹接口不经 Polaris 也可用；受保护接口在 issuer/JWKS 暂时不可用时返回 503，不降级为旧认证。
7. **公开构建参数与服务端秘密分离**：APK 只嵌入公开标识 `starsApiUrl`、`polarisIssuer`、`polarisClientId`（以及 Android 包名/签名）；`POLARIS_WEBHOOK_SECRET`、迁移用 M2M client id/secret、`POLARIS_APPROVALS`、S3/天地图/和风/短信通道机密只留在服务端或迁移机环境变量。CI 从仓库变量 `POLARIS_ISSUER`、`POLARIS_CLIENT_ID` 注入，本地 `scripts/build-apk.sh` 也读取这两个变量（缺失时提示输入，绝不提示密钥）。

## 发布到内网服务器（192.168.50.51）

```sh
scripts/deploy.sh [版本号]   # 不填用 git 短哈希
```

构建镜像并推送到 `registry.starsdom.com:9443/zibyn/stars-outdoor-server`，打上版本号和 `latest` 两个标签。然后 SSH 到 `root@192.168.50.51`，在 `/opt/outdoor` 拉取该版本，重启 `db` 和 `api`，并检查 `/v1/health`。服务器用外部对象存储（`S3_ENDPOINT`），不跑 RustFS。

首次运行时，脚本会逐步引导你：登录镜像仓库、配置免密 SSH、复制 `.env` 和 `certs/`（服务器上是一个空数据库）。之后这些步骤会自动跳过。当前版本记在服务器 `.env` 的 `API_TAG`：回滚时把它改回旧版本号，再执行 `docker compose up -d api`。

接口契约在 `server/openapi.yaml`。强制旧版客户端更新：把 `.env` 里的 `MIN_CLIENT_VERSION` 调到新的 Android versionCode（从发版 tag 算：v1.2.3 → 10203，ADR 0013），再 `docker compose up -d api`。低于门槛的请求（带 `X-Client-Version`）在业务路径上收到 426 `client_outdated`，`/v1/version`、`/v1/health` 和离线功能照常；旧版 `/v1/auth/code`、`/v1/auth/login`、`/v1/auth/logout` 已删除（404/405），旧 Trail Echo 令牌访问 `/v1/me` 为 401。

### 反向代理

`outdoor.starsdom.com:9443` 是网关上的 nginx，转发到 `192.168.50.51:8080`。队伍的实时更新走 WebSocket（`/v1/teams/{id}/live`），代理必须转发 Upgrade，否则 App 只在重开时拉一次（#136）：

```nginx
map $http_upgrade $connection_upgrade { default upgrade; '' close; }   # http 块

proxy_http_version 1.1;                                               # API 的 location
proxy_set_header Upgrade $http_upgrade;
proxy_set_header Connection $connection_upgrade;
proxy_read_timeout 3600s;  # 服务端每分钟 ping 一次，nginx 默认 60 s 会断开
```

测试队友/设备：`.env` 不再有 `TEST_LOGINS`。用受控测试用户的短期 Polaris access token（约 10 分钟）配合 `scripts/fake-teammate.py` 在模拟器上测队伍（#135）：

```sh
# 令牌只经环境变量或 0600 文件传入，不放在命令行或日志里；--client-version 用测试 APK 的 versionCode。
POLARIS_ACCESS_TOKEN='<短期 token>' scripts/fake-teammate.py - --create --client-version 10204 \
  --api https://outdoor.starsdom.com:9443 --name 小李 --steps 5 --every 1
STARS_POLARIS_TOKEN_FILE=/run/secrets/test-user-token scripts/fake-teammate.py 4827 --client-version 10204
```

令牌过期或被 401 拒绝时脚本会提示重新取得；不要复用旧 token，也不要把 token 写进日志、脚本参数或仓库。公开构建只带 issuer/clientId/API 地址，不带任何服务端秘密。

## 从旧认证切换到 Polaris（08 切换顺序）

只在隔离环境演练后按同一顺序操作生产；切换期间默认短暂停写、整体切换，不做半旧半新双认证。

1. **备份数据库与媒体并试恢复**：`scripts/backup-db.sh` 生成 `deploy/backups/stars-*.dump` 并同步 `deploy/images/`（队伍对话图片、头像、同步照片）；另存一份切换前的镜像/环境变量。把备份恢复到一个临时空 PostGIS 并核对表、用户数、媒体文件存在，确认可恢复后再继续。恢复命令见下文「备份」。
2. **准备新 APK 和服务**：先发新 APK（versionCode 记为 `T`，内嵌该环境 `POLARIS_ISSUER` / `POLARIS_CLIENT_ID`），准备好新服务镜像和 `.env`（`POLARIS_*`、`POLARIS_WEBHOOK_SECRET`），但先不要放量；`MIN_CLIENT_VERSION` 暂不提高或先保持旧值，避免新包未发就被拒。
3. **冻结旧写入及长连接**：停止旧 API（或网关阻断 `/v1` 写入；最稳妥是 `docker compose stop api`），这会关闭 WebSocket、停止所有旧写入并冻结数据库快照。冻结后不要再让任何旧 App 或脚本写入；核对完成前不要启动新 API，禁止新 Polaris 主体抢先调用 `POST /v1/me` 开通账号。
4. **盘点、导入、复核（03）**：在迁移机按 [polaris-migration.md](polaris-migration.md) 注入 `DATABASE_URL`、`POLARIS_ISSUER`、`TEST_LOGINS`、`POLARIS_APPROVALS` 和临时 M2M 凭据，依次跑 `plan`、`apply`、再跑一次 `apply`（新增/改绑为 0）、`check`；`check` 必须退出 0、`loginGate="open"`，隔离项人工处置完毕。任何冲突/未映射都保持停写。
5. **撤销临时 M2M 权限**：`apply`/`check` 完成后立即清空临时 Application 的 roles、删除该 Application（或轮换 secret），从迁移机删除 `POLARIS_MANAGEMENT_CLIENT_ID` / `POLARIS_MANAGEMENT_CLIENT_SECRET`；受控归档核准清单，并从环境清除 `POLARIS_APPROVALS`。
6. **确认回调生效**：确认 Polaris Application 的 webhook URL/密钥与线上 `POLARIS_WEBHOOK_SECRET` 一致；在隔离或用受控合成主体发送一条已签名测试事件，确认 `/v1/webhooks/polaris` 返回 204、重复投递幂等、错误签名 401；监控 `webhook.failed` 告警已就绪。不要用真实用户做删除测试。
7. **核对后显式收尾**：再做一次切换后备份（非空 `.dump`），然后运行
   `POLARIS_BACKUP_FILE=/path/to/stars-YYYY-MM-DD.dump go run ./cmd/migrate-polaris finalize`（同样带核对材料）。它在一个事务里把旧手机号归档到 `polaris_legacy_phones` 并从 `users.phone` 移除、统计后删除旧 `sessions`、添加 `users_polaris_identity_required` 约束（`NOT VALID`，只约束之后的新写入）；保留 `users` 行、资料、迁移状态表和隔离的测试号。输出不含明文手机号。`finalize` 在 `check` 未通过或备份文件缺失/为空时拒绝执行且不改数据。
8. **设置 `MIN_CLIENT_VERSION` 后放量**：在 `.env` 设置 `MIN_CLIENT_VERSION=T`，启动新 API，确认 `/v1/health`、`/v1/version`，再开放网关流量并分发新 APK。旧版 App 的联网业务路径收到 426 并提示升级，`/v1/health`、`/v1/version` 和匿名地图访问保持可用；旧版 `/v1/auth/*` 为 404/405，旧令牌访问 `/v1/me` 为 401。
9. **失败回退**：一旦迁移/核对/回调/放量失败，保持停写并停止新 API，从步骤 1 的演练快照恢复数据库和媒体（不要只恢复库）；恢复出的旧 `sessions` 不得用于重新开放旧认证——启动新 API 前再次清理旧会话或直接重跑 `finalize`，绝不要重新启动旧认证服务。迁移期间在 Polaris 已创建的主体不自动删除，由管理员按 `sub` 人工核对处置；不要复活旧会话。核对前禁止新主体抢先开通。
10. **开放新写入后**：不要再直接用旧备份覆盖数据库。若必须回退或修复，先把当前库和媒体完整备份并保全新增量（新账号、轨迹、标注、照片、队伍数据），再在副本上核对合并或人工处置，避免丢掉切换后的用户数据。

### 有效期说明（用户与运维）

普通远端下线（另一台设备退出登录，或在 Polaris 账号中心下线/移除该设备会话）不会立刻让本机已签发的访问令牌失效：本机最多仍可用**一枚 access token 的寿命，当前配置为 10 分钟**；队伍的 WebSocket 连接也按同一 `exp` 到期断开。到期后刷新会失败并进入离线退出。山应内注销山应账号（`DELETE /v1/me`）或收到已验签的 Polaris `user.deleted` 通知时，旧授权在服务端立即阻断（`account_deleted`），不等待令牌到期。详见 [ADR 0019](../docs/adr/0019-polaris-sole-identity-provider.md)。

## 离线包

`scripts/upload-data.sh` 把季度数据传到 bucket 根目录；API 按请求范围裁出小包，缓存在 `packages/<数据版本>/` 下，数据版本随源文件 ETag 变化，所以重新上传后旧包自然失效，客户端显示"可更新"。旧版本的包不会自动删除：给 bucket 加一条生命周期规则，`packages/` 前缀 90 天过期。

```sh
curl -XPOST localhost:8080/v1/offline/packages -d '{"bbox":[107.7,33.9,107.85,34.0]}'  # 返回各文件的签名下载地址
```

## 备份

`scripts/backup-db.sh` 每天 `pg_dump` 到 `deploy/backups/`（本机保留 14 天），再把它和 `deploy/images/`（队伍对话的图片）rsync 到 `BACKUP_DEST`（服务器以外的机器，需要免密 SSH）。结束行程 180 天后 API 删除原图、只留缩略图；异地副本不跟着删。在服务器上加 cron：

```cron
30 3 * * * /path/to/repo/scripts/backup-db.sh >> /var/log/stars-backup.log 2>&1
```

恢复：

```sh
docker compose exec -T db pg_restore -U stars -d stars --clean --if-exists < backups/stars-YYYY-MM-DD.dump
rsync -a "$BACKUP_DEST/images/" deploy/images/   # 同时恢复媒体
```

## 上公网 VPS 时

- `compose.yaml` 把数据库、RustFS 控制台开在所有网卡上，只适合内网：改成只绑 `127.0.0.1` 或删掉 `ports`。
- 加上全局限流（ADR 0003 上线清单）：按来源 IP + `X-Device-Id` 限每分钟请求数，瓦片另算一份更宽的。天气的每日格数限额仍在（无登录限流）；搜索代理和天地图瓦片代理的第三方 Key 日配额没有任何保护。
- API 前面加 HTTPS 反向代理（如 Caddy）之前，先让 `server/main.go` 从可信代理读 `X-Forwarded-For`：天气限额和以后的全局限流都按来源 IP 算，否则所有客户端共用代理的一个 IP。
- 确认 Polaris 的 `/.well-known/openid-configuration`、JWKS、`/.well-known/assetlinks.json` 经 HTTPS 可达；网关的 WebSocket Upgrade 与读超时已配置。和风、天地图、S3/OSS 凭据只在服务端环境变量，不进 APK。

## 08 隔离演练记录（2026-12-23，去敏）

本次在 disposable PostGIS、本地模拟 issuer 与合成数据上执行；未发布、未接触真实用户池或真实 Polaris 实例。

**已通过**

- `scripts/fetch-polaris.sh && scripts/fetch-glyphs.sh` 后 Gradle 测试与 `:app:assembleDebug`、`:shared:compileKotlinIosArm64` 通过（见 `docs/development.md` 命令）。
- `go generate ./...` 生成物无差异、`gofmt` 无输出、`go vet ./...` 通过；带 `TEST_DATABASE_URL` 的 Go 测试全部通过（迁移、删除、账号、同步、队伍、天气/限流与旧入口负向检查；核心数据库用例未跳过）。
- `docker compose --env-file <合成环境> -f deploy/compose.yaml config --quiet` 通过；`python3 scripts/fake-teammate.py --help` 通过。
- 本地真实 HTTP 服务（一次性 PostGIS + 可控 issuer）：当前版本头请求 `/v1/auth/code`、`/v1/auth/login`、`/v1/auth/logout` 均为 404/405；旧不透明令牌访问 `/v1/me` 为 401；`X-Client-Version` 低于 `MIN_CLIENT_VERSION` 的业务请求为 426；`/v1/version`、`/v1/health` 与匿名 `/v1/nearby-tracks` 为 200；受控测试用户经 `fake-teammate.py`（短期 Polaris 令牌）建立/加入队伍并上报位置成功。
- 迁移 CLI 在合成旧库上 `plan`/`apply`/`check`/`finalize` 通过：`apply` 可续跑且不重复绑定，测试号隔离不导入，`finalize` 在备份确认且 `check=open` 后归档手机号、移除 `sessions`、收紧约束，二次运行无副作用；备份缺失或冲突时拒绝且不写入。服务启动 schema 可重复应用到旧库和收尾后的库且不销毁存量数据。

**失败条件（已覆盖或写入流程）**

- 未核准/冲突/未映射、材料缺失、`check` 非 0 或 `loginGate="closed"` 时禁止开放新登录；`finalize` 拒绝执行且不改数据。备份文件缺失/为空、临时 M2M 未撤销、回调未确认或 `MIN_CLIENT_VERSION` 未设置时不得放量。
- 迁移后的真实用户数据在本机合成场景下保持原 ID、资料、轨迹、照片、队伍可见；失败恢复按上述第 9 条保持停写、恢复快照且不自动删 Polaris 用户或复活旧会话。

**未验证（需真实环境/设备）**

- 真实阿里云短信通道、真实 Polaris 实例的 HTTPS/discovery/JWKS、真实管理端登记与 `/.well-known/` 关联文件、真实网关 TLS/WebSocket 代理。
- 两台真实设备上的旧版升级 426、新 APK 原生短信登录/两步验证、资料与同步、跨 access token 到期的队伍连接、换号隔离、离线退出、山应注销、Polaris 删除通知的端到端投递与补偿、一次真实失败回退。
- Passkey 在真实 Android/iOS 设备上的系统凭据界面与大区网络能力；真实生产规模与真实号码归属核对。本演练不涉及生产容量或真实号码。
