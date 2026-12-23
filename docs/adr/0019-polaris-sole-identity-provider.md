# 山应只以 Polaris 作为唯一认证中心

## 背景

山应过去自己发送短信验证码、按手机号开通账号并签发长期 Trail Echo 令牌，令牌的 SHA-256 哈希存在旧 `sessions` 表。接入统一用户池 Polaris 后，如果服务端保留旧 `/v1/auth/*` 入口、错误码、短信客户端、固定测试码或旧会话表，任何残留都可能成为绕过 Polaris 或复活旧号码归属的入口；而旧号码可能被回收给他人。

## 决策

- **唯一认证路径**：山应客户端只使用 Polaris 原生 public Application（+86 短信为第一因素，按需两步验证/Passkey）；服务端只接受目标 API 的 Polaris access token（校验签名、`typ`、issuer、audience、expiry 和原生 `client_id`），不签发、不刷新、不保存 Trail Echo 凭据。旧的 `/v1/auth/code`、`/v1/auth/login`、`/v1/auth/logout`、旧错误码、短信客户端、固定测试码和部署变量全部删除。
- **账号绑定**：`users.id` 保持原数值主键，以 `(issuer, sub)` 唯一绑定；手机号只用于登录、脱敏展示和受控迁移。`POST /v1/me` 是唯一幂等开通入口，普通读取/同步/队伍请求不能创建账号。
- **会话与有效期**：客户端令牌由 Polaris SDK 加密持有。普通远端下线（另一台设备退出或在 Polaris 下线）最多在**一枚 access token 的寿命（当前 10 分钟）**后生效；队伍 WebSocket 在令牌 `exp` 到期时断开并由刷新后的令牌重连。山应账号注销（`DELETE /v1/me`）与已验签的 Polaris `user.deleted` 共用幂等清理并立即阻断旧授权；重新开通必须提供删除后新登录的 ID token 证明。
- **迁移与收尾**：一次性 `migrate-polaris` 依次 `plan`/`apply`/`check`，保留原 ID、资料、轨迹、照片、队伍和隔离项，不自动删除 Polaris 用户。核对通过且备份试恢复后，由显式的 `finalize` 步骤归档旧手机号并从 `users` 移除、撤销并删除旧 `sessions`、添加新写入的身份约束；服务启动 schema 不重建旧表、不自动销毁存量数据。全新库不需要旧 `sessions` 表。
- **切换**：先备份并试恢复、准备新 APK/服务、冻结旧写入与长连接，再导入、复核、撤销临时 M2M 权限、确认删除通知回调，设置 `MIN_CLIENT_VERSION` 后放量。旧客户端在联网业务接口收到 426，`/v1/version`、`/v1/health` 与匿名地图功能保持可用；失败保持停写并从快照恢复，不自动删除 Polaris 用户或复活旧会话；开放新写入后不得直接用旧备份覆盖数据库，先保全增量。

## 后果

- 服务端与部署配置不再包含阿里云短信凭据、测试号固定码或旧会话逻辑；短信通道、协议、Passkey 关联文件和删除通知都在各环境的 Polaris 实例/Application 配置。
- 运维文档 [deploy/README.md](../../deploy/README.md) 与 [deploy/polaris-migration.md](../../deploy/polaris-migration.md) 固定分环境登记、切换顺序、失败恢复与演练记录；APK 只带 `starsApiUrl`、`polarisIssuer`、`polarisClientId` 等公开标识，服务端秘密不进入构建。
