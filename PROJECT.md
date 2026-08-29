# runner_manager 项目情况

给维护者和 Agent 用的项目情况入口。编辑本仓库前先读完本文；行为、边界、配置或决策有变化时，同一轮改到与代码一致。

## 目标

HTTP 服务：校验调用方 key，在指定云上开启或销毁按量 / 竞价算力，并注册 **Gitea ephemeral runner**（接一个 job 后退出）。job 结束后由本服务销毁实例。

已对接 **腾讯云 CVM** 与 **RunPod Pod**（GPU / CPU，不是 Serverless）。其它云继续走 `internal/provider`。

## 职责边界

做：

- 监听 HTTP：手动创建 / 销毁实例，以及 Gitea `workflow_job` webhook 自动开实例
- 校验服务 `X-API-Key`（管理接口）；webhook 用 `webhook_secret` 验签
- 腾讯云按量（`POSTPAID_BY_HOUR`）或竞价（`SPOTPAID`）；竞价创建前询价再出价
- RunPod 按量走 REST v2（`POST /v2/pods`）；spot 走 GraphQL `podRentInterruptable`（v2 OpenAPI 无 `interruptible`，且 `unevaluatedProperties: false`）
- 请求与 webhook 的 `label_overrides` 可用 `provider` 覆盖 `defaults.provider`
- UserData 注册 ephemeral runner：`prebaked` 或 `cloud_init`；RunPod 用 `$RUNPOD_POD_ID`，`cloud_init` 不装 Docker
- 轮询 Gitea runner 是否还在，超时或 job 结束后销毁；进程重启后补扫（腾讯云 Tag、RunPod 名称前缀）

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
| ManagedBy | 腾讯云 Tag：`ManagedBy=runner-manager` |
| runner-manager- | RunPod pod 名称前缀，用于补扫（无 Tag API） |

腾讯云 runner 名 = CVM `InstanceId`（开机后从 metadata 读）。RunPod runner 名 = `$RUNPOD_POD_ID`。

## HTTP

标准库 `net/http`，JSON。

| 方法 | 路径 | 鉴权 | 说明 |
| --- | --- | --- | --- |
| GET | `/healthz` | 无 | 探活 |
| POST | `/v1/instances` | `X-API-Key` | 创建。body 可带 `provider` / `image` / `region` / `charge_type`，省略用配置默认值 |
| DELETE | `/v1/instances/{id}` | `X-API-Key` | 已跟踪则用跟踪的 provider；否则 query 必须带 `provider`。腾讯云还要 `region` |
| POST | `/v1/webhooks/gitea` | `X-Gitea-Signature`（兼容 `X-Hub-Signature-256`） | 仅处理 `workflow_job` + `action=queued`；override 可带 `provider` |

- 管理接口 key 错误一律 `401`，不区分是否存在。
- POST 成功 `201`：`id` / `provider` / `region` / `charge_type` / `status`。
- Provider 解析：请求 / override → `defaults.provider`；都空则 `400`。
- 至少配置一家云。只配 RunPod 时不要求腾讯云密钥和 VPC。
- 腾讯云 `region` 必须在 `tencent.regions`。RunPod `region` 是数据中心 id；`datacenters` 非空时必须在列表中，空则可省略交给调度。
- 不把 `api_key` 或云密钥写入 UserData；registration token 仍会进启动脚本。

Webhook：

- HMAC-SHA256 校验原始 body；`X-Gitea-Signature` 为无前缀 hex；`X-Hub-Signature-256` 为 `sha256=` 前缀。
- job labels 与配置 labels 的裸 label 有交集才开实例，否则 `200` 忽略。
- 默认用 `defaults.provider` / `defaults.image` / `defaults.region` / `defaults.charge_type`；命中的裸 label 若在 `label_overrides` 则覆盖对应字段（含 `provider`）。
- 以 `workflow_job.id` 幂等：已成功开过的 id 再投递返回 `200`；创建失败 `5xx` 且不记 id，便于 Gitea 重试。

## 配置

启动：`./runner_manager -config config.yaml`。示例见 `config.example.yaml`。

环境变量可覆盖密钥：`API_KEY`、`TENCENTCLOUD_SECRET_ID`、`TENCENTCLOUD_SECRET_KEY`、`GITEA_TOKEN`、`GITEA_WEBHOOK_SECRET`、`RUNPOD_API_KEY`。

Gitea registration token 按 `gitea.scope`：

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

内存跟踪。重启后：腾讯云按 Tag + 配置地域 `DescribeInstances` 补扫；RunPod 按名称前缀 `runner-manager-` 列表补扫。

| 状态 | 含义 |
| --- | --- |
| pending | 已创建，尚未在 Gitea 看到同名 runner；超过 `register_timeout` 销毁 |
| registered | 已看到 runner |
| done | 曾经出现过、现已消失 → 销毁 |
| （任意） | 超过 `max_lifetime` → 销毁 |

销毁对「实例已不存在」视为成功。

## 代码布局

Go module：`github.com/rehtt/runner_manager`。

- `cmd/server`：入口，按配置注册已启用的 Provider，启动 HTTP 与生命周期循环
- `internal/config`：YAML + 环境变量；`defaults.provider`、按启用云校验
- `internal/api`：路由、鉴权、webhook
- `internal/manager`：`map[string]provider.Provider`，按解析出的 provider 选实现
- `internal/provider`：`Create` / `Destroy` / `ListManaged` / `SpotPrice`
- `internal/provider/tencent`：CVM
- `internal/provider/runpod`：REST v2 + GraphQL spot
- `internal/gitea`：token、按 name 查 runner、webhook 验签与 queued 解析
- `internal/userdata`：`Render`（腾讯云）/ `RenderRunPod`
- `internal/lifecycle`：`Tracked.Provider`；Recover 遍历所有已启用 Provider

## 已确认决策

- 创建参数以配置为默认，请求可覆盖 provider、镜像、地区、计费类型。
- 腾讯云 VPC / 子网 / 安全组 / 可用区按地域分项；RunPod 无 VPC。
- RunPod v2 无 interruptible，spot 必须配 `spot_bid_per_gpu`，且仅 GPU。
- 自动销毁由管理端轮询 Gitea，不依赖实例回连。
- webhook 不随 job 仓库改 registration scope。
- 预装镜像内容由运营保证；缺 runner 会停在 pending 直到超时销毁。
- 发版：推送 `v*` tag（如 `v0.1.0`）触发 [`.github/workflows/release.yml`](.github/workflows/release.yml)。其它 tag 不发版。
- 对外文档是中文 [`README.md`](README.md)；许可 MIT（[`LICENSE`](LICENSE)）。对内情况只写本文。

## 发版产物

- GitHub Releases 附件：`runner_manager_linux_amd64`、`runner_manager_linux_arm64`、`runner_manager_darwin_amd64`、`runner_manager_darwin_arm64`
- GitHub Packages（ghcr.io）多架构镜像（linux/amd64 + linux/arm64）：`ghcr.io/<owner>/runner_manager:<tag>`，同时打无 `v` 前缀版本号和 `latest`。仓库私有时包默认私有，拉取需 `docker login ghcr.io`。

## 当前进度

已落地腾讯云 + RunPod 多 Provider、Docker、发版 workflow、README / LICENSE。

启动：

- 本地：`go build -o runner_manager ./cmd/server`，然后 `./runner_manager -config config.yaml`（从 `config.example.yaml` 复制）。
- Docker：复制 `config.example.yaml` → `config.yaml`，复制 `.env.example` → `.env` 并填密钥，然后 `docker compose up -d --build`。镜像不打包 `config.yaml`；密钥由环境变量覆盖。

相关文件：`README.md`、`LICENSE`、`Dockerfile`、`docker-compose.yml`、`.env.example`、`.dockerignore`、`.github/workflows/release.yml`。`.env` 与 `config.yaml` 均不入库。
