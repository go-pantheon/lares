# lares 结构

`app/account/` 负责账号和认证，`app/notice/` 负责通知。修改认证流程时覆盖成功、过期与拒绝路径。

`internal/admission/` 提供 `account` 与 `notice` 共享的按代准入、私有控制面排空、Kratos 生命周期保护与单 etcd 注册租约语义。各服务通过独立构造函数固定注册服务名（`account` 为 `lares.account.interface`，`notice` 为 `lares.notice.interface`），禁止互替。

## notice 运行与路由约定

- **端口与注册**：独立健康检查监听 `8000`（提供 `/readyz`，不写入 etcd 发现端点）；业务 HTTP 监听 `8100`，业务 gRPC 监听 `9100`，注册地址须为可路由的非零单宿主 IP。
- **路由边界**：公开 HTTP 暴露 `/notices/v1/list`；管理 HTTP `/admin/notices/*` 仅在 `label.profile == dev`（不区分大小写）时挂载；管理 gRPC `NoticeAdmin` 面向受信内网调用。
- **准入与排空**：正式服务通过 Wire 注入 PostgreSQL 与 Redis 真实探活及 etcd 注册；未就绪、探活过期（3s 新鲜度）、失权或排空时同时拒绝 HTTP 与 gRPC，排空上限 30s 等待在途请求与连接，失败以非零状态退出。
- **独占控制目录**：每个服务实例必须独占 `/run/pantheon/control`（目录 `0700`，socket `ops.sock` `0600`），严禁 `notice` 与 `account` 或多个实例共享同一控制目录。控制命令为 `-drain-status` 与 `-drain <id>`。
- **日志与错误保护**：HTTP/gRPC 访问日志与 panic 恢复仅输出传输摘要（`kind`/`component`/`operation`/`code`/`latency`），不输出业务载荷、请求体、异常原文或凭据；启动和配置加载失败仅输出通用错误。
- **公开查询兼容可观测**：公开 HTTP `NoticeList`（`/notices/v1/list`）对正常空表与存储失败保持完全一致的兼容响应（HTTP `200`、`CODE_SUCCEEDED`、空表），不改协议、不向客户端暴露差异；仅在服务层既有 `slog`（`module=notice/interface/v1/notice`）为每次完成业务查询的请求输出唯一固定字段 `notice_result`：存储失败优先判定并按 `ERROR` 输出原消息 `notice list failed`（`notice_result=store_error`），正常无公告按 `INFO` 输出 `notice list`（`notice_result=empty`），正常有公告在 DTO 转换完成后按 `INFO` 输出 `notice list`（`notice_result=available`）。日志级别高于 `INFO`（如 `WARN`/`ERROR`）时正常结果不可见，故障仍按 `ERROR` 可见；准入拒绝与 panic 恢复不伪报 `notice_result`，且不输出原异常、公告正文或客户端标记。
- **模板迁移**：`app/notice/configs.tmpl/config.yaml` 已与 `app/notice/internal/conf/conf.proto` 对齐；旧部署迁移时需移除无效的 `platform` 段，将 `data.postgres` 改为 `data.postgresql`（仅 `source`/`database`，PostgreSQL 连接与探测超时以所固定依赖 `tracepg.NewDB`/DSN 为准，不配置会被忽略的 `postgresql.dial_timeout`），补充 `server.health`（`8000`）与 `data.redis.dial_timeout`，并将业务端口调整为 `8100`/`9100`。

协议来源在 `api/`，生成代码在 `gen/`。本地工作区通过 `go.work` 引用 `deps/` 下的三个 Fabrica 模块。请在各自的源仓库维护共享代码。
