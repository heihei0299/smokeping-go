# 部署

两种方式任选其一：Docker Compose（推荐，一条命令）或无 Docker 的 systemd 安装脚本。

## 方式一：Docker Compose（推荐）

要求：Docker 24+ 与 `docker compose` 插件。

```bash
make up          # 等价于 docker compose up -d --build
make health      # curl http://127.0.0.1:8080/healthz
make logs        # 查看日志
make down        # 停止并移除容器（保留数据卷）
```

启动后打开 `http://127.0.0.1:8080/`。

### 默认行为

| 项目 | 默认值 | 修改方式 |
|---|---|---|
| 宿主监听 | `127.0.0.1:8080` | `SMOKEPING_PORT=9090 make up`，或改 `docker-compose.yml` 的 `ports` |
| 容器内监听 | `0.0.0.0:8080` | `deploy/config.yaml` 的 `server.listen` |
| 配置文件 | `deploy/config.yaml` 挂载到 `/etc/smokeping/config.yaml`（只读） | 直接编辑宿主机文件后 `docker compose restart`；改探测项可 `SIGHUP` 热重载 |
| 数据目录 | 命名卷 `smokeping-go_smokeping-data` 挂到 `/var/lib/smokeping` | 改 `volumes` 与 `server.data_dir` |
| 运行用户 | 镜像内 `smokeping`（uid 10001），非 root | — |

配置文件对容器内 uid 10001 必须可读；仓库中的 `deploy/config.yaml` 为 `0644`。若自行收紧权限，请保证该用户可读，或改为在镜像内使用默认配置。

### ICMP 权限
容器以非 root 运行，依赖无特权 ICMP 数据报 socket。`docker-compose.yml` 已设置：

```yaml
sysctls:
  net.ipv4.ping_group_range: "0 2147483647"
```

`cap_add: [NET_RAW]` 仅作为兜底（非 root 用户通常用不到 raw socket）。如果宿主机内核/运行时不接受该 sysctl，可删除 `sysctls` 并临时以 root 运行容器（`user: "0:0"`）。程序在无法打开 ICMP socket 时不会伪造丢包，而是记录基础设施故障。

### 对外访问
默认只发布在宿主机回环地址。需要跨主机访问时，在带认证和 TLS 的反向代理后暴露，并覆盖或追加 `X-Forwarded-For`（最右项为真实客户端）、设置 `X-Forwarded-Proto: https`；详见 README 的「Web、API 与指标」。

### 升级、备份与回滚
- 升级：修改代码后 `make up` 重新构建镜像；数据卷保留，容器重建后数据仍在（`docker compose restart` 已验证）。
- 备份数据卷：`docker run --rm -v smokeping-go_smokeping-data:/data -v "$PWD":/backup alpine tar czf /backup/smokeping-data.tgz -C /data .`
- 回滚：恢复旧镜像并指向同一数据卷；`make down` 不会删除数据卷，`docker compose down -v` 会删除。

## 方式二：无 Docker（systemd 裸机）

```bash
make build       # 在构建机生成 bin/smokeping（也可由脚本自动构建）
sudo ./deploy/install.sh   # 或 sudo make install
```

脚本要求 root 与 systemd，幂等执行：

1. `bin/smokeping` 不存在或源码更新时用本机 Go 工具链重新构建（`CGO_ENABLED=0`）；
2. 创建系统用户 `smokeping`（已存在则跳过）；
3. 安装 `/etc/smokeping/config.yaml`（已存在则不覆盖；模板为 `deploy/config.systemd.yaml`，监听 `127.0.0.1:8080`，数据目录 `/var/lib/smokeping`）；
4. 安装 `/usr/local/bin/smokeping` 与 `/etc/systemd/system/smokeping.service`（复用 `packaging/smokeping.service`，带 `AmbientCapabilities=CAP_NET_RAW`）；
5. 运行 `smokeping check --config /etc/smokeping/config.yaml`，然后 `systemctl enable --now smokeping.service`，并请求 `http://127.0.0.1:8080/healthz`。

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
