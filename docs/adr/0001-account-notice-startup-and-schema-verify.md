# ADR-0001：Lares 启动配置门控、只读 Schema 校验与账号防护

- **状态**：已采纳
- **范围**：`app/account`、`app/notice`、`internal/startup`、`internal/admission`

## 决策
- 启动使用同步一次性配置快照（禁用 `Watch`），注册成功且上下文未取消前保持日志静默。
- 失败与清理统一输出 `<service> command failed stage=<stage>`，零配置原值/DSN/凭据泄露。
- 表结构初始化（`init`）与运行期只读校验（`verify`）分离，运行角色禁持 `CREATE` 权限。
- 账号安全边界：强校验 JWT `iss`/`aud`、Argon2id 信号量支持 `ctx` 取消、限流配合 dummy hash。
- `AccountAdmin` gRPC 使用 `PANTHEON_ADMIN_CALLERS` 直连 IPv4 白名单（未设默认 fail-closed）。
- 会话支持服务端 `session_version` 撤销与非零 `State` 封禁拦截，兼容未过期旧 `v1.Session` 密文。
