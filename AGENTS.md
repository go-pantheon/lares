# lares 开发指南

先核对当前分支和 `git status --short`，保留已有改动。修改前阅读 [仓库结构](docs/architecture.md) 和 [检查说明](docs/conventions.md)。

`app/account/` 负责账号和认证，`app/notice/` 负责通知。修改认证流程时覆盖成功、过期与拒绝路径。

在仓库根目录运行 `python3 -B tools/check.py quick`。交付前运行 `python3 -B tools/check.py full`，说明失败或未执行的检查。改动行为时补充相应的测试或验证样例。

提交、推送、发布或更改依赖、子模块和许可证前，确认用户已授权。
