# runner_manager 项目情况

给维护者和 Agent 用的项目情况入口。编辑本仓库前先读完本文；行为、边界、配置或决策有变化时，同一轮改到与代码一致。

## 目标

HTTP 服务：校验调用方 key，在指定云上开启或销毁按量 / 竞价虚机，并在虚机上注册 **Gitea ephemeral runner**（接一个 job 后退出）。job 结束后由本服务销毁实例。

本期只对接 **腾讯云 CVM**。其它云通过 `internal/provider` 接口后续扩展。

## 职责边界

做：

- 监听 HTTP：手动创建 / 销毁实例，以及 Gitea `workflow_job` webhook 自动开实例
- 校验服务 `X-API-Key`（管理接口）；webhook 用 `webhook_secret` 验签
- 腾讯云按量（`POSTPAID_BY_HOUR`）或竞价（`SPOTPAID`）；竞价创建前询价再出价
- UserData 注册 ephemeral runner：`prebaked`（默认，镜像已预装 Docker + runner）或 `cloud_init`（开机现场安装）
- 轮询 Gitea runner 是否还在，超时或 job 结束后销毁；进程重启后按腾讯云 Tag 补扫

不做：

- 包年包月、一次创建多台
- 制作预装镜像（镜像由运营在腾讯云侧准备）
- 随单个 job 的仓库切换 Gitea registration scope（scope 只走配置）
- 测试；除 README / LICENSE 外不另写手册

## 核心概念

| 术语 | 含义 |
| --- | --- |
| Instance | 腾讯云 CVM，本服务管理的一台虚机 |
| Provider | 云厂商适配；当前仅 `tencent` |
| charge_type | `postpaid`（按量）或 `spot`（竞价） |
| runner.mode | `prebaked`：UserData 只注册；`cloud_init`：先装 Docker 和 runner 再注册 |
| ephemeral runner | `register --ephemeral` 后 `daemon`，只跑一个 job 然后退出并注销 |
| 裸 label | 配置 label 在第一个 `:` 之前的部分，例如 `ubuntu-latest:docker://...` → `ubuntu-latest` |
| ManagedBy | 实例 Tag：`ManagedBy=runner-manager`，用于补扫本服务创建的机器 |

Runner 在 Gitea 上的名称使用腾讯云 `InstanceId`。UserData 在创建时还不知道 ID，开机后从腾讯云 metadata（`metadata.tencentyun.com` / `169.254.0.23`）读取。

## HTTP

标准库 `net/http`，JSON。

| 方法 | 路径 | 鉴权 | 说明 |
| --- | --- | --- | --- |
| GET | `/healthz` | 无 | 探活 |
| POST | `/v1/instances` | `X-API-Key` | 创建。body 字段均可省略，省略用配置默认值 |
| DELETE | `/v1/instances/{id}?region=` | `X-API-Key` | 强制销毁，`region` 必填 |
| POST | `/v1/webhooks/gitea` | `X-Gitea-Signature`（兼容 `X-Hub-Signature-256`） | 仅处理 `workflow_job` + `action=queued` |

- 管理接口 key 错误一律 `401`，不区分是否存在。
- POST 成功 `201`：`id` / `provider` / `region` / `charge_type` / `status`。
- `region` 必须在 `tencent.regions` 中有 VPC / 可用区 / 安全组，否则 `400`。
- 不把 `api_key` 或腾讯云密钥写入 UserData。

Webhook：

- HMAC-SHA256 校验原始 body；`X-Gitea-Signature` 为无前缀 hex；`X-Hub-Signature-256` 为 `sha256=` 前缀。
- job labels 与配置 labels 的裸 label 有交集才开实例，否则 `200` 忽略。
- 默认用 `defaults.image` / `defaults.region` / `defaults.charge_type`；命中的裸 label 若在 `label_overrides` 则覆盖对应字段。
- 以 `workflow_job.id` 幂等：已成功开过的 id 再投递返回 `200`；创建失败 `5xx` 且不记 id，便于 Gitea 重试。

## 配置

启动：`./runner_manager -config config.yaml`。示例见 `config.example.yaml`。

环境变量可覆盖密钥：`API_KEY`、`TENCENTCLOUD_SECRET_ID`、`TENCENTCLOUD_SECRET_KEY`、`GITEA_TOKEN`、`GITEA_WEBHOOK_SECRET`。

Gitea registration token 按 `gitea.scope`：

- `instance`：`POST /api/v1/admin/actions/runners/registration-token`
- `org`：`POST /api/v1/orgs/{org}/actions/runners/registration-token`
- `repo`：`POST /api/v1/repos/{owner}/{repo}/actions/runners/registration-token`

竞价：`DescribeZoneInstanceConfigInfos` 取当前单价，`MaxPrice = 单价 × spot_price_buffer`；若配置了 `spot_max_price` 再取较小值。询价失败且没有上限则拒绝创建。

## 生命周期

内存跟踪；重启后按 Tag + 配置地域 `DescribeInstances` 补扫。

| 状态 | 含义 |
| --- | --- |
| pending | 已创建，尚未在 Gitea 看到同名 runner；超过 `register_timeout` 销毁 |
| registered | 已看到 runner |
| done | 曾经出现过、现已消失 → 销毁 |
| （任意） | 超过 `max_lifetime` → 销毁 |

销毁对「实例已不存在」视为成功。

## 代码布局

Go module：`github.com/rehtt/runner_manager`。

- `cmd/server`：入口，加载配置，启动 HTTP 与生命周期循环
- `internal/config`：YAML + 环境变量
- `internal/api`：路由、鉴权、webhook
- `internal/manager`：创建编排（Gitea token → UserData → Provider → 跟踪）
- `internal/provider`：`Create` / `Destroy` / `ListManaged` / `SpotPrice`
- `internal/provider/tencent`：CVM
- `internal/gitea`：token、按 name 查 runner、webhook 验签与 queued 解析
- `internal/userdata`：双模式脚本
- `internal/lifecycle`：状态机与定时销毁

## 已确认决策

- 创建参数以配置为默认，请求可覆盖镜像、地区、计费类型。
- VPC / 子网 / 安全组 / 可用区按地域分项，不能全局共用一份。
- 自动销毁由管理端轮询 Gitea，不依赖虚机回连。
- webhook 不随 job 仓库改 registration scope。
- 预装镜像内容由运营保证；缺 Docker/runner 会停在 pending 直到超时销毁。
- 发版：推送 `v*` tag（如 `v0.1.0`）触发 [`.github/workflows/release.yml`](.github/workflows/release.yml)。其它 tag 不发版。
- 对外文档是中文 [`README.md`](README.md)；许可 MIT（[`LICENSE`](LICENSE)）。对内情况只写本文。

## 发版产物

- GitHub Releases 附件：`runner_manager_linux_amd64`、`runner_manager_linux_arm64`、`runner_manager_darwin_amd64`、`runner_manager_darwin_arm64`
- GitHub Packages（ghcr.io）多架构镜像（linux/amd64 + linux/arm64）：`ghcr.io/<owner>/runner_manager:<tag>`，同时打无 `v` 前缀版本号和 `latest`。仓库私有时包默认私有，拉取需 `docker login ghcr.io`。

## 当前进度

初始化已落地：

- `PROJECT.md` 与 `.cursor/rules/read-project.mdc`
- 对外 [`README.md`](README.md)、[`LICENSE`](LICENSE)（MIT）
- `cmd/server` HTTP 服务：`/healthz`、`POST/DELETE /v1/instances`、`POST /v1/webhooks/gitea`
- 腾讯云 CVM 创建 / 销毁 / Tag 补扫 / 竞价询价
- Gitea registration token、按 name 查 runner、webhook 验签与 queued 匹配
- UserData 双模式（`prebaked` / `cloud_init`）
- 生命周期轮询：register 超时、runner 消失、max_lifetime

启动：

- 本地：`go build -o runner_manager ./cmd/server`，然后 `./runner_manager -config config.yaml`（从 `config.example.yaml` 复制）。
- Docker：复制 `config.example.yaml` → `config.yaml`，复制 `.env.example` → `.env` 并填密钥，然后 `docker compose up -d --build`。镜像不打包 `config.yaml`；密钥由环境变量覆盖（`API_KEY`、`TENCENTCLOUD_SECRET_ID`、`TENCENTCLOUD_SECRET_KEY`、`GITEA_TOKEN`、`GITEA_WEBHOOK_SECRET`）。

相关文件：`README.md`、`LICENSE`、`Dockerfile`、`docker-compose.yml`、`.env.example`、`.dockerignore`、`.github/workflows/release.yml`。`.env` 与 `config.yaml` 均不入库。
