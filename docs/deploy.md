# 部署

三种方式任选其一：Docker Compose（推荐，一条命令，无需本机 Go）、不加 Compose 的纯 `docker run`、无 Docker 的 systemd 安装脚本。

## 方式一：Docker Compose（推荐）

要求：Docker 24+ 与 `docker compose` 插件。

前端构建产物已提交在 `internal/web/static/dist/`，Docker 镜像构建只需要 Go 1.27.5，不需要 Node。修改前端源码后先在 `web/` 执行 `npm ci && npm run build` 并提交构建产物，再重建镜像。

```bash
make up          # 等价于 docker compose up -d --build
make health      # curl http://127.0.0.1:8080/healthz
make logs        # 查看日志
make down        # 停止并移除容器（保留数据卷）
```

不用 `make` 时可用一键脚本（构建、启动、等待 `/healthz` 并打印地址）或直接调用 Compose：

```bash
./deploy/docker-up.sh                  # 默认 127.0.0.1:8080
SMOKEPING_PORT=9090 ./deploy/docker-up.sh
docker compose up -d --build           # 与脚本第一步等价
```

启动后打开 `http://127.0.0.1:8080/`。

### 默认行为

| 项目 | 默认值 | 修改方式 |
|---|---|---|
| 宿主监听 | `127.0.0.1:8080` | `SMOKEPING_PORT=9090 make up`，或改 `docker-compose.yml` 的 `ports` |
| 容器内监听 | `0.0.0.0:8080` | 一般不用改：改宿主端口用 `SMOKEPING_PORT`。确需改容器内端口时，同步改 `deploy/config.yaml` 的 `server.listen`、`docker-compose.yml` 的 `ports` 右侧目标端口与 `healthcheck` URL 三处 |
| 配置文件 | `deploy/config.yaml` 挂载到 `/etc/smokeping/config.yaml`（只读） | 直接编辑宿主机文件后 `docker compose restart`；改探测项可 `SIGHUP` 热重载 |
| 数据目录 | 命名卷 `<compose 项目名>_smokeping-data`（默认项目名为目录名）挂到 `/var/lib/smokeping` | 改 `volumes` 与 `server.data_dir` |
| 运行用户 | 镜像内 `smokeping`（uid 10001），非 root | — |
| 多实例 | 无固定 `container_name` | 不同目录或 `COMPOSE_PROJECT_NAME=xxx` 加不同 `SMOKEPING_PORT` 即可并行多套栈 |

配置文件对容器内 uid 10001 必须可读；仓库中的 `deploy/config.yaml` 为 `0644`。若自行收紧权限，请保证该用户可读，或改为在镜像内使用默认配置。

### 密钥与敏感配置（`${ENV}` / `@file:`）
配置里的 `${NAME}` 从**容器进程环境**读取，`@file:/path` 读**容器内文件**；Compose 不会自动把宿主机环境变量或宿主文件带进容器。需要用密钥时可在 `docker-compose.yml` 追加（或在 override 文件里）：

```yaml
services:
  smokeping:
    env_file:
      - ./deploy/smokeping.env        # 例如 SMOKEPING_WEBHOOK_SECRET=...
    volumes:
      - ./deploy/secrets/webhook-secret:/run/secrets/webhook-secret:ro
```

对应配置写 `secret: "${SMOKEPING_WEBHOOK_SECRET}"` 或 `secret: "@file:/run/secrets/webhook-secret"`。`@file:` 相对路径按进程工作目录解析（容器内为 `/`），请始终使用绝对路径。变量缺失时 `smokeping check` 会直接报错（`environment variable ... is not set`），不会带病启动；`deploy/smokeping.env` 与 `deploy/secrets/` 应加入 `.gitignore` 且权限收紧。

### ICMP 权限
容器以非 root 运行，依赖无特权 ICMP 数据报 socket。`docker-compose.yml` 已设置：

```yaml
sysctls:
  net.ipv4.ping_group_range: "0 2147483647"
```

Compose 不再添加 `NET_RAW`：容器以非 root 运行，Docker 不会把 capability 交给非 root 进程，加了也不生效。若宿主机内核/运行时不接受该 sysctl，可删除 `sysctls`，改为临时以 root 运行并加 capability（`user: "0:0"` + `cap_add: [NET_RAW]`）。程序在无法打开 ICMP socket 时不会伪造丢包，而是记录基础设施故障。

### 对外访问
默认只发布在宿主机回环地址。需要跨主机访问时，在带认证和 TLS 的反向代理后暴露，并覆盖或追加 `X-Forwarded-For`（最右项为真实客户端）、设置 `X-Forwarded-Proto: https`；详见 README 的「Web、API 与指标」。

### 升级、备份与回滚
- 升级：修改代码后 `make up` 重新构建镜像；数据卷保留，容器重建后数据仍在（`docker compose restart` 已验证）。
- 备份数据卷（卷名随项目名变化，先查出实际卷名）：
  ```bash
  VOLUME=$(docker volume ls -q --filter name=smokeping-data | head -n 1)
  docker run --rm -v "$VOLUME":/data -v "$PWD":/backup alpine tar czf /backup/smokeping-data.tgz -C /data .
  ```
- 回滚：恢复旧镜像并指向同一数据卷；`make down` 不会删除数据卷，`docker compose down -v` 会删除。

## 方式二：纯 `docker run`（不用 Compose）

镜像自带默认配置（与 `deploy/config.yaml` 相同）和健康检查，单容器即可运行：

```bash
docker build -t smokeping:dev .
docker run -d --name smokeping --restart unless-stopped \
  -p 127.0.0.1:8080:8080 \
  --sysctl net.ipv4.ping_group_range="0 2147483647" \
  -v smokeping-data:/var/lib/smokeping \
  -v "$PWD/deploy/config.yaml:/etc/smokeping/config.yaml:ro" \
  smokeping:dev
```

- 删除 `deploy/config.yaml` 的挂载即使用镜像内 `/etc/smokeping/config.yaml`（内容相同，仅绑定 `0.0.0.0:8080`）。
- 需要注入 `${ENV}` / `@file:` 密钥时追加 `--env-file deploy/smokeping.env` 或 `-v ./deploy/secrets:/run/secrets:ro`，用法同方式一。
- 状态：`docker ps --filter name=smokeping`；停止并删除容器：`docker rm -f smokeping`；数据保留在卷 `smokeping-data` 中。
- `--sysctl` 在宿主机运行时不接受时，按「ICMP 权限」一节的说明改用 root 运行并加 `--cap-add NET_RAW`。

## 方式三：无 Docker（systemd 裸机）

```bash
make build       # 在构建机生成 bin/smokeping（也可由脚本自动构建）
sudo ./deploy/install.sh   # 或 sudo make install
```

脚本要求 root 且 systemd 正在作为 init 运行（检查 `/run/systemd/system`），幂等执行：

1. `bin/smokeping` 不存在或源码更新时用本机 Go 工具链重新构建（`CGO_ENABLED=0`）；
2. 创建系统用户 `smokeping`（已存在则跳过）；
3. 安装 `/etc/smokeping/config.yaml`（已存在则不覆盖；模板为 `deploy/config.systemd.yaml`，监听 `127.0.0.1:8080`，数据目录 `/var/lib/smokeping`）；
4. 安装 `/usr/local/bin/smokeping` 与 `/etc/systemd/system/smokeping.service`（复用 `packaging/smokeping.service`，带 `AmbientCapabilities=CAP_NET_RAW`）；
5. 运行 `smokeping check --config /etc/smokeping/config.yaml`，然后 `systemctl enable smokeping.service` 与 `systemctl restart smokeping.service`（升级后重跑会加载新二进制），最后最多重试 10 秒请求 `http://127.0.0.1:<listen 端口>/healthz`。端口从 `/etc/smokeping/config.yaml` 的 `server.listen` 解析，也可用 `SMOKEPING_PORT` 覆盖。

常用命令：`systemctl status smokeping.service`、`journalctl -u smokeping.service -f`、`systemctl reload smokeping.service`（`SIGHUP` 热重载）。

Agent 节点的 systemd 单元见 `packaging/smokeping-agent.service` 与 README 的 agent 章节。

## 验证清单

```bash
docker compose ps                        # STATUS 为 healthy
curl -fsS http://127.0.0.1:8080/healthz  # ok
curl -fsS http://127.0.0.1:8080/readyz   # ready
curl -fsS http://127.0.0.1:8080/api/v1/status | head -c 200
curl -fsS http://127.0.0.1:8080/ | grep -c mini-graph
```
