# runner_manager

按需在腾讯云开启或销毁按量 / 竞价 CVM，并注册 [Gitea](https://gitea.com) ephemeral runner：接完一个 job 后，由本服务销毁实例。

当前只对接腾讯云。其它云可通过 Provider 接口后续扩展。

## 能力

- HTTP 管理接口，用 `X-API-Key` 鉴权
- 监听 Gitea `workflow_job` webhook，`queued` 且 label 匹配时自动开实例
- 创建时指定镜像、地区、计费类型（`postpaid` / `spot`）；规格与 VPC 走配置
- UserData 双模式：`prebaked`（镜像已预装 Docker + runner，只注册）或 `cloud_init`（开机现场安装）
- 竞价创建前询价，再按行情出价
- job 结束后自动销毁；也可 HTTP 强制销毁

## 工作流

Gitea 任务排队（或你手动 `POST /v1/instances`）→ 本服务开一台 CVM → 虚机注册 ephemeral runner 并跑一个 job → 本服务销毁实例。

## 快速开始

复制配置和密钥模板：

```bash
cp config.example.yaml config.yaml
cp .env.example .env
```

按环境填写 `config.yaml`（镜像、地域、VPC / 可用区 / 安全组、Gitea 地址等），密钥可写在 `.env`。

### 二进制

从 [Releases](https://github.com/rehtt/runner_manager/releases) 下载对应平台附件，或本地编译：

```bash
go build -o runner_manager ./cmd/server
./runner_manager -config config.yaml
```

附件名：`runner_manager_linux_amd64`、`runner_manager_linux_arm64`、`runner_manager_darwin_amd64`、`runner_manager_darwin_arm64`。

### Docker

```bash
docker compose up -d --build
```

已发版镜像（linux/amd64 + linux/arm64）：

```bash
docker pull ghcr.io/rehtt/runner_manager:latest
```

仓库或包为私有时，先 `docker login ghcr.io`。

## 配置要点

完整字段见 [`config.example.yaml`](config.example.yaml)。

- `tencent.regions` 按地区填写 zone、vpc、subnet、security group；请求里的 `region` 必须能对上，否则 `400`
- `runner.mode`：`prebaked`（默认）或 `cloud_init`
- `gitea.scope`：`instance` / `org` / `repo`（org、repo 时还要填对应名称）
- 密钥可用环境变量覆盖：`API_KEY`、`TENCENTCLOUD_SECRET_ID`、`TENCENTCLOUD_SECRET_KEY`、`GITEA_TOKEN`、`GITEA_WEBHOOK_SECRET`（与 [`.env.example`](.env.example) 一致）

`prebaked` 要求镜像里已有 Docker 和 `act_runner` 或 `gitea-runner`。

## HTTP

| 方法 | 路径 | 鉴权 | 说明 |
| --- | --- | --- | --- |
| GET | `/healthz` | 无 | 探活 |
| POST | `/v1/instances` | `X-API-Key` | 创建。body 可省略，省略用配置默认值 |
| DELETE | `/v1/instances/{id}?region=` | `X-API-Key` | 强制销毁，`region` 必填 |
| POST | `/v1/webhooks/gitea` | `X-Gitea-Signature` | 仅处理 `workflow_job` + `queued` |

创建 body 示例：

```json
{"image":"img-xxx","region":"ap-guangzhou","charge_type":"spot"}
```

成功返回 `201`：`id`、`provider`、`region`、`charge_type`、`status`。

## Gitea webhook

在 Gitea 配置 webhook，指向本服务公网地址 `https://<你的域名>/v1/webhooks/gitea`，事件勾选 `workflow_job`，secret 与配置里的 `gitea.webhook_secret` 相同。

job 的 labels 与配置 `gitea.labels` 的裸 label（第一个 `:` 之前，如 `ubuntu-latest:docker://...` → `ubuntu-latest`）有交集才会开实例。可用 `label_overrides` 按裸 label 覆盖镜像 / 地区 / 计费类型。

Gitea 地址必须是虚机也能访问的 URL，不能是本服务自己的 `localhost`。

## 发版

推送 `v*` tag（如 `v0.1.0`）会构建二进制到 GitHub Releases，并推送多架构镜像到 `ghcr.io/rehtt/runner_manager`。

## 许可

[MIT](LICENSE)