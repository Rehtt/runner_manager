# runner_manager 项目情况

给维护者和 Agent 用的项目情况入口。编辑本仓库前先读完本文；行为、边界、配置或决策有变化时，同一轮改到与代码一致。

## 目标

HTTP 服务：校验调用方 key，在指定云上开启或销毁按量 / 竞价算力，并注册 **Gitea ephemeral runner**（接一个 job 后退出）。job 结束后由本服务销毁实例。

已对接 **腾讯云 CVM** 与 **RunPod Pod**（GPU / CPU，不是 Serverless）。其它云继续走 `internal/provider`。

## 职责边界

做：

- 监听 HTTP：手动创建 / 销毁实例，以及 Gitea `workflow_job` webhook 自动开实例
- 校验服务 `X-API-Key`（管理接口）；webhook 用 `webhook_secret` 验签；实例回连 `POST /v1/bootstrap` 用一次性 token
- 腾讯云按量（`POSTPAID_BY_HOUR`）或竞价（`SPOTPAID`）；竞价创建前询价再出价
- RunPod 按量走 REST v2（`POST /v2/pods`）；spot 走 GraphQL `podRentInterruptable`（v2 OpenAPI 无 `interruptible`，且 `unevaluatedProperties: false`）
- 请求与 webhook 的 `label_overrides` 可用 `provider` 覆盖 `defaults.provider`
- UserData 只带 Manager 公网 URL + 一次性 bootstrap token；实例启动后回连领取 Gitea registration token，再 `register --ephemeral`
- SQLite 持久化 job/实例状态；限额内排队，不丢 queued job
- 轮询 Gitea runner 是否还在，或收到 `completed` / `cancelled` 后销毁；进程重启后按 SQLite + 云补扫对账

不做：

- 包年包月、一次创建多台
- 制作预装镜像
- 随单个 job 的仓库切换 Gitea registration scope（scope 只走配置）
- RunPod Serverless
- 测试；除 README / LICENSE 外不另写手册

## 核心概念

| 术语 | 含义 |
| --- | --- |
| Instance | 腾讯云 CVM 或 RunPod Pod |
| Provider | `tencent` 或 `runpod` |
| charge_type | `postpaid` 或 `spot`（RunPod spot = interruptible，需 `spot_bid_per_gpu`，仅 GPU） |
| runner.mode | `prebaked`：只注册；`cloud_init`：先装 runner 再注册（腾讯云还会装 Docker） |
| ephemeral runner | `register --ephemeral` 后 `daemon`，只跑一个 job 然后退出并注销 |
| 裸 label | 配置 label 在第一个 `:` 之前，例如 `ubuntu-latest:docker://...` → `ubuntu-latest` |
| manager.id | 本进程标识，必填，`[a-zA-Z0-9-]` |
| ManagedBy / ManagerID / JobID | 腾讯云 Tag：`ManagedBy=runner-manager`、`ManagerID=<manager.id>`、`JobID=<workflow_job.id 或 0>` |
| runner-manager-\<id\>- | RunPod pod 名称前缀：`runner-manager-<manager.id>-job-<jobID>-<rand>` 或 `...-manual-<rand>` |
| bootstrap token | 随机、默认 10 分钟；只存 SHA-256。领取最多 3 次，拿到 Gitea token 后再作废 |
| origin | `webhook` 或 `manual`；手动创建失败不重试 |

腾讯云 runner 名 = CVM `InstanceId`（开机后从 metadata 读）。RunPod runner 名 = `$RUNPOD_POD_ID`。

## HTTP

标准库 `net/http`，JSON。

| 方法 | 路径 | 鉴权 | 说明 |
| --- | --- | --- | --- |
| GET | `/healthz` | 无 | 探活 |
| POST | `/v1/instances` | `X-API-Key` | 同步创建（`context.Background` + 2 分钟超时）。满限额 `429`。body 可带 `provider` / `image` / `region` / `charge_type` |
| GET | `/v1/jobs` | `X-API-Key` | 列出 job 状态（`?state=` 过滤）。不含 bootstrap hash。带 `active` 计数 |
| DELETE | `/v1/instances/{id}` | `X-API-Key` | 库中有记录则用其 provider/region；否则 query 必须带 `provider`。腾讯云还要 `region` |
| POST | `/v1/webhooks/gitea` | `X-Gitea-Signature`（兼容 `X-Hub-Signature-256`） | `queued` 落库后 `202`；`completed` / `cancelled` 立即销毁 |
| POST | `/v1/bootstrap` | 一次性 bootstrap token | 实例领取 Gitea registration token；校验 token + `instance_id`；最多 3 次，取到 Gitea token 后再作废 |

Server 超时：`ReadHeaderTimeout` 10s、`ReadTimeout` 15s、`WriteTimeout` 3m（手动创建仍同步）、`IdleTimeout` 60s。

- 管理接口 key 错误一律 `401`，不区分是否存在。
- 手动 POST 成功 `201`：`id` / `provider` / `region` / `charge_type` / `status`。
- Provider 解析：请求 / override → `defaults.provider`；都空则 `400`。
- 至少配置一家云。只配 RunPod 时不要求腾讯云密钥和 VPC。
- 腾讯云 `region` 必须在 `tencent.regions`。RunPod `region` 是数据中心 id；`datacenters` 非空时必须在列表中，空则可省略交给调度。
- 不把 `api_key`、云密钥或 Gitea registration token 写入 UserData。

Webhook：

- HMAC-SHA256 校验原始 body；`X-Gitea-Signature` 为无前缀 hex；`X-Hub-Signature-256` 为 `sha256=` 前缀。
- job labels 与配置 labels 的裸 label 有交集才入队，否则 `200` 忽略。
- 默认用 `defaults.provider` / `defaults.image` / `defaults.region` / `defaults.charge_type`；命中的裸 label 若在 `label_overrides` 则覆盖对应字段（含 `provider`）。
- `queued`：写入 SQLite `received` 后 `202`，worker 有空位再创建。同一 `workflow_job.id` 未过 GC 再投递返回 `200 duplicate`。`failed` 由 worker 按指数退避重试，webhook 再来视为接受并唤醒 worker。已 `abandoned` 的 job 再投递返回 `200 duplicate`，不复活。
- `completed` / `cancelled`：按 `job_id` 找实例并 Destroy。payload 带 `runner_name` 且非空时必须等于 instance id，否则不销毁。仍在排队（无 instance）则标 `destroyed`，不再创建。
- 超限不丢任务：job 留在 `received`，Gitea 侧保持 queued。

## 配置

启动：`./runner_manager -config config.yaml`。示例见 `config.example.yaml`。

必填：`manager.id`、`manager.public_url`（实例须能访问，无尾斜杠；须为带 host 的 http/https URL）、`store.path`。`manager.bootstrap_ttl` 默认 10m。

`limits.max_instances` 以及可选的 `limits.providers` / `limits.labels`；未配或 `0` 表示该层不另限。占用槽位的状态：`creating` / `created` / `registered` / `destroying`。`received` 只排队。`limits.labels` 的 key 既不在 `gitea.labels` 裸 label 里、也不在 `label_overrides` 里时，启动打 Warn（该分项永远不会命中）。

`lifecycle` 额外项（均可省略，取默认）：`create_concurrency` 默认 3；`max_attempts` 默认 5；`retry_backoff` 默认 30s（指数 ×2，上限 `retry_backoff_max` 默认 10m）；`destroy_retry_interval` 默认 1m；`shutdown_timeout` 默认 2m30s。

`store.path`：SQLite 文件。Docker 示例为 `/data/runner_manager.db`，需可写卷 `./data:/data`（镜像用户 uid 65532）。

环境变量可覆盖密钥：`API_KEY`、`TENCENTCLOUD_SECRET_ID`、`TENCENTCLOUD_SECRET_KEY`、`GITEA_TOKEN`、`GITEA_WEBHOOK_SECRET`、`RUNPOD_API_KEY`。

Gitea registration token 仅在 bootstrap 时按 `gitea.scope` 现取：

- `instance`：`POST /api/v1/admin/actions/runners/registration-token`
- `org`：`POST /api/v1/orgs/{org}/actions/runners/registration-token`
- `repo`：`POST /api/v1/repos/{owner}/{repo}/actions/runners/registration-token`

腾讯云竞价：`DescribeZoneInstanceConfigInfos` 取当前单价，`MaxPrice = 单价 × spot_price_buffer`；若配置了 `spot_max_price` 再取较小值。询价失败且没有上限则拒绝创建。

RunPod：

- `image` 为 Docker 镜像，不是 CVM ImageId。
- `compute` 必须是 `gpu` 或 `cpu`：gpu 带 `gpu.{id,count}`；cpu 带 `cpu.{id,vcpuCount}`（vCPU ≥ 2）。
- `cloud` 默认 `SECURE`。
- postpaid：`POST https://api.runpod.io/v2/pods`，`Authorization: Bearer`，`args` 以 `bash -lc` 执行脚本。
- spot：GraphQL `podRentInterruptable`，必须配置 `spot_bid_per_gpu`；CPU 不支持 spot。
- 销毁：`DELETE /v2/pods/{id}`，404 视为成功。

## 生命周期

权威状态在 SQLite（`internal/store`）。重启后：云 `ListManaged`（按 ManagerID 过滤）与库对账；Gitea runner 轮询仍是兜底。

| 状态 | 含义 |
| --- | --- |
| received | webhook 已入队，尚未占云槽 |
| creating | 正在调云 API；已生成 bootstrap token |
| created | 云上已有实例，尚未在 Gitea 看到同名 runner；超过 `register_timeout` 销毁 |
| registered | 已看到 runner；runner 消失则销毁 |
| destroying | 正在销毁；运行期按 `destroy_retry_interval` 重试，不设放弃上限 |
| destroyed | 已销毁；保留 `job_gc_after`（默认 24h）防 webhook 重放 |
| failed | 创建失败；worker 换新 bootstrap token，按指数退避重试 |
| abandoned | 达 `max_attempts` 或手动创建失败；不占槽，随 `job_gc_after` 删除 |
| （created/registered） | 超过 `max_lifetime`（从实例创建时间计）→ 销毁 |

`origin`：`webhook` 或 `manual`。手动创建失败直接 `abandoned`，不会被 worker 重领。

Create 报错且 `job_id != 0` 时，先 `ListManaged` 按 JobID 核对，命中则记为 `created`，避免超时重复开机。若失败时 `instance_id` 已被 bootstrap 回填（实例确实起来了），同样转 `created` 交给回收，不计失败、不重开。

Bootstrap：先校验 token（最多 3 次）再取 Gitea registration token，成功后才作废 hash。校验通过时若行内 `instance_id` 为空则回填。

回收顺序：`completed`/`cancelled` webhook → runner 消失 → `max_lifetime` / `register_timeout`。Reaper 每轮只拉一次 Gitea runner 名字集合；拉取失败时只做 `max_lifetime`，不做 gone 判定。

销毁对「实例已不存在」视为成功。`destroying` 重试失败后会刷新 `updated_at`，保证 `destroy_retry_interval` 节流生效（`Destroy` 在 provider/region 校验失败时不会自己刷新）。

关停：`http.Shutdown` → 等 webhook 销毁 goroutine → 等 worker 在飞创建结束，总预算 `shutdown_timeout`。Docker 需 `stop_grace_period: 3m`，否则 10s 就被 SIGKILL。

启动对账：

- 云上有、库无：按 Tag/名称 Adopt 为 `created`（带回 JobID）
- 库为 `creating` 且无 instance_id：放回队列立即重试，**不计 attempts**（重启不等于云端拒绝过）；`manual` 直接 `abandoned`
- 库为 `creating` 且有 instance_id：云上还在则转 `created`，不在则标 `destroyed`
- 库为 `created`/`registered` 且云上无：标 `destroyed`
- 库为 `destroying`：再 Destroy 一次

## 代码布局

Go module：`github.com/rehtt/runner_manager`。

- `cmd/server`：入口，按配置注册已启用的 Provider，打开 SQLite，启动 HTTP、worker 与 Reaper；关停等 in-flight
- `internal/config`：YAML + 环境变量；`manager` / `store` / `limits` / `lifecycle`
- `internal/store`：GORM + 免 CGO SQLite（`glebarez/sqlite` / `modernc.org/sqlite`）；jobs 表、幂等、限额、bootstrap hash、退避、GC
- `internal/api`：路由、鉴权、webhook 202、bootstrap、`GET /v1/jobs`
- `internal/manager`：选 Provider、provision、销毁、bootstrap 兑换、Create 失败后按 JobID 核对
- `internal/provider`：`Create` / `Destroy` / `ListManaged` / `SpotPrice`；`CreateRequest` 带 ManagerID / JobID
- `internal/provider/tencent`：CVM
- `internal/provider/runpod`：REST v2 + GraphQL spot
- `internal/gitea`：token、一次拉取 runner 名字集合、webhook 验签与解析
- `internal/userdata`：`Render` / `RenderRunPod`（bootstrap，不含 Gitea token）
- `internal/lifecycle`：worker 按限额有界并发创建；Reaper 对账、destroying 重试与兜底回收

## 已确认决策

- 创建参数以配置为默认，请求可覆盖 provider、镜像、地区、计费类型。
- 腾讯云 VPC / 子网 / 安全组 / 可用区按地域分项；RunPod 无 VPC。
- RunPod v2 无 interruptible，spot 必须配 `spot_bid_per_gpu`，且仅 GPU。
- 注册 token 由实例回连 bootstrap 领取；销毁仍不依赖实例回连（webhook + 轮询）。
- webhook 不随 job 仓库改 registration scope。
- 预装镜像内容由运营保证；缺 runner 会停在 created 直到超时销毁。
- 超限：webhook 排队；手动创建返回 429。
- 发版：推送 `v*` tag（如 `v0.1.0`）触发 [`.github/workflows/release.yml`](.github/workflows/release.yml)。其它 tag 不发版。
- 对外文档是中文 [`README.md`](README.md)；许可 MIT（[`LICENSE`](LICENSE)）。对内情况只写本文。

## 发版产物

- GitHub Releases 附件：`runner_manager_linux_amd64`、`runner_manager_linux_arm64`、`runner_manager_darwin_amd64`、`runner_manager_darwin_arm64`
- GitHub Packages（ghcr.io）多架构镜像（linux/amd64 + linux/arm64）：`ghcr.io/<owner>/runner_manager:<tag>`，同时打无 `v` 前缀版本号和 `latest`。仓库私有时包默认私有，拉取需 `docker login ghcr.io`。

## 当前进度

已落地腾讯云 + RunPod、SQLite 状态机、bootstrap token、实例限额、Docker、发版 workflow、README / LICENSE。

启动：

- 本地：`go build -o runner_manager ./cmd/server`，然后 `./runner_manager -config config.yaml`（从 `config.example.yaml` 复制；`store.path` 可改为本地文件）。
- Docker：复制 `config.example.yaml` → `config.yaml`，复制 `.env.example` → `.env` 并填密钥，`mkdir -p data`（需对 uid 65532 可写），然后 `docker compose up -d --build`。镜像不打包 `config.yaml`；密钥由环境变量覆盖。

相关文件：`README.md`、`LICENSE`、`Dockerfile`、`docker-compose.yml`、`.env.example`、`.dockerignore`、`.github/workflows/release.yml`。`.env`、`config.yaml`、SQLite 文件均不入库。
