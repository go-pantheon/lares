# Account Service / 账号服务

Authentication and authorization service supporting username/password and Apple/Google/Facebook login, issuing `Session` and `AuthToken` for Janus gateway handshakes (`lares.account.interface`).

## Configuration Templates / 配置模板

Copy all three tracked files from `configs.tmpl/` to your untracked local `configs/` directory:

- `configs.tmpl/config.yaml`: `label` (`service=lares.account.interface`, `zone`, `node`), `server.health` (`0.0.0.0:8000`), `server.http` (`${POD_IP}:8100`), `server.grpc` (`${POD_IP}:9100`), `data.postgresql`, `data.redis`, and `platform` placeholders (`apple.aud_app`/`aud_web`, `google`, `facebook`).
- `configs.tmpl/registry.yaml`: `etcd.endpoints` (`${ETCD_ENDPOINT:localhost:2379}` for single-node dev; set `PANTHEON_ETCD_CLUSTER_ID` with 1–16 endpoints for multi-endpoint clusters).
- `configs.tmpl/secret.yaml`: top-level AES keys `token_key`, `session_key`, and `platform_key` (16/24/32 bytes each; `token_key` must match Janus `account_aes_key`).

## Startup & Contract / 启动与运行契约

- **Ports**: health `/readyz` on `0.0.0.0:8000` (not registered to etcd); business HTTP on `<POD_IP>:8100` and gRPC on `<POD_IP>:9100` (non-unspecified IP required; legacy `8001`/`9001` rejected).
- **Developer-Supplied Env / Credentials**: provide `PANTHEON_NODE`, `PANTHEON_POD_IP`, `PANTHEON_POSTGRES_SOURCE`, `PANTHEON_POSTGRES_DATABASE`, `PANTHEON_REDIS_ADDR`, `PANTHEON_TOKEN_KEY`, `PANTHEON_SESSION_KEY`, and `PANTHEON_PLATFORM_KEY` (plus real OAuth credentials outside `DEV`). Missing required fields or unregistrable addresses are rejected during startup/registration.
- **Schema Mode**: one-shot initialization uses `PANTHEON_SCHEMA_MODE=init` (unchanged Job contract); normal startup runs read-only `verify`.
- **Control Directory**: each instance must own an exclusive private `/run/pantheon/control` directory (`0700`, `ops.sock` `0600`), never shared with `notice` or other instances (`-drain-status` / `-drain <id>`).
