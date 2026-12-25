# lares 结构

`app/account/` 负责账号和认证，`app/notice/` 负责通知。修改认证流程时覆盖成功、过期与拒绝路径。

协议来源在 `api/`，生成代码在 `gen/`。本地工作区通过 `go.work` 引用 `deps/` 下的三个 Fabrica 模块。请在各自的源仓库维护共享代码。
