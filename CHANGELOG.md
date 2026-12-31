# lares CHANGELOG

本文件归档历史迭代变更记录、演示入口子命令与回退基线。
现行系统结构与契约见 [docs/architecture.md](docs/architecture.md)，关键跨服务决策见 [docs/adr/](docs/adr/)。

## R76.5（2026-12-31）

- 安全加固：gRPC 窗口/流上限收紧至 `1 MiB / 1024`；`pkg/jwt` 强校验非空 `aud` 与 `allowedIssuers`，非 DEV 必填校验落在 `NewAppleDomain`/`NewGoogleDomain`。
- 认证防护：Argon2id 信号量支持 `ctx` 取消；不存在用户名走预计算 dummy hash（配合有界每 IP 令牌桶限流 `PANTHEON_AUTH_RATE_LIMIT`）；新增 `PANTHEON_ADMIN_CALLERS` gRPC 白名单（未配默认 fail-closed）。
- 会话撤销：`public.accounts` 新增 `session_version`（迁移脚本见 `docs/migrations/001-account-session-version.sql`），内部 `PSV2:` 编码兼容旧 `v1.Session` 密文并拦截非零 `State`。
- 依赖与文档：收敛 `deps/fabrica-{util,kit,net}` 与 `api/server`，补充 `buf.gen.server.yaml` 的 `binding/v1` 映射，拆分 `docs/architecture.md`。

## 历史架构变更归档（R30–R76）

# lares 结构

`app/account/` 负责账号和认证，`app/notice/` 负责通知。修改认证流程时覆盖成功、过期与拒绝路径。

`internal/admission/` 提供 `account` 与 `notice` 共享的按代准入、私有控制面排空、Kratos 生命周期保护与 etcd 注册租约语义（兼容既有单地址并支持同集群多地址高可用注册）。各服务通过独立构造函数固定注册服务名（`account` 为 `lares.account.interface`，`notice` 为 `lares.notice.interface`），禁止互替。`internal/startup/` 提供 `account` 与 `notice` 共享的一次性配置快照封装（保留 `env` → `file` 优先级，禁用后台异步 watch）、一次性 `go-redis` 安全日志适配器（`InitRedisLogger`，禁止并发切换全局 logger）、默认 `slog`/标准 `log` 启动静默与门控恢复（延后至内层 `Registrar.Register` 成功、启动上下文未取消、准入未失败/退场且 `kratos.AfterStart` 成功时开启）、启动期 panic 收敛，以及固定 `stderr` 错误阶段输出（`<service> command failed stage=<stage>`，涵盖 `arguments`/`mode`/`control`/`config_path`/`config_load`/`config_scan`/`config_required`/`config_close`/`dependency_init`/`startup_panic`/`run`），启动或注册失败及失败清理不输出原始配置、路径、DSN、地址、`profile`/`node`、错误原文或 `xlog` 附加配置字段，正常运行恢复完整业务日志与运维审计。

## account 配置模板与运行约定

- **端口与注册契约**：独立健康检查监听 `0.0.0.0:8000`（提供 `/readyz`，不写入 etcd 发现端点）；业务 HTTP 监听 `${POD_IP}:8100`，业务 gRPC 监听 `${POD_IP}:9100`（`POD_IP` 须为非未指定、非 IPv4-in-IPv6 且无 zone 的规范 IP，与 `internal/admission` 注册校验一致，不再使用旧 `8001`/`9001`）。
- **跟踪模板与必需配置**：`app/account/configs.tmpl/` 维护 `config.yaml`、`registry.yaml` 与 `secret.yaml` 三份跟踪模板，与 `app/account/internal/conf/conf.proto` 严格对齐——补齐 `server.health`、`label.zone`、`data.redis.cluster` 及 Redis 超时默认值，移除未被读取的 `data.postgresql.dial_timeout`，并将 `platform` 段修正为合法 Kratos 字符串占位符（`apple.aud_app`/`aud_web` 等；`DEV` 下可留空，非 `DEV` 须提供真实平台凭据）。外部连接与凭据（`PANTHEON_NODE`、`PANTHEON_POD_IP`、`PANTHEON_POSTGRES_SOURCE`、`PANTHEON_POSTGRES_DATABASE`、`PANTHEON_REDIS_ADDR` 及 `token_key`/`session_key`/`platform_key` 三个 16/24/32 字节 AES 密钥）由开发者自行提供，不内置于模板。
- **启动校验与 `init` 隔离**：`app/account/cmd/server/main.go` 完整保留 `PANTHEON_SCHEMA_MODE=init` 一次性建表 Job 分支与既有 `account init failed stage=<stage>` 诊断不变。默认 `verify` 启动先一次性安装 `go-redis` 安全日志适配器，再经 `internal/startup` 一次性快照加载并静默默认 `slog`/标准 `log`，在 `serve()` 入口（早于 `initApp` 与 Kratos `Endpoint()`）校验原始 HTTP/gRPC 监听地址（须同规范非未指定 IP、端口 `8100`/`9100`）、环境变量 `PANTHEON_SID`（未设默认 `1`，显式设置含 `"1"` 须为规范正十进制 `int64`）、部署授权色 `label.color`（须满足与 Janus 对齐的 `^[a-z][a-z0-9-]{0,31}$`，空值或非法值均在 `stage=config_required` 拒绝）与非空 `data.redis.addr`，并复用既有 `security.Init`、`data.NewData` 与 `internal/admission`（`ResolveRegistryTarget`、`validRegistration`）把关其余必填项与注册契约；依赖初始化、注册与失败清理期间保持 `xlog` 业务 logger 门控关闭，仅在内层注册成功、上下文未取消、准入未失败/退场且 `AfterStart` 成功后恢复正常业务日志，缺项、依赖初始化失败、注册失败或启动 panic 统一向 `stderr` 输出固定 `account command failed stage=<stage>` 且不泄露凭据。每个 `account` 实例须独占私有 `/run/pantheon/control`（`0700`，`ops.sock` `0600`）。
- **固定 `SID` 与授权色签票及可选头校验（R73）**：`account` 启动时将校验后的正 `ServerID` 与可信部署授权色（`label.color` / `profile.Color()`）固定注入 `AccountInterface`，所有签票路径均仅签发本服固定 `AuthToken.ServerId` 与固定授权色 `AuthToken.Color`，并在成功响应头回显 `x-pantheon-sid`；不再允许客户端请求颜色覆盖授权色。账号表既有 `default_color` 列及历史数据（含空串、`default`、`qa` 或异色）原样保留，不回写、不迁移，也不参与本版签票授权或额外封禁。普通 HTTP 登录/注册/重取票入口在任何账号查询、写入或平台调用前（保持原 DEV 禁用 `GoogleLogin`/`FacebookLogin` 优先返回 `APIStatusIllegal`）校验可选头 `x-pantheon-sid`（省略沿用本服 `SID`，带头须为单个规范正十进制且等于本服 `SID`）及可选请求颜色（经 `TrimSpace` 后为空则使用本服色，非空须与本服授权色精确匹配），错服、多值、非法头或错色均直接返回 HTTP `400` 且零写入、零查库、不回显原值；`AppleLoginCallback` 协议无颜色字段，按既有 `303 See Other` 重定向契约执行（非法 `x-pantheon-sid` 在查/建号前返回 `?e=CODE_ERR_PARAM` 且不签票，合法回调直接签发本服固定授权色）。`app/account/cmd/accountdemo`（`lares-account --sid`）在独立回环 HTTP 正式服务与内存仓上离线验证错服/多值/非法头与错色零写入拒绝、正式注册/登录与 `/accounts/v1/token` 重取票（`color=blue`、`zone=1`、`uid=1114368`），从 `stdin` 读取单行 32 字符小写 hex ASCII 密钥（直接作为 32 字节 AES 密钥，不 hex 解码）并向 `stdout` 输出单行 JSON（`uid`/`color`/`sid`/`login_token`/`reissued_token`），密钥与票据不落盘、不写日志、不经 argv/环境变量传递。

## 多地址 etcd 注册约定

- **适用范围与配置复用**：`account` 与 `notice` 复用现有 YAML `etcd.endpoints` 数组，仅扩展至同一受信、地址全寿命稳定的 etcd 集群，不新增配置模板字段，不涉及跨集群、副本扩缩或切流。
- **单地址兼容与显式集群 ID（`PANTHEON_ETCD_CLUSTER_ID`）**：
  - 未设置 `PANTHEON_ETCD_CLUSTER_ID` 时，仅允许单个非空地址（保留本地回环/测试单地址兼容）；多地址未设置该环境变量一律拒绝。
  - 显式设置 `PANTHEON_ETCD_CLUSTER_ID` 时（含显式空值均按非法拒绝），必须为无前导零的正十进制 `uint64`，`etcd.endpoints` 须为 `1..16` 个去重且符合规范的 `host:port`（全局单播非 IPv4-in-IPv6 无 zone IP 或小写 RFC-1123 域名，拒绝 `localhost`、回环、未指定地址、带协议前缀或非法端口；即使仅配置单个地址也执行同等语法校验）。
- **启动前全量探活与运行期防漂移**：注册前在 `Grant` 与任何写入前按有界超时（单端点 3s）对全部配置端点执行 `Status`，确认所有端点返回同一 `ClusterId` 后才固定端点列表与 gRPC 连接；若任一端点不可达、超时或集群不一致，零 `Grant`、零写入并立即失败。运行期与退出期在 `Grant`、注册 `Txn`、监控快照 `Txn`、`KeepAliveOnce`、`TimeToLive`、退租 `Txn` 及 `LeaseRevoke` 全程校验 `ClusterId` 与端点/连接未漂移，并保持禁止盲重试（`MaxUnaryRetries: 1`、`grpc.WithDisableRetry()` 及退租/撤租 `grpc.OnFinish` 取消）。
- **单点故障切换与失权边界**：同一集群单端点失效时，由原生 `go.etcd.io/etcd/client/v3` 自动沿剩余端点续约同一租约，不重新 `Grant`、不重新注册；若发生端点列表漂移、租约丢失或注册/槽位/pending 键被篡改，准入立即永久转入 `failed` 并禁止退租删除。
- **回退单地址前提**：从多地址回退至单地址前，必须先通过控制面完成排空、完成控制器对账并确认旧租约与 `/pantheon-local/pending/<node>` 已清理，再以单地址配置重启（若回退至本地回环单地址须取消设置 `PANTHEON_ETCD_CLUSTER_ID`）。
- **离线验证入口**：`cmd/laresregistry`（独立命令 `lares-registry`，可用 `go run ./cmd/laresregistry` 执行，不接受任何参数）通过真实原生 `etcd/client/v3` 连接双回环 TCP gRPC 模拟 etcd 节点，离线验证目标解析边界、混集群零写入及 `account`/`notice` 单点失效同租约存活与干净退租；成功仅向 `stdout` 输出单行 `LARES_REGISTRY_OK`。

## notice 运行与路由约定

- **端口与注册**：独立健康检查监听 `8000`（提供 `/readyz`，不写入 etcd 发现端点）；业务 HTTP 监听 `8100`，业务 gRPC 监听 `9100`，注册地址须为可路由的非零单宿主 IP。
- **路由边界**：公开 HTTP 暴露 `/notices/v1/list`；管理 HTTP `/admin/notices/*` 仅在 `label.profile == dev`（不区分大小写）时挂载；管理 gRPC `NoticeAdmin` 面向受信内网调用。
- **准入与排空**：正式服务通过 Wire 注入 PostgreSQL 与 Redis 真实探活及 etcd 注册；未就绪、探活过期（3s 新鲜度）、失权或排空时同时拒绝 HTTP 与 gRPC，排空上限 30s 等待在途请求与连接，失败以非零状态退出。
- **独占控制目录**：每个服务实例必须独占 `/run/pantheon/control`（目录 `0700`，socket `ops.sock` `0600`），严禁 `notice` 与 `account` 或多个实例共享同一控制目录。控制命令为 `-drain-status` 与 `-drain <id>`。
- **日志与错误保护**：HTTP/gRPC 访问日志与 panic 恢复仅输出传输摘要（`kind`/`component`/`operation`/`code`/`latency`），不输出业务载荷、请求体、异常原文或凭据；启动前一次性安装 `go-redis` 安全日志适配器，配置加载经 `internal/startup` 一次性快照禁用异步 watch，依赖初始化、注册与失败清理期间门控静默 `xlog`/默认 `slog`/标准 `log`，仅在内层注册成功、上下文未取消、准入未失败/退场且 `AfterStart` 成功后恢复正常业务日志，启动/注册失败统一向 `stderr` 输出固定 `notice command failed stage=<stage>`。
- **公开查询兼容可观测**：公开 HTTP `NoticeList`（`/notices/v1/list`）对正常空表与存储失败保持完全一致的兼容响应（HTTP `200`、`CODE_SUCCEEDED`、空表），不改协议、不向客户端暴露差异；仅在服务层既有 `slog`（`module=notice/interface/v1/notice`）为每次完成业务查询的请求输出唯一固定字段 `notice_result`：存储失败优先判定并按 `ERROR` 输出原消息 `notice list failed`（`notice_result=store_error`），正常无公告按 `INFO` 输出 `notice list`（`notice_result=empty`），正常有公告在 DTO 转换完成后按 `INFO` 输出 `notice list`（`notice_result=available`）。日志级别高于 `INFO`（如 `WARN`/`ERROR`）时正常结果不可见，故障仍按 `ERROR` 可见；准入拒绝与 panic 恢复不伪报 `notice_result`，且不输出原异常、公告正文或客户端标记。
- **模板迁移**：`app/notice/configs.tmpl/config.yaml` 已与 `app/notice/internal/conf/conf.proto` 对齐；旧部署迁移时需移除无效的 `platform` 段，将 `data.postgres` 改为 `data.postgresql`（仅 `source`/`database`，PostgreSQL 连接与探测超时以所固定依赖 `tracepg.NewDB`/DSN 为准，不配置会被忽略的 `postgresql.dial_timeout`），补充 `server.health`（`8000`）与 `data.redis.dial_timeout`，并将业务端口调整为 `8100`/`9100`。
- **表结构初始化与运行期只读校验**：`app/notice/cmd/noticeschema` 提供独立命令 `lares-notice-schema init|verify`，通过 `stdin` 读取单行有界 PostgreSQL DSN（须显式指定 `dbname`），输出固定结果且不回显原错误或凭据。所有 SQL 统一显式限定 `public.notices`，避免 `search_path` 漂移；切换前须确认既有旧表位于 `public` 模式，否则会因缺表或读错模式失败。仅 `init` 在事务内持有 `pg_advisory_xact_lock` 执行 `CREATE TABLE IF NOT EXISTS public.notices` 并校验既有表结构，兼容已有正确表且不破坏旧数据，不自动迁移、不建角色、不授权限（由运维在隔离库预置）；初始化失败事务回滚，若提交结果未知须先执行 `verify` 确认。正式 `notice` 服务启动时由公开与管理两个仓储复用同一只读 `verify`，运行期不执行任何 DDL，不消耗序列，校验列类型、非空、主键、`id` 默认值与实际关联序列、无额外无默认值必填列（含域链 `NOT NULL`、域链 `CHECK` 及被表/列 `CHECK` 涉及的额外列，无有效非空默认值时保守拒绝，补可用默认值后兼容；结构检查不求值或解析任意 `CHECK`/动态表达式，也不覆盖任意业务约束、触发器或 RLS），以及受限运行角色对 `public` 模式的 `USAGE`、对 `public.notices` 的逐项 CRUD 权限（`SELECT`/`INSERT`/`UPDATE`/`DELETE`）与关联序列的 `USAGE`，不要求 `CREATE` 权限。若需回退至依赖启动期自动建表的旧版 `notice` 服务，须先恢复旧服务所需的 `CREATE` 权限前提，严禁删除 `public.notices` 表。

协议来源在 `api/`，生成代码在 `gen/`。本地工作区通过 `go.work` 引用 `deps/` 下的三个 Fabrica 模块。请在各自的源仓库维护共享代码。
