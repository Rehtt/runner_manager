# runner_manager

按需在腾讯云或 RunPod 开启或销毁按量 / 竞价算力，并注册 [Gitea](https://gitea.com) ephemeral runner：接完一个 job 后，由本服务销毁实例。

## 能力

- HTTP 管理接口，用 `X-API-Key` 鉴权
- 监听 Gitea `workflow_job` webhook：`queued` 入队后按限额开实例；`completed` / `cancelled` 立即回收
- 创建时指定云、镜像、地区、计费类型（`postpaid` / `spot`）
- 腾讯云：CVM ImageId + VPC；RunPod：Docker 镜像 + 数据中心，GPU / CPU 可配
- UserData 双模式：`prebaked`（镜像已有 runner）或 `cloud_init`（开机安装；RunPod 容器内不装 Docker）
- 腾讯云竞价先询价再出价；RunPod spot 走 GraphQL interruptible（需 `spot_bid_per_gpu`）
- job 结束后自动销毁；也可 HTTP 强制销毁

## 工作流

Gitea 任务排队（或你手动 `POST /v1/instances`）→ 本服务开实例 → 实例回连领取 registration token 并注册 ephemeral runner → 跑完一个 job 后本服务销毁实例。

## 快速开始

```bash
cp config.example.yaml config.yaml
cp .env.example .env
```

按环境填写 `config.yaml`，密钥可写在 `.env`。至少配置腾讯云或 RunPod 一家。

### 二进制

从 [Releases](https://github.com/rehtt/runner_manager/releases) 下载对应平台附件，或本地编译：

```bash
go build -o runner_manager ./cmd/server
./runner_manager -config config.yaml
```

附件名：`runner_manager_linux_amd64`、`runner_manager_linux_arm64`、`runner_manager_darwin_amd64`、`runner_manager_darwin_arm64`。

### Docker

```bash
mkdir -p data
docker compose up -d --build
```

`data/` 需对容器用户（uid 65532）可写，用于 SQLite。compose 已设 `stop_grace_period: 3m`，以便关停时等在飞创建结束。

```bash
docker pull ghcr.io/rehtt/runner_manager:latest
```

仓库或包为私有时，先 `docker login ghcr.io`。

## 配置要点

完整字段见 [`config.example.yaml`](config.example.yaml)。

- `manager.id` / `manager.public_url`：必填；`public_url` 须是实例能访问的 http/https 地址
- `store.path`：SQLite 文件；Docker 示例为 `/data/runner_manager.db`
- `limits.max_instances`：全局上限；还可按 provider / label 分项。超限时 webhook 排队，手动创建返回 429
- `lifecycle.max_attempts` / `retry_backoff`：创建失败指数退避，超限标 `abandoned`；手动创建失败不重试
- `defaults.provider`：`tencent` 或 `runpod`；请求和 `label_overrides` 可覆盖
- 腾讯云：`tencent.regions` 必须带 zone / vpc / subnet / 安全组
- RunPod：`image` 是 Docker 镜像，`region` 是数据中心（如 `US-TX-3`）；`compute` 为 `gpu` 或 `cpu`
- 密钥环境变量：`API_KEY`、`TENCENTCLOUD_SECRET_ID`、`TENCENTCLOUD_SECRET_KEY`、`GITEA_TOKEN`、`GITEA_WEBHOOK_SECRET`、`RUNPOD_API_KEY`

## HTTP

| 方法 | 路径 | 鉴权 | 说明 |
| --- | --- | --- | --- |
| GET | `/healthz` | 无 | 探活 |
| POST | `/v1/instances` | `X-API-Key` | 创建。body 可省略；满限额 `429` |
| GET | `/v1/jobs` | `X-API-Key` | 列出 job；`?state=` 过滤 |
| DELETE | `/v1/instances/{id}` | `X-API-Key` | 腾讯云需 `?region=`；未跟踪的实例需 `?provider=` |
| POST | `/v1/webhooks/gitea` | `X-Gitea-Signature` | `queued` → `202`；`completed` / `cancelled` 立即销毁 |
| POST | `/v1/bootstrap` | 一次性 token | 实例领取 Gitea registration token |

```json
{"provider":"runpod","image":"runpod/pytorch:2.8.0-py3.11-cuda12.8.1-devel-ubuntu22.04","region":"US-TX-3","charge_type":"spot"}
```

成功返回 `201`：`id`、`provider`、`region`、`charge_type`、`status`。

## Gitea webhook

指向 `https://<你的域名>/v1/webhooks/gitea`，事件勾选 `workflow_job`，secret 与 `gitea.webhook_secret` 相同。

job labels 与配置 labels 的裸 label 有交集才入队。`label_overrides` 可覆盖 `provider` / 镜像 / 地区 / 计费类型。

`manager.public_url` 与 Gitea URL 都必须是实例能访问的地址。

## 发版

推送 `v*` tag 会发布二进制到 GitHub Releases，镜像到 `ghcr.io/rehtt/runner_manager`。

## 许可

[MIT](LICENSE)
