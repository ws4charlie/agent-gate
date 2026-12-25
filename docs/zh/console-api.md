# Console API

[English](../console-api.md)

Console API 是产品控制台（allowra-console）读取数据的接口。它作为独立进程 `agentgate console-api` 运行在网关旁边，读同一个数据库。它只读：数据库连接是只读的，也从不执行迁移。

## 谁能调用

每个请求都带着公司身份提供方（OIDC）签发的访问令牌。API 用提供方公布的公钥验证签名，并检查签发方、受众和有效期。未签名的令牌、用共享密钥签名的令牌、以及提供方已撤下的密钥签的令牌，都会被拒绝。提供方轮换密钥后，API 会自己取到新密钥。

令牌里的一个声明给出用户的角色：Admin、Operator、Approver 或 Viewer。Keycloak 的 `realm_access.roles` 也可以用；没有这些角色的用户算 Viewer。所有角色都能读；只有 Operator 或 Admin 能修改 agent 和策略，只有 Approver 能审批。身份提供方的 realm 和别的产品共用时，设置角色前缀（`AG_CONSOLE_API_ROLE_PREFIX`，例如 `console-`）：这时只有 `console-admin`、`console-operator` 等才算数，单独的 `admin`（别的产品的角色）什么权限也不给。只有在配置的声明（默认 `roles`）为空时才会读 Keycloak 的 `realm_access.roles`，所以设置前缀时，请把控制台角色放在那个声明里。启动时记录一次生效的映射；令牌里没有已知角色时，在 debug 级别记录它的 subject。

## 每个客户只看到自己的数据

令牌里的另一个声明给出用户所属的租户，一个小文件把每个租户映射到它拥有的 Gate 账户。每条查询都按这些账户过滤。没有租户的令牌，或租户不在文件里，什么也拿不到。查询别的租户的 agent 会得到“不存在”，和查询一个确实不存在的 agent 一样。有一个测试在两个租户里都放了数据，检查任何接口都不会返回另一个租户的行。

## 返回什么

- `me`：你是谁、你的角色、你的租户的账户。
- `overview`：今天和本月的花费、每个账户的预算使用、今天按通道统计的付款数、待审批数，以及告警（余额低、agent 被停用、密钥或 Vault 客户端证书 30 天内过期）。
- `agents`：每个 agent 的状态、今日花费、预算、白名单、密钥到期时间和用过的通道。从不返回密钥。
- `payments`：两个通道上的所有付款，最新的在前，分页返回，带 Gate 的决定和 QuorumVault 的答复。
- `policies`：一个 agent 或一个账户当前生效的限额和白名单。
- `vault/status`：Gate 自己记录的、经 QuorumVault 签名的情况。不调用任何 Vault 接口。
- `wallet`：Gate 自己的钱包（QuorumVault MPC 热分片 1）在链上有多少：USDC 和 gas。只对平台自己的租户开放，见下文。

每页最多 200 行，时间范围最多 92 天。

## 修改 agent

Operator 或 Admin 可以停用和恢复 agent、改名，以及替换它的策略：每日、每月、每任务和每分钟的限额、单笔付款上限、审批门槛，以及允许的模型、工具、收款方和资产。停用会拦下 agent 在所有通道上的下一个请求，也会拦下已经在处理、但还没扣费的请求：它在扣费那一步被拒绝，任何东西都还没签名，也还没发给银行。停用之前已经扣过费的请求：模型或工具调用约一秒内被切断；付款可能仍会完成。

每个 agent 都有一个版本号。修改时必须带上所依据的版本（`If-Match` 头）。如果其间别人改过这个 agent，API 会拒绝并返回当前状态，这样没人会覆盖自己没看到的修改。停用可以不带版本，保证紧急停止永远不会失败。

限额是文本形式的美元金额，例如 `"25.50"`。不限额用 `null`。`"0"` 是真正的零：一分钱也不能花。要一下停掉所有操作，请停用 agent。资产用 CAIP-19 id 表示，`eip155:<chain id>/erc20:<合约地址>`，或者简写成 `eip155:<chain id>:<合约地址>`；存储时统一成小写，空列表表示允许任何资产。账户也可以有自己的策略（`PUT /console/v1/policies/accounts/{id}`），作用在账户的每个 agent 上，见[策略](policy.md#整个账户的限额)。

收款方是校验和格式的 EVM 地址，或银行收款人 id。未知字段、超长列表和格式不对的条目都会被拒绝。

每一次成功的修改都会记入专门的审计表：谁改的、租户、哪个 agent、修改前后的状态和请求 id。修改和它的记录一起提交。审计表只记录已提交的修改：被拒绝的尝试（角色或租户不对、agent 不存在、版本过期或缺失、请求体不对）写进日志，每次一行，记下谁、做什么、哪个 agent 和原因，从不记请求体。读取在只读的数据库会话里进行；修改走另一个会话，只有一条代码路径。要让 API 完全不做修改，设置 `AG_CONSOLE_API_READ_ONLY`。完整说明在 [api/console-v1.yaml](../../api/console-v1.yaml)（OpenAPI 3.1），有测试保证它和服务端一致。

## 审批

超过 agent 审批门槛的请求会等人决定，钱一直冻结着（见[策略](policy.md#需要人批准时)）。`GET /console/v1/approvals` 按时间从新到旧列出本租户的队列：`status=waiting`（默认，正好是概览里 `open_approvals` 数的那些）或 `status=decided`。每一项写明 agent、通道、金额、收款方、付款用的链和资产、触发的门槛，以及策略引擎给的理由。

只有 Approver 角色能做决定：`POST /console/v1/approvals/{id}/allow` 或 `/deny`，可以附一句最多 280 个字符的备注。Admin 不包含 Approver。做决定不需要 `If-Match`：一项从等待变成已决定只会发生一次，再决定一次，或者过期后再决定，都返回 409 和这一项当前的状态。决定会记下 `console:<sub>` 作为审批人，并在同一个事务里写一条带备注的审计记录。

批准后冻结的钱保持不动，agent 用同一个 `Idempotency-Key` 重发的请求只执行一次，其他规则照样检查。拒绝会释放冻结的钱，不付任何款。这和 `agentgate approve allow|deny` 是同一个队列、同样的效果。一个人不能决定自己发起的请求；目前没有请求记录发起它的人，所以这项检查已经就位，但还没有可比对的对象。

## Gate 的钱包

`GET /console/v1/wallet` 直接从链上读取 Gate 付款用的钱包，不经过 Vault：地址、链（CAIP-2）、USDC 余额和原生币（gas）余额。一次读取保留 30 秒，这段时间里所有请求共用它，所以开很多个控制台也只对节点发一次请求。读取失败时，显示上一次成功的值，带 `stale: true` 和读取时间；如果从来没有读成功过，返回 503 `chain_unavailable`。节点报告的链和配置的不一样，也算读取失败。

总览用同一次读取给 “Gate wallet” 发 `low_balance` 告警（在一次都没读成功时，告警内容是 “balance unreadable”）：USDC 低于 1 美元（`AG_CONSOLE_API_WALLET_MIN_USD`），或 gas 低于 `AG_CONSOLE_API_WALLET_MIN_GAS_ETH`（默认关闭：Gate 只签付款授权，gas 由卖方的 facilitator 付）。

只有平台自己的租户能看到钱包和它的告警，名单在 `AG_CONSOLE_API_WALLET_TENANTS` 里（Helm：`consoleApi.wallet.tenants`）；默认为空，设置之前谁都看不到。这个钱包替所有客户付款，它的余额和地址会暴露所有客户花了多少、付给了谁。其他租户得到 404，和访问不存在的路由一样，因此无法知道钱包是否存在。设置 `AG_CONSOLE_API_WALLET_NETWORK`（anvil、base-sepolia，或配合 `AG_ALLOW_MAINNET=1` 的 base）、`AG_VAULT_WALLET_ADDRESS` 和 `AG_RPC_URL`，在 anvil 上再设代币地址 `AG_CONSOLE_API_WALLET_USDC`。RPC URL 从不写进日志。超过约 92 亿 USDC 的余额放不进 API 的金额类型：这时 `usdc` 显示它能表示的最大值，`usdc_saturated` 为 true；`usdc_atomic` 始终是精确值，低余额告警也保持正确。在 Helm 里打开 `consoleApi.wallet.enabled`。

## 运行

设置签发方、受众、租户文件和控制台的来源地址；`.env.example` 列出了全部设置。如果身份提供方的证书由私有 CA 签发，把这个 CA 的 PEM 文件写在 `AG_CONSOLE_API_ISSUER_CA` 里（Helm：`consoleApi.issuerCA`，来自 Secret 或 ConfigMap 的一个 key）。它只用于连接身份提供方，叠加在系统根证书之上；进程里的其他连接都不用它。在 Kubernetes 里，在 Helm chart 中打开 `consoleApi.enabled`。这会加一个 Deployment，带自己的 Service 和 NetworkPolicy，只允许访问 DNS、Postgres 和身份提供方；打开 `consoleApi.wallet.enabled` 时还能访问链的 RPC。
