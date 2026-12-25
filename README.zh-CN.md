# AgentGate

[English](README.md) | 中文

> 中文版方便中文读者阅读，内容以英文版为准。

AgentGate 是一道架在 AI Agent 和所有花钱动作之间的闸门。模型调用、工具调用、付款，每一笔都要先授权、计量、限额，并留下记录。

能花钱的 Agent 也可能被工具返回的一段文字劫持，所以只给它一把带预算的 API 密钥是不够的。AgentGate 自己保管密钥，给每个 Agent 一个有权限范围的身份，每笔花费发生之前都先过账本和策略。

整个设计靠两条规则撑起来：

- **先冻结，再花钱。** 先按最坏情况冻结一笔钱，事后按真实花费结算，多余的退回。
- **先判定，再签名。** 策略拒绝的付款，根本碰不到钱包私钥。

## 整体架构

<p align="center">
<a href="docs/zh/sdk.md"><img src="docs/zh/images/arch-agent.png" width="48%" alt="Agent"></a><a href="docs/zh/policy.md"><img src="docs/zh/images/arch-operator.png" width="24%" alt="运营方"></a><br>
<img src="docs/zh/images/arch-down.png" width="72%" alt=""><br>
<a href="docs/zh/gateway.md"><img src="docs/zh/images/arch-gateway.png" width="48%" alt="网关"></a><a href="docs/zh/ledger.md"><img src="docs/zh/images/arch-postgres.png" width="24%" alt="Postgres"></a><br>
<img src="docs/zh/images/arch-split.png" width="72%" alt=""><br>
<a href="docs/zh/policy.md"><img src="docs/zh/images/arch-policy.png" width="24%" alt="策略"></a><a href="docs/zh/ledger.md"><img src="docs/zh/images/arch-ledger.png" width="24%" alt="账本"></a><a href="docs/zh/runs.md"><img src="docs/zh/images/arch-runs.png" width="24%" alt="Run"></a><br>
<img src="docs/zh/images/arch-merge.png" width="72%" alt=""><br>
<a href="docs/zh/gateway.md"><img src="docs/zh/images/arch-models.png" width="24%" alt="模型"></a><a href="docs/zh/tools.md"><img src="docs/zh/images/arch-tools.png" width="24%" alt="工具"></a><a href="docs/zh/payments.md"><img src="docs/zh/images/arch-payments.png" width="24%" alt="支付"></a><br>
<img src="docs/zh/images/arch-out.png" width="72%" alt=""><br>
<a href="docs/zh/gateway.md"><img src="docs/zh/images/arch-providers.png" width="24%" alt="模型供应商"></a><a href="docs/zh/tools.md"><img src="docs/zh/images/arch-mcp.png" width="24%" alt="MCP 工具"></a><a href="docs/zh/payments.md"><img src="docs/zh/images/arch-chain.png" width="24%" alt="区块链"></a>
</p>

点击方框可以打开对应的文档。

## 它怎么工作

<p align="center"><img src="docs/zh/images/request-flow.png" width="68%" alt="每个请求都要经过认证、策略、冻结、执行、结算和记录。无论被拒绝、中途失败还是进程崩溃，这笔钱最后都会结算或退回。"></p>

整个系统就是一个 Go 进程加一个 Postgres 数据库。运维人员用命令行或本地控制台直接写数据库，所以网关没有任何网络接口能让 Agent 批准自己的请求。

每个部分都有一篇短文，一两分钟就能读完：

| 部分 | 做什么 |
|---|---|
| [网关](docs/zh/gateway.md) | 站在 Agent 和模型供应商中间 |
| [账本](docs/zh/ledger.md) | 先冻结，再按真实花费收钱 |
| [策略](docs/zh/policy.md) | 规定每个 Agent 能做什么、能花多少 |
| [工具](docs/zh/tools.md) | 管工具权限，并筛查工具返回的内容 |
| [支付](docs/zh/payments.md) | 用 USDC 给工具付款，信区块链，不信工具 |
| [Run](docs/zh/runs.md) | 把一项工作的所有步骤串起来，方便查看或一起停止 |
| [控制台](docs/zh/console.md) | 本地网页：看 Agent、改限额、跑任务 |
| [Console API](docs/zh/console-api.md) | 产品控制台的只读接口：OIDC 登录、角色、只看本租户数据 |
| [Python SDK](docs/zh/sdk.md) | 给脚本和 Agent 用的轻量客户端 |
| [测试](docs/zh/testing.md) | 怎么做到不花钱也能测试 |

## 试一试

需要 Go 和一个运行中的 Postgres。这个演示用的是模拟模型供应商和临时数据库，不需要密钥，也不需要联网。

```bash
demo/phase1.sh
```

如果想在自己机器上一直开着网关和 console，按 `.env.example` 填好 `.env`，然后用一个脚本启动、停止或重启：

```bash
scripts/agentgate-local up
```

## 现状

| 已验证 | 怎么验证的 |
|---|---|
| 账本、网关、策略、工具网关、支付 | CI 测试，不需要任何密钥 |
| 本地链上的支付 | 本地 anvil 节点加 mock USDC，在 CI 中运行 |
| Base Sepolia 上的支付 | 目前已有 99 笔测试网结算，第一笔见下 |
| 由 QuorumVault 签名的 Base Sepolia 支付 | 已在公开测试网上结算：[交易 1](https://sepolia.basescan.org/tx/0x5f444709722c569902ad135fdb17e122a8b8584f60d88ca97b4e099dca5340ce)、[交易 2](https://sepolia.basescan.org/tx/0x98595c4ca67db1daf0b32ad90770d49b7f2e62f4638ef3ae225fc4b0a556b65b) |
| Base 主网上的支付 | 还没有。代码支持小额、有上限的主网试点，[默认关闭](docs/zh/payments.md#base-主网不打开开关就不能用) |
| OpenRouter | 线上测试刚开始，后续继续测 |
| 真实流量 | 作者自己的 Claude Code 和两个研究 Agent，自 2026-11-07 起；自 2026-11-08 起经由部署在 GCP 虚拟机上的网关 |

**真实流量试用已经开始。** 2026 年 11 月 7–8 日：模型调用 221 次；付费工具调用 101 次，其中 99 次在 Base Sepolia 上付了款，2 次在付款前被拒绝；总花费 $1.38（模型 $0.39，工具 $0.99）；被拒绝的请求 13 次，被内容检查拦下的工具输出 8 次；共 6 个 Agent。这些数字和控制台显示的一致。到目前为止只在测试网上付过款，并且只支持单个网关进程。详见[局限](docs/zh/limits.md)。

### 测试网结算

这里用的是没有真实价值的**测试网**代币，不是主网，也不是生产结算。

2026-11-06，网关在 Base Sepolia（chain id 84532）上为一次工具调用完成了付款：[结算交易](https://sepolia.basescan.org/tx/0x07682129c2aaa44875659058cd142457d9b065f411a39783c08ea04cacc96141)。工具收费 $0.01，策略批准，钱包签名，工具把签名提交上链兑现。那次用的是网关自己持有的密钥；此后在链上只由 QuorumVault 签名。

| 角色 | 地址 |
|---|---|
| USDC（Circle 测试币） | [`0x036C…CF7e`](https://sepolia.basescan.org/address/0x036CbD53842c5426634e7929541eC2318f3dCF7e) |
| 付款钱包 | [`0x9754…01E2`](https://sepolia.basescan.org/address/0x9754cA4033df6680B32a7f34a888Bec3E31c01E2) |
| 收款方 | [`0x7a88…75f7`](https://sepolia.basescan.org/address/0x7a889Db6Ebf3A876E6E2035017A2624814F475f7) |
| Gas 支付方 | [`0x85f5…f659`](https://sepolia.basescan.org/address/0x85f51b4dE84e47aA439b5C0aE79BDe437571f659) |

我们没有部署自己的合约，结算用的是 USDC 自带的签名转账功能。

### QuorumVault 凭证

QuorumVault 是另一个钱包服务。对于由 AgentGate 管理的钱包，只有请求里带着 Gate 凭证时，QuorumVault 才会签这笔付款。Gate 凭证是一份短时有效的许可，只对应这一笔付款，由 AgentGate 用一把专用的 Ed25519 密钥签名，这把密钥不做别的用途。格式以 QuorumVault 的书面规范为准，`testdata/gate-credential` 里的共享测试向量证明两边逐字节一致。生成密钥时运行 `agentgate gatecred keygen --kid <名字>`：它把种子写进 `data/gate-cred.key`（权限 0600，从不打印），并打印 kid 和公钥。把 `AG_GATE_CRED_KID` 设成这个 kid，再把 kid 和公钥交给 QuorumVault 的运维，由他们加入签名的 gate 设置。

在链上（`network` 为 anvil、base-sepolia 或 base），网关只通过 QuorumVault 签 x402 付款，自己不持有任何能在链上动钱的密钥。网关需要 `AG_VAULT_*` 连接设置（URL、钱包 id、客户端证书和私钥、CA、令牌 URL、client id、client secret 文件）、上面的 Gate 凭证密钥、`AG_VAULT_AUDIENCE`（QuorumVault 部署名）和 `AG_VAULT_WALLET_ADDRESS`（QuorumVault 钱包的地址）；缺任何一项，网关都拒绝启动。和以前一样，先由策略决定：只有被允许的付款才拿到凭证，凭证只对应这一笔付款，最长 90 秒（可用 `AG_VAULT_CRED_TTL` 缩短）。如果 QuorumVault 拒签，agent 会收到 `vault_refused` 和 QuorumVault 的代码，为这笔付款冻结的钱会被释放，重试就是一笔新的付款。如果 QuorumVault 没有及时回答，agent 会收到 `vault_unavailable`，钱同样被释放；但 QuorumVault 的快速通道计数可能仍会算上这次被放弃的尝试。在 `network: sim`（进程内的测试链，没有任何价值）上，网关用启动时生成的一次性密钥签名，并在日志里写出它的地址。旧的本地密钥设置 `AG_SIGNER`、`AG_WALLET_KEY` 和 `AG_WALLET_KEY_FILE` 已删除：只要设置了其中一个，网关就拒绝启动。

## 许可证

MIT
