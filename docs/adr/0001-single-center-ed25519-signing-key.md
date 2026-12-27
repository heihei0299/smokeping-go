# 中心只用单把 Ed25519 签名密钥，不支持双密钥重叠轮换

Status: Accepted

中心用 `agent_auth.signing_key_file` 指定的唯一一把 Ed25519 密钥签发 agent session 凭据与同步响应的 assignment 签名；更换该密钥是一次需要全体 agent 配合的运维操作，不存在新旧两把密钥同时被验证的重叠期。

## Context

- agent 与中心之间的信任材料中，后三种由中心这把密钥签发：
  - v2 请求签名：每个 agent 用自己的 Ed25519 密钥对请求签名（`X-Agent-Signature` 等头，规范串前缀 `smokeping-agent-v2`），带时间戳与 nonce 防重放（`internal/agentauth/agentauth.go:25`、`:30-39`、`:41`、`:173`、`NonceCache` `:214`）。
  - 短时 session：中心在登记/续签时签发 `X-Agent-Session`（`SessionTokenVersion = 1`，`internal/agentauth/session.go:15`、`:49`），服务端用同一 signer 的公钥校验（`internal/agentapi/agent_auth.go:216`）。
  - assignment 签名：同步响应携带 `assignments_signature`，对 `agent_id`、`config_version` 与 `assignments` 的规范化 JSON 签名，前缀 `smokeping-center-assignments-v1`（`internal/agentauth/assignments.go:14`、`:41`、`:54`；`internal/agentapi/agent.go:216-217`）。
- 同一把 `signer` 同时承担后两者：`internal/server/app.go:144` 从 `agent_auth.signing_key_file` 加载（不存在则生成 0600），经 `app.go:171` 注入 `agentapi.Deps.Signer`；`internal/agentapi/agentapi.go:48-50` 说明 `Signer` 签 session 凭据和 assignment 响应。
- 配置面只有一个中心签名密钥字段（`internal/config/types.go:154`），默认 `<server.data_dir>/agent-auth.key`（`internal/config/compile.go:463-464`）；`signing_key_file` 变更需要重启，热重载会拒绝（`internal/config/reload.go:28-36`、`docs/configuration.md:532`）。
- agent 通过 `server_public_key` 或首次登记响应保存到 `<state_dir>/server.key` 固定中心公钥（`internal/agent/auth.go:41-49`、`:276-291`）；固定后中心返回的公钥不一致会直接报错（`auth.go:282`），assignment 签名缺失或校验失败会被拒绝（`internal/agent/client.go:349-351`）。
- 现有文档已声明该约束：`docs/configuration.md:413`「当前不支持双密钥重叠轮换」；`docs/configuration.md:451` 说明静态 `public_key` 且未登记过的 agent 必须显式配置 `server_public_key`，否则只接受未签名 assignment 并警告一次。

## Decision

保持单一中心签名密钥，不引入双密钥重叠验证期。更换密钥时的流程固定为：

1. 更换 `agent_auth.signing_key_file` 指向的密钥（或删除原文件让中心重新生成），重启中心；
2. 已登记 agent 用旧钥签发的 session 不再通过校验，需重新续签/登记获取 new-key 签发的 session；
3. 固定了旧公钥的 agent 必须把 `server_public_key` 更新为新公钥，或删除 `<state_dir>/server.key` 后重新登记；
4. 处于切换窗口、尚未更新公钥的 agent 会被拒绝 assignment 签名校验或登记响应校验，直到完成上述更新。

## Consequences

- 正面：实现只有一条签名/验证路径，没有密钥列表、双签或多钥选择逻辑；密钥失效即整体失效，旧钥不会以「兼容验证器」的形式残留在代码和配置中。
- 负面：轮换必须协调中心与全部 agent，没有平滑过渡窗口；期间固定旧公钥的 agent 会持续被拒，只能逐个更新配置或重新登记。
- 负面：静态 `public_key`（非登记流程）的 agent 若未显式配置 `server_public_key`，不会被强制校验 assignment 签名（`docs/configuration.md:451`），轮换时这批 agent 的行为需单独确认。

## Considered Options

- **双密钥重叠验证期**：中心同时保留旧、新两把密钥，签名验证时两把都接受，再择机下线旧钥。可平滑滚动轮换，但需要多密钥配置、签名带上密钥标识、验证路径同时支持两把密钥，并在文档与 agent 侧新增过渡状态；当前规模与「保持既定约束」的取舍下暂不选。
- **每个 agent 一把中心签名密钥**：把中心签名密钥细化到 per-agent，轮换只影响单个 agent。需要随 agent 数量管理、分发、持久化多把密钥，且 agent 端已有的中心公钥固定机制足以定位单 agent（`server_public_key` / `server.key`）；暂不选。
