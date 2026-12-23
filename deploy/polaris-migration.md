# 存量账号迁移（Polaris）

`migrate-polaris` 把旧库中经人工核准的真实账号一次性绑定到 Polaris 的 `(issuer, sub)` 上，保留原数值 ID、资料和全部云数据。它只填 `users.polaris_issuer` / `users.polaris_sub` 两个可空列，不删除、不覆盖原资料，也不修改轨迹、标注、照片、队伍或旧 `sessions`。核对通过并完成备份后，另用显式的 `finalize` 收尾步骤撤销旧会话、归档并移除旧手机号、收紧身份约束。

工具是独立命令（`server/cmd/migrate-polaris/`），不在线上 API 镜像里（`server/Dockerfile` 不复制 `cmd/`），也**不**把临时 M2M 凭据交给线上 API。只对合成数据和可丢弃实例演练；真实环境按 [deploy/README.md](README.md#从旧认证切换到-polaris08-切换顺序) 的 08 切换顺序执行。

## 必需参数（只经环境注入）

| 变量 | 用于 | 说明 |
|---|---|---|
| `DATABASE_URL` | plan/apply/check | 山应旧库（02 迁移后的库，含可空身份列）。 |
| `POLARIS_ISSUER` | plan/apply/check | 受信 Polaris issuer，必须与线上 API 的 `POLARIS_ISSUER` 一致；写入 `users.polaris_issuer`。 |
| `TEST_LOGINS` | plan/apply/check | 历史测试号清单，格式与部署一致：`phone:code,...`（码只忽略，不输出）。若某环境历史上从未配过测试号，也必须显式设成空值 `TEST_LOGINS=`。**未设置**视为缺少材料。 |
| `POLARIS_APPROVALS` | plan/apply/check | 独立核准的真实账号清单文件路径（见下）。 |
| `POLARIS_MANAGEMENT_CLIENT_ID` | apply | 临时 M2M Application 的 client id。 |
| `POLARIS_MANAGEMENT_CLIENT_SECRET` | apply | 同一 Application 的 secret。plan/check/finalize 不需要，也不会读取。 |
| `POLARIS_BACKUP_FILE` | finalize | 核对完成后、收尾前备份的 `.dump` 文件路径，必须存在且非空；缺失或为空时 finalize 拒绝执行。 |

管理端授权只通过环境注入，不能进命令行参数、仓库、镜像、APK 或线上 API 的 compose 环境。报告、日志和提交里只出现旧 ID、脱敏号码（如 `138****8000`）和统计，不出现明文号码、密钥或令牌；`migrate-polaris` 的错误输出也会把号码脱敏，不打印 Management API 响应正文。

## 核准清单格式（固定）

UTF-8 文本，首行固定为：

```csv
old_id,phone,sub
```

其后每行三列，无引号、无注释：

- `old_id`：旧 `users.id`（正整数）。
- `phone`：11 位大陆手机号（也接受 `+86…`）；apply 调 Polaris 前规范成 `+86…`。必须与旧库当时该 ID 的号码一致。
- `sub`：可空。若该号码已在 Polaris 中（`POST /v1/management/users` 返回 `409`），**必须**在这里预先写明核准的 `sub`，且与 409 返回主体一致才允许绑定；否则按回收/归属风险隔离。尚未在 Polaris 的账号留空，由成功响应的 `sub` 建立绑定。

示例只写占位符，不要把真实号码提交进仓库：

```csv
old_id,phone,sub
1234,<11位手机号>,
5678,<11位手机号>,<已核实Polaris主体>
```

重复的 `old_id`、相同号码的重复行或重复的非空 `sub` 一律不推断，记为 `duplicate` 问题。清单文件应由运营独立核对（不能按旧库号码直接生成），权限收紧（如 `0600`），不提交到 git。

## 命令

在 `server/` 下运行：

```sh
go run ./cmd/migrate-polaris plan
go run ./cmd/migrate-polaris apply
go run ./cmd/migrate-polaris check
POLARIS_BACKUP_FILE=/path/to/stars-YYYY-MM-DD.dump go run ./cmd/migrate-polaris finalize
```

输出是一个 JSON 报告到 stdout；错误只写 stderr（已脱敏）。退出码：

- `0`：命令完成且通过（plan 完成盘点；apply 无冲突/可重试项；check `ok=true`；finalize 完成收尾）。
- `1`：apply 有隔离冲突、可重试项或清单问题；check 未通过（`ok=false`，`loginGate="closed"`）；或 finalize 因核对未通过而拒绝写入。
- `2`：配置、材料缺失、备份文件缺失/为空或致命错误（未写入业务数据，未调用写接口）。

### plan（默认只读）

只读查询旧库与材料，不创建状态表、不改任何行，也**不调用** Management API。报告含 `total`、`counts`（`pending` 待核实、`bound` 已绑定、`test` 测试、`conflict` 冲突）、逐项 `items`（旧 ID、脱敏号码、分类、原因）和 `approvalIssues`。

`TEST_LOGINS` 或 `POLARIS_APPROVALS` 缺失时 `materials` 标 `missing`，所有未绑定账号留在 `pending`（`materials_missing`），**不推断真实用户**；apply/check 则拒绝运行。测试号由历史 `TEST_LOGINS` 清单识别，不依赖旧库标记。

### apply（幂等、可续跑）

只在停写后的固定快照（命令开始时读取）上处理核准项：

1. 先核对清单与旧库：旧 ID 存在、号码与核准一致、非测试号、未与现有绑定冲突。测试号只写入隔离记录，**绝不登记到 Polaris**。
2. 规范号码为 `+86…`，用临时 M2M 的 `client_credentials` 令牌调 `POST /v1/management/users`，请求体**只**传 `{"identifier":"+86…"}`。
3. 200 校验成功响应 `sub` 非空且与清单（若写）一致；409 仅当返回 `sub` 与清单核准 `sub` 一致才允许绑定；再对同一旧 ID 做条件更新：`WHERE id=$1 AND polaris_issuer IS NULL AND polaris_sub IS NULL AND phone=<快照号码>`。现有绑定绝不覆盖。
4. 覆盖不到（并发绑定或号码变化）按冲突隔离，不改变原行。
5. 成功绑定前先把远端 `sub` 记入状态表 `remote_confirmed`，再落本地绑定，最后记 `bound`。远端已建而本地未写入时，重跑直接复核并恢复这条绑定，不会新建第二份；无法确认的 409 只隔离、不误绑。

报告字段：`totalApproved`、`added`（本次新增绑定）、`rebound`（改绑，恒为 0）、`alreadyBound`、`testIsolated`、`isolated`、`retryable`，以及逐项 `items` 和 `approvalIssues`。第二次运行同一清单时 `added` 与 `rebound` 均为 0。

### check（放行闸门）

只读核对旧库、状态表与材料，给出总数守恒（`conserved`）和逐项结论（`bound` / `test` / `unmapped` / `conflict` 与原因），退出 0 才算通过，`loginGate="open"`。以下任一情况退出非零、`loginGate="closed"`，**禁止开放新登录**：

- 有效账号未映射（未核准或已核准未应用）；
- 冲突未处置（隔离、可重试或状态不一致）；
- 绑定重复（同一 issuer/sub 绑到多个旧 ID，或清单重复）；
- 清单有未知旧 ID、重复或号码变化；
- 材料缺失。

明确隔离的测试号算已处置（`test`），不要求也不允许绑定到 Polaris；若测试号已被绑定则按冲突拒绝。

### finalize（核对与备份后的显式收尾）

`finalize` 必须同时满足：`POLARIS_BACKUP_FILE` 指向非空备份文件，且按当前材料重跑 `check` 退出 0、`loginGate="open"`。任一条件不满足时退出非零、不修改数据、不创建归档表。不得在核对通过和备份试恢复之前运行。

成功时在一个事务里（`LOCK TABLE users IN EXCLUSIVE MODE`）：

1. 再次确认未绑定账号数等于 `check` 中已明确分类的测试号数量，防止核对后并发开通；
2. 创建 `polaris_legacy_phones (old_id, phone, archived_at)`，把 `users.phone` 的旧号码写入归档，再把 `users.phone` 置空（不删除 `users` 行、昵称、头像、绑定或业务数据）；
3. 若旧 `sessions` 表存在，统计并按 `DROP TABLE sessions` 撤销旧会话和旧认证入口；
4. 添加触发器 `users_polaris_identity_required`（`BEFORE INSERT OR UPDATE`）：新增账号或改变身份列时必须带非空且非空白的 issuer/sub；已存在的隔离测试号行仍可更新其他列（如恢复归档号码、补默认昵称）并保持未绑定。旧版本遗留的同名 `NOT VALID` 约束会被移除。隔离项和 `polaris_migration_items` 不被删除；
5. 输出 `command:"finalize"`、`backupConfirmed`、`checkOk`、`loginGate`、`archivedPhones`、`revokedSessions`、`droppedSessionsTable`、`constraintAdded`、`remainingUnbound`；不含明文手机号。

`finalize` 可重复运行：已归档号码不会重复计数，旧表已删则跳过，触发器已存在则跳过；归档表存在后，后续 `plan`/`check` 会用归档号码继续核对。全新数据库没有 `sessions` 表，服务启动 schema 不会重建它，也不会自动执行收尾。

## 失败状态与隔离记录

隔离记录保存在旧库的 `polaris_migration_items` 表（仅 `apply` 创建）：

```sql
SELECT old_id, status, reason, phone_masked, polaris_sub, updated_at
FROM polaris_migration_items ORDER BY old_id;
```

`status`：`bound`（已绑定）、`isolated`（隔离，需人工处置）、`retry`（可重试）、`creating`（已发起但结果未知）、`remote_confirmed`（远端已有主体、本地尚未写完，重跑自动恢复）。

| `reason` | 含义 | 处置 |
|---|---|---|
| `test_account` | 历史 `TEST_LOGINS` 中的测试号 | 保持隔离，不导入 |
| `test_account_bound` | 测试号却已有绑定 | 冲突，人工核查/回退 |
| `missing_sub` | 409 响应缺 `sub`（原持有人已消失等） | 隔离；人工核实后在 Polaris 处理，不自动绑定 |
| `recycle_risk` | 号码与核准不一致、409 主体不匹配或未核准主体、200 返回与核准不一致（含二次放号风险） | 隔离；核实现实归属，不要直接重试 |
| `duplicate` | 主体已关联其他旧 ID、清单重复 | 隔离；解除重复后复核 |
| `unprocessable` | Polaris 返回 422 | 隔离；检查 identifier/实例配置 |
| `rejected` / `binding_exists` / `binding_conflict` | 其他 4xx 或本地已有绑定/条件更新失败 | 隔离；不覆盖现有绑定 |
| `unknown_old_id` / `invalid_approval` | 清单指向不存在旧 ID 或格式不对 | 修正清单 |
| `retryable` | 超时、断连、429、5xx、401/403 | 保留进度；恢复网络/凭据后直接重跑 `apply` |

`plan` 与 `check` 还会把 `recycle_risk` 等映射到冲突/未映射分类；`approvalIssues` 列出清单自身的问题。

## 恢复办法

- **原始数据**：`plan`/`apply`/`check` 阶段工具只填两个身份列，昵称、头像、轨迹、标注组、标注、照片、公开状态、队伍归属和旧 `phone` 都不动，隔离项原行也不动；`finalize` 只把旧 `phone` 归档后置空并删除旧 `sessions`。全量回退用 `deploy/README.md` 的备份/恢复（切换前先 `scripts/backup-db.sh` 并试恢复）；媒体目录 `deploy/images/` 一并备份。
- **恢复旧手机号归档**：仅在受控复核时按旧 ID 恢复，例如 `UPDATE users u SET phone = l.phone FROM polaris_legacy_phones l WHERE u.id = l.old_id AND u.phone IS NULL;`。归档表不随 `users` 删除而级联，保留可追溯性。`finalize` 之后该语句仍可执行，包括仍未绑定的隔离行（身份触发器只约束新行和身份列变更，不限制其他列更新）。
- **解除工具写入的绑定**（仅在开放新登录前、按隔离记录人工执行；须在 `finalize` 之前完成。`finalize` 之后触发器禁止清空已有身份列，若确需回退，先 `DROP TRIGGER users_polaris_identity_required ON users`，改完后在开放新登录前重跑 `finalize` 恢复触发器）：

```sql
UPDATE users u SET polaris_issuer = NULL, polaris_sub = NULL
FROM polaris_migration_items m
WHERE u.id = m.old_id AND m.status = 'bound'
  AND u.polaris_issuer = '<POLARIS_ISSUER>' AND u.polaris_sub = m.polaris_sub;
UPDATE polaris_migration_items SET status = 'retry', reason = 'rolled_back', polaris_sub = ''
WHERE status = 'bound';
```

  Polaris 侧已创建的用户不会由工具自动删除；需要时由管理员在 Polaris 管理端人工清理，先核对 `sub` 再操作。
- **复核隔离项**：人工核对并更新核准清单后，删除该条隔离记录让 `apply` 重新评估（例如 `DELETE FROM polaris_migration_items WHERE old_id = <id> AND status = 'isolated';`），再跑 `apply` 与 `check`。`state_mismatch` 表示状态表与 `users` 不一致，先按备份/记录核对，不要强行改绑定。
- `plan`/`apply`/`check` 阶段旧 `sessions` 表保持原样，供 08 在核对、备份后由 `finalize` 统一撤销；工具不读取、不签发、不重放旧令牌。全新库无需该表。

## 临时 M2M 权限的创建与撤销（供 08）

按 `../polaris/docs/management-api.md`：创建仅带 `users:write` 的自定义 Role 的临时 M2M Application，绑定到 Management API；不要用内置管理员或 `admin-roles:assign`。

```sh
# 1. 用管理员访问令牌创建 M2M Application（defaultApi 为 Management API），记下一次性回显的 clientId/secret
curl -X POST "$ISSUER/v1/management/applications" \
  -H "Authorization: Bearer $ADMIN_ACCESS_TOKEN" -H "Content-Type: application/json" \
  -d '{"type":"m2m","settings":{"name":"一次性存量导入（用完即删）","defaultApi":"urn:polaris:management-api"}}'

# 2. 在 Management API 上建只含 users:write 的角色（需要 applications:write 与 admin-roles:assign）
curl -X PUT "$ISSUER/v1/management/apis/urn:polaris:management-api/roles/migration-import" \
  -H "Authorization: Bearer $ADMIN_ACCESS_TOKEN" -H "Content-Type: application/json" \
  -d '{"name":"一次性存量导入","permissions":["users:write"]}'

# 3. 赋给临时 Application（roles 整体替换）
curl -X PUT "$ISSUER/v1/management/applications/$CLIENT_ID/roles" \
  -H "Authorization: Bearer $ADMIN_ACCESS_TOKEN" -H "Content-Type: application/json" \
  -d '{"roles":["migration-import"]}'
```

在迁移机只把 `POLARIS_MANAGEMENT_CLIENT_ID` / `POLARIS_MANAGEMENT_CLIENT_SECRET` 注入本次 `apply` 的环境。完成 `apply`、二次 `apply`（新增/改绑为 0）和 `check` 通过后，立即撤销（Polaris 实时鉴权，下一次请求即失效）：

```sh
# 收回临时 Application 的全部 Role
curl -X PUT "$ISSUER/v1/management/applications/$CLIENT_ID/roles" \
  -H "Authorization: Bearer $ADMIN_ACCESS_TOKEN" -H "Content-Type: application/json" \
  -d '{"roles":[]}'
# 删除临时 Application（或至少轮换其 secret）
curl -X DELETE "$ISSUER/v1/management/applications/$CLIENT_ID" \
  -H "Authorization: Bearer $ADMIN_ACCESS_TOKEN"
# 需要时同时删除专用角色
curl -X DELETE "$ISSUER/v1/management/apis/urn:polaris:management-api/roles/migration-import" \
  -H "Authorization: Bearer $ADMIN_ACCESS_TOKEN"
```

随后从迁移机和配置中清除 client id/secret 与 `POLARIS_APPROVALS`（清单另行受控归档）。08 在核对完成、`check` 退出 0 并备份后，按 [deploy/README.md](README.md#从旧认证切换到-polaris08-切换顺序) 确认为回调生效、执行 `finalize`、设置 `MIN_CLIENT_VERSION` 后再开放新登录。

## 03 验收演练顺序（合成数据）

1. 备份并试恢复数据库与媒体；在隔离/一次性实例停写、冻结旧长连接。
2. 准备历史 `TEST_LOGINS` 与独立核准清单（含测试号、未核准号、已绑定号、409 已存在主体、缺 sub、422、重复绑定等合成场景）。
3. `plan`：确认零写入、零 Management API 调用，核对 `pending/bound/test/conflict` 与脱敏输出。
4. `apply`：确认只传 `identifier`、号码为 `+86…`、测试号未登记 Polaris、冲突全部隔离、原业务数据未变。
5. 模拟超时/429/断连和“远端已创建、本地未写入”后重跑 `apply`，确认续跑与恢复且不新建第二份。
6. 再执行一次 `apply`，确认 `added=0`、`rebound=0`；执行 `check`，确认总数守恒、逐项结论正确且退出 0（`loginGate="open"`）。
7. 引入冲突后确认 `check` 退出非零，旧数据仍可经原绑定/原始行恢复；撤销临时 M2M 权限并清除秘密。`finalize` 属于 08 的切换步骤，不在 03 演练里提前执行。

## 07 删除通知运维（Polaris `user.deleted`）

### 配置

- 在 Polaris 为山应原生 public Application 单独配置 Webhook URL：`https://<API_HOST>/v1/webhooks/polaris` 和**独立**的签名密钥；不要与其他 Application 共用密钥，密钥不进入仓库、APK、日志或错误输出。
- 山应线上 API 只新增服务端环境变量 `POLARIS_WEBHOOK_SECRET`（值就是该 Application 的 webhook secret，支持 `whsec_<base64>`，与 Polaris 签名实现一致）；`POLARIS_ISSUER` 必须就是这份密钥所属的 issuer。事件只按 `(POLARIS_ISSUER, data.sub)` 处理，不按手机号匹配，也不为未知主体创建账号。
- `POST /v1/webhooks/polaris` 不使用 bearer 鉴权（契约中声明专用 `polarisWebhook` 认证）；只接受 Standard Webhooks 签名的原始正文，正文上限 64 KiB，校验 `webhook-id`、`webhook-timestamp`（5 分钟窗口）和 `webhook-signature` 后才解析 `type/timestamp/data/sub`。坏签名、过期时间不清理；未知事件 2xx；重复成功 2xx；处理失败返回 5xx 供 Polaris 重试。

### `webhook.failed` 告警

Polaris 对非 2xx 投递从 1 分钟起退避，约 12 次（约一天）后放弃，并在 Polaris 审计中写入 `webhook.failed`（含该 Application 与主体 `sub`）。运维必须监控 Polaris 审计/日志中的 `webhook.failed` 并告警，同时监控山应 API 日志里的 `polaris webhook user.deleted` 和 `/v1/webhooks/polaris` 的 5xx。收到 `webhook.failed` 说明自动投递已停止，需要按下面流程按主体核对并补偿；不要按手机号批量处理。

### 按主体核对与补偿演练（隔离环境、合成主体）

只读核对（`<POLARIS_ISSUER>` 换成部署值，`<SUB>` 换成告警中的主体）：

```sql
SELECT id, nickname, created_at FROM users
WHERE polaris_issuer = '<POLARIS_ISSUER>' AND polaris_sub = '<SUB>';          -- 应无残留账号
SELECT deleted_at FROM polaris_deletions
WHERE issuer = '<POLARIS_ISSUER>' AND sub = '<SUB>';                          -- 最小删除时间关联
SELECT kind, id FROM pending_media_deletions
WHERE issuer = '<POLARIS_ISSUER>' AND sub = '<SUB>';                          -- 待重试的文件标识
SELECT event_id, cleaned_at, processed_at FROM polaris_webhook_events
WHERE issuer = '<POLARIS_ISSUER>' AND sub = '<SUB>';                          -- 幂等状态
```

演练与补偿步骤：

1. 在一次性实例用合成主体创建账号、同步轨迹和照片、加队伍并在两台设备保持登录，然后从 Polaris 触发账号删除。
2. 制造一次投递失败（例如让媒体目录暂时不可写）：确认首次投递返回 5xx，旧访问令牌立即得到 401 `account_deleted`，账号与云端数据已在事务中清除，`pending_media_deletions` 仍保留文件标识，Polaris 自动退避重试；重试不会丢失标识或报告完成。
3. 恢复媒体可写并等待 Polaris 重试：确认返回 2xx、`pending_media_deletions` 清空、媒体文件已删除；已重新认证的新账号不会被同一事件的迟到重试误删（按 `event_id` + 主体幂等）。
4. 模拟 `webhook.failed`（投递已放弃）：先按上面的 SQL 核对 `users` 是否仍有该 `sub`，必要时只读核对 Polaris Management API 确认该 `sub` 已删除；确认后用受控运维机以 `POLARIS_WEBHOOK_SECRET` 对同 issuer 的端点重发一条带**新** `webhook-id` 的已签名 `user.deleted`（原事件已重试过，新 ID 会重新触发同一幂等清理），核对账号、公开轨迹、队伍媒体与文件均清除，并记录事件 ID。不要手工把 `polaris_deletions.deleted_at` 改早；重发带原删除时间戳的迟到事件或补偿事件不会删除已重开账号，也不会把 `deleted_at` 改早。重开必须依赖删除后新登录的 ID token `auth_time` 严格晚于该时间。
5. 核对重开：用旧设备/旧 `sid` 刷新得到的访问令牌访问应得到 401 `account_deleted`；只有删除后重新登录得到的 `sid` 及匹配的 ID token 登录证明可开通新的空账号，本机同步仍需按 05 提示确认。记录主体 `sub`、事件 ID、投递状态、清理结果和重开结果；真实用户数据不得用于演练。
