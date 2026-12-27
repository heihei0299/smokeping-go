# 部署

SmokePing Go 提供三种部署方式：Docker Compose（推荐，一条命令且不需要本机 Go）、纯 `docker run`、以及无 Docker 的 systemd 裸机安装。

前端构建产物已提交在 `internal/web/static/dist/`，镜像和二进制构建都不需要 Node。只有修改前端源码时才需要先在 `web/` 执行 `npm ci && npm run build`，再提交构建产物并重新构建镜像或二进制。

## 方式一：Docker Compose（推荐）

要求：Docker 24+ 和 `docker compose` 插件。

```bash
make up          # 等价于 docker compose up -d --build
make health      # curl http://127.0.0.1:8080/healthz
make logs        # 查看日志
make down        # 停止并移除容器，保留数据卷
```

`make up` 默认使用 `VERSION=dev` 作为镜像标签和二进制版本，可以指定版本：

```bash
VERSION=v0.2.0 make up
```

不用 `make` 时可以运行一键脚本或直接调用 Compose：

```bash
./deploy/docker-up.sh                  # 构建、启动、等待 /healthz 并打印地址
SMOKEPING_PORT=9090 ./deploy/docker-up.sh
VERSION=v0.2.0 docker compose up -d --build
```

启动后打开 `http://127.0.0.1:8080/`。

### 默认行为

| 项目 | 默认值 | 修改方式 |
|---|---|---|
| 宿主机监听 | `127.0.0.1:8080` | 设置 `SMOKEPING_PORT`，或修改 `docker-compose.yml` 的 `ports` |
| 容器内监听 | `0.0.0.0:8080` | 容器配置为监听所有接口，便于端口映射。一般只改宿主机端口；确需改容器内端口时，同步修改 `deploy/config.yaml` 的 `server.listen`、`docker-compose.yml` 的 `ports` 目标端口和 `healthcheck` URL |
| 配置文件 | 宿主机 `deploy/config.yaml` 只读挂载到 `/etc/smokeping/config.yaml` | 修改宿主机文件后重启容器；只改支持热重载的字段时可使用 `SIGHUP`（见下文） |
| 数据目录 | 命名卷 `<compose 项目名>_smokeping-data` 挂载到 `/var/lib/smokeping` | 修改 `docker-compose.yml` 的 `volumes` 与 `server.data_dir` |
| 运行用户 | 镜像内用户 `smokeping`（uid 10001），非 root | — |
| 实例名 | 未设置固定 `container_name` | 在不同目录运行，或用 `COMPOSE_PROJECT_NAME` 加不同 `SMOKEPING_PORT` 并行多套栈 |

`deploy/config.yaml` 需要能被容器内 uid 10001 读取；仓库中的文件权限为 `0644`。如果自行收紧权限，要保证 `smokeping` 用户仍能读取，否则容器启动时会报配置读取错误。

修改宿主机配置后，最稳妥的方式是：

```bash
docker compose restart smokeping
```

支持热重载的字段可以在确认容器内配置文件内容已更新后发送 `SIGHUP`：

```bash
docker kill -s HUP "$(docker compose ps -q smokeping)"
```

注意：如果编辑器通过“写入临时文件再重命名”替换了宿主机上的单文件挂载，容器内可能仍能看到旧 inode 对应的旧内容；这种情况下使用 `docker compose restart smokeping`。修改 `server.listen`、`server.data_dir`、`server.workers`、TLS 或 `storage` 必须重启。

### 密钥与敏感配置（`${ENV}` / `@file:`）

配置里的 `${NAME}` 从**容器进程环境**读取，`@file:/path` 读**容器内文件**。Compose 用于 YAML 替换的 `.env` 文件不会自动注入容器环境；需要使用密钥时，在 `docker-compose.yml` 中添加 `env_file` 和挂载：

```yaml
services:
  smokeping:
    env_file:
      - ./deploy/smokeping.env        # 例如 SMOKEPING_WEBHOOK_SECRET=...
    volumes:
      - ./deploy/secrets/webhook-secret:/run/secrets/webhook-secret:ro
```

对应配置可以写：

```yaml
secret: "${SMOKEPING_WEBHOOK_SECRET}"
# 或
secret: "@file:/run/secrets/webhook-secret"
```

`@file:` 的相对路径按进程工作目录解析（容器内为 `/`），容器中应始终使用绝对路径。文件必须是普通文件、大小不超过 64 KiB、去除首尾空白后非空，并且对 uid 10001 可读。`deploy/smokeping.env` 和 `deploy/secrets/` 不应提交到版本库；它们的权限应按宿主机的密钥管理要求收紧。

如果使用 systemd 裸机部署，服务进程不会自动继承登录 shell 的环境变量。配置使用 `${NAME}` 时，要通过 systemd 的 `EnvironmentFile=` / `Environment=` 或 `systemctl edit` 为对应服务（`smokeping.service` 或 `smokeping-agent.service`）提供变量，或者改用 `@file:` 并确保 `smokeping` 用户可读取文件。

### ICMP 权限

容器以非 root 用户运行。`docker-compose.yml` 通过内核的 unprivileged ping socket 参数允许普通进程打开 ICMP 数据报 socket：

```yaml
sysctls:
  net.ipv4.ping_group_range: "0 2147483647"
```

Compose 不添加 `NET_RAW` capability：非 root 进程无法使用 Docker 分配的 raw socket capability，而且本程序会优先使用无特权 ICMP 数据报 socket。如果宿主机内核或容器运行时不接受该 sysctl，可以删除 `sysctls`，改为以 root 运行并添加 capability：

```yaml
services:
  smokeping:
    user: "0:0"
    cap_add:
      - NET_RAW
```

程序无法打开 ICMP/TCP/UDP socket 时会记录执行 agent 的基础设施故障，不会伪造目标丢包。`udping` 的 `mode: closed` 目前只支持 Linux，容器镜像本身基于 Linux。

### 对外访问

默认只把端口发布在宿主机回环地址。需要跨主机访问时，应放在带认证与 TLS 的反向代理后，并只让代理访问应用端口。

反向代理需要：

- 覆盖或追加 `X-Forwarded-For`，使最右项为真实客户端地址；
- 终止 TLS 时设置 `X-Forwarded-Proto: https`；
- 不要依赖 `X-Real-IP`，服务端不使用该头。

服务端只在请求直接来自回环地址时信任这些转发头，并合并同名 header 后取最右值。因此代理应通过回环地址访问应用，例如宿主机反向代理转发到 `127.0.0.1:8080`，或与容器共享网络命名空间；通过独立桥接容器访问时，应用看到的是代理容器 IP，不属于回环，转发头不会按上述规则被信任。此时限流和 HSTS 判断都会以代理地址为准，代理必须自行处理客户端地址和 TLS。

也可以配置 `server.tls_cert` / `server.tls_key` 让 `smokeping` 直接提供 TLS，但界面没有内置认证，远程暴露仍需要认证代理。告警里的详情链接可由 `server.base_url` 指定对外地址。

### 升级、备份与回滚

升级代码后重新构建并启动：

```bash
git pull
VERSION=v0.2.0 make up
```

镜像重建后数据卷保留，容器重建不会删除数据。

备份当前数据卷：

```bash
mkdir -p backup
CID=$(docker compose ps -q smokeping)
VOLUME=$(docker inspect -f '{{range .Mounts}}{{if eq .Destination "/var/lib/smokeping"}}{{.Name}}{{end}}{{end}}' "$CID")
docker run --rm -v "$VOLUME":/data -v "$PWD/backup":/backup alpine \
  tar czf /backup/smokeping-data.tgz -C /data .
```

如果修改过 `server.data_dir`，请把上面的容器内挂载路径替换为实际的数据目录。恢复时先停止服务，再覆盖卷中数据（`/backup/smokeping-data.tgz` 要存在，且当前数据已经另存）：

```bash
docker compose stop smokeping
docker run --rm -v "$VOLUME":/data -v "$PWD/backup":/backup alpine \
  sh -c 'rm -rf /data/* && tar xzf /backup/smokeping-data.tgz -C /data'
docker compose up -d smokeping
```

升级前先备份。需要回滚到旧版本时，恢复升级前的数据备份，再启动旧镜像；只切换旧镜像而不恢复不保证兼容已经执行过迁移的数据库 schema。`docker compose down` 不会删除数据卷；`docker compose down -v` 会删除命名卷及其数据。

## 方式二：纯 `docker run`

镜像内自带默认配置和健康检查，可以不挂载配置文件直接运行。默认配置位于 `/etc/smokeping/config.yaml`，内容与 `deploy/config.yaml` 相同，监听 `0.0.0.0:8080`。

使用已发布的 GHCR 镜像：

```bash
docker pull ghcr.io/heihei0299/smokeping-go:v0.2.0
docker run -d --name smokeping-go --restart unless-stopped \
  -p 127.0.0.1:8080:8080 \
  --sysctl net.ipv4.ping_group_range="0 2147483647" \
  -v smokeping-data:/var/lib/smokeping \
  ghcr.io/heihei0299/smokeping-go:v0.2.0
```

或在本地构建镜像：

```bash
docker build --build-arg VERSION=v0.2.0 -t smokeping-go:local .
docker run -d --name smokeping-go --restart unless-stopped \
  -p 127.0.0.1:8080:8080 \
  --sysctl net.ipv4.ping_group_range="0 2147483647" \
  -v smokeping-data:/var/lib/smokeping \
  -v "$PWD/deploy/config.yaml:/etc/smokeping/config.yaml:ro" \
  smokeping-go:local
```

- 删除 `deploy/config.yaml` 的挂载即使用镜像内配置；挂载自定义配置时，文件必须对 uid 10001 可读。
- 需要注入 `${ENV}` / `@file:` 密钥时追加 `--env-file deploy/smokeping.env`，并将密钥目录挂载到容器内（如 `-v "$PWD/deploy/secrets:/run/secrets:ro"`）；用法同方式一。
- 查看容器：`docker ps --filter name=smokeping-go`；查看日志：`docker logs -f smokeping-go`；停止并删除：`docker rm -f smokeping-go`。显式命名卷 `smokeping-data` 在删除容器后仍然存在；删除卷会同时删除数据。
- `--sysctl` 不被宿主机接受时，按“ICMP 权限”一节的说明改为 root 加 `NET_RAW`。切换运行用户后，要确认数据卷中的文件对新的运行用户可以读写。

## 方式三：无 Docker（systemd 裸机）

需要 root、systemd 作为 init 运行，以及源码目录。`deploy/install.sh` 在需要时会用本机 Go 构建二进制；也可以先构建再安装：

```bash
VERSION=v0.2.0 make build
sudo ./deploy/install.sh
```

也可以：

```bash
sudo make install
```

`install.sh` 要求以 root 运行、`systemctl` 可用且 `/run/systemd/system` 存在，并会幂等执行以下步骤：

1. 如果 `bin/smokeping` 不存在，或 `cmd/`、`internal/` 中的 Go 源码比它新，则用本机 Go 以 `CGO_ENABLED=0` 重新构建；使用 `VERSION=v0.2.0 make build` 预先构建时保留你指定的版本。
2. 创建系统用户 `smokeping`（已存在则跳过）。
3. 创建 `/var/lib/smokeping`（`0750`，所有者为 `smokeping`）；如果 `/etc/smokeping/config.yaml` 不存在，则从 `deploy/config.systemd.yaml` 安装；已存在的配置不会被覆盖。
4. 安装 `/usr/local/bin/smokeping` 和 `/etc/systemd/system/smokeping.service`（源文件为 `packaging/smokeping.service`）。
5. 运行 `smokeping check --config /etc/smokeping/config.yaml`，执行 `systemctl daemon-reload`、`systemctl enable smokeping.service` 和 `systemctl restart smokeping.service`。
6. 最多重试 10 秒请求 `http://127.0.0.1:<端口>/healthz`。端口从配置的 `server.listen` 解析，也可以用 `SMOKEPING_PORT` 覆盖。

安装脚本只通过 `.go` 文件判断是否需要重新构建。修改了 `internal/web/static/dist/` 等嵌入资源但 Go 源文件未变化时，请先手动执行 `VERSION=v0.2.0 make build`，再运行 `sudo ./deploy/install.sh`。

`packaging/smokeping.service` 以 `smokeping` 用户运行，工作目录为 `/var/lib/smokeping`，配置路径为 `/etc/smokeping/config.yaml`，并设置 `AmbientCapabilities=CAP_NET_RAW` 以便在无特权 ping socket 不可用时回退到 raw ICMP。`deploy/config.systemd.yaml` 默认监听 `127.0.0.1:8080`，数据目录为 `/var/lib/smokeping`。修改配置里的监听地址、数据目录或 TLS 后需要重启服务。

常用运维命令：

```bash
systemctl status smokeping.service
journalctl -u smokeping.service -f
sudo systemctl reload smokeping.service        # 发送 SIGHUP，热重载支持的配置字段
sudo systemctl restart smokeping.service       # 修改需要重启的字段后使用
```

升级时重新运行安装脚本会更新二进制和 systemd 单元、保留现有配置并重启服务：

```bash
git pull
VERSION=v0.2.0 make build
sudo ./deploy/install.sh
```

`deploy/install.sh` 只安装中心服务，不安装 agent。Agent 的参考 systemd 单元位于 `packaging/smokeping-agent.service`：

- 将 `examples/agent.yaml` 复制为 `/etc/smokeping/agent.yaml`，填写中心 `server_url`、与中心一致的 `agent.id` 和 token；
- `state_dir` 使用 `/var/lib/smokeping-agent`，与单元的 `WorkingDirectory` 和 `StateDirectory` 一致；
- 安装/启用与 `smokeping-agent.service` 对应的单元，并确保 `smokeping` 用户能读取 agent 配置和状态目录；
- 单元同样设置 `AmbientCapabilities=CAP_NET_RAW`。

准备并安装 agent 单元的命令示例：

```bash
sudo install -m 0640 -o smokeping -g smokeping examples/agent.yaml /etc/smokeping/agent.yaml
# 先编辑 /etc/smokeping/agent.yaml，填入实际的 server_url、agent id 和 token
sudo install -m 0644 packaging/smokeping-agent.service /etc/systemd/system/smokeping-agent.service
sudo systemctl daemon-reload
sudo systemctl enable --now smokeping-agent.service
```

修改已启用服务的 agent 配置后，执行 `sudo systemctl restart smokeping-agent.service`。

agent 没有 SIGHUP 重载逻辑，修改 agent 配置后需要重启 agent 进程。

## 验证清单

```bash
docker compose ps                                # 或 systemctl status smokeping.service
curl -fsS http://127.0.0.1:8080/healthz           # ok
curl -fsS http://127.0.0.1:8080/readyz            # ready
curl -fsS http://127.0.0.1:8080/api/v1/status     # JSON 状态
curl -fsS http://127.0.0.1:8080/metrics | head    # Prometheus 文本指标
curl -fsS http://127.0.0.1:8080/ | grep 'data-page="overview"'
```

`/healthz` 只表示进程存活；`/readyz` 会检查配置可用且 SQLite 可访问。页面壳中的 `data-page="overview"` 表示 HTML shell 正常返回，图表数据由页面脚本随后请求 `/api/v1/targets` 和 `/api/v1/graph` 获取。
