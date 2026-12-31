# lares 结构

`app/account/` 负责账号认证与签票，`app/notice/` 负责公告查询与管理。
历史迭代记录与回退基线见 [CHANGELOG.md](../CHANGELOG.md)，关键安全与启动决策见 [docs/adr/](adr/)。

## 1. 服务与端口契约

| 服务 | 注册名 | 健康端口 | HTTP 端口 | gRPC 端口 |
| --- | --- | --- | --- | --- |
| `account` | `lares.account.interface` | `0.0.0.0:8000` | `${POD_IP}:8100` | `${POD_IP}:9100` |
| `notice` | `lares.notice.interface` | `0.0.0.0:8000` | `${POD_IP}:8100` | `${POD_IP}:9100` |

每个实例必须独占私有控制目录 `/run/pantheon/control`（`0700`，`ops.sock` `0600`）。
协议来源在 `api/`，生成代码在 `gen/`；`deps/` 下三个 Fabrica 子模块经 `go.work` 映射。

## 2. 共享启动、准入与多地址注册

- `internal/admission` 提供按代准入、控制面排空、Kratos 生命周期保护与 etcd 注册租约。
- `internal/startup` 提供一次性配置快照（禁用 `Watch`）、Redis 安全日志适配器与启动静默门控。
- 注册成功且未取消/退场后才开启运行日志；失败统一输出 `<service> command failed stage=<stage>`。
- 多地址 etcd 由 `PANTHEON_ETCD_CLUSTER_ID` 开启，要求 1–16 去重规范地址并启动全量预检。

## 3. account 安全与会话契约

- 启动固定 `PANTHEON_SID`（默认 `1`，显式规范正 `int64`）与授权色 `label.color`，客户端不可覆盖。
- 第三方 JWT（`pkg/jwt`）强制校验非空 `aud` 与 `allowedIssuers`；非 DEV 启动检查 Apple/Google 必填项。
- 密码哈希 Argon2id 并发信号量支持 `ctx` 取消；不存在用户名走预计算 dummy hash。
- HTTP 公开认证入口挂有界每 IP 令牌桶限流（`PANTHEON_AUTH_RATE_LIMIT`，超限返 429）。
- `AccountAdmin` gRPC 窗口 `1 MiB`/流上限 `1024`，受 `PANTHEON_ADMIN_CALLERS` IPv4 白名单保护（未设默认 fail-closed）。
- `public.accounts` 含 `session_version`（迁移脚本见 `docs/migrations/001-account-session-version.sql`），支持撤销与封禁拦截。

## 4. notice 路由与只读表校验

- 公开 HTTP 暴露 `/notices/v1/list`；管理 HTTP 仅在 `dev` 环境挂载；管理 gRPC 面向受信内网。
- 查询日志通过固定 `notice_result` 字段区分 `empty`、`available`、`store_error`，不泄露异常原文。
- 启动期只读校验 `public.notices` 结构与受限角色权限，运行期不执行任何 DDL。
- 建表通过独立命令 `lares-notice-schema init|verify` 完成（仅 `stdin` 读取 DSN）。

## 5. 核心环境变量

| 变量 | 服务 | 默认 / 规则 |
| --- | --- | --- |
| `PANTHEON_SID` | Account | 未设默认 `1`；显式须为规范正 `int64` |
| `PANTHEON_SCHEMA_MODE` | Account | 默认 `verify`；建表 Job 显式 `init` |
| `PANTHEON_ETCD_CLUSTER_ID` | Account / Notice | 未设仅单地址；设置后 1–16 去重规范地址 |
| `PANTHEON_ADMIN_CALLERS` | Account | gRPC Admin 直连 IPv4 白名单；未设 fail-closed |
| `PANTHEON_AUTH_RATE_LIMIT` | Account | 格式 `<rate>:<burst>`，默认 `1.0:30` |
