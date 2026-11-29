# Console API

[English](../console-api.md)

Console API 是产品控制台（allowra-console）读取数据的接口。它作为独立进程 `agentgate console-api` 运行在网关旁边，读同一个数据库。它只读：数据库连接是只读的，也从不执行迁移。

## 谁能调用

每个请求都带着公司身份提供方（OIDC）签发的访问令牌。API 用提供方公布的公钥验证签名，并检查签发方、受众和有效期。未签名的令牌、用共享密钥签名的令牌、以及提供方已撤下的密钥签的令牌，都会被拒绝。提供方轮换密钥后，API 会自己取到新密钥。

令牌里的一个声明给出用户的角色：Admin、Operator、Approver 或 Viewer。Keycloak 的 `realm_access.roles` 也可以用；没有这些角色的用户算 Viewer。这一版全部只读，所以每个角色都能读所有页面。

## 每个客户只看到自己的数据

令牌里的另一个声明给出用户所属的租户，一个小文件把每个租户映射到它拥有的 Gate 账户。每条查询都按这些账户过滤。没有租户的令牌，或租户不在文件里，什么也拿不到。查询别的租户的 agent 会得到“不存在”，和查询一个确实不存在的 agent 一样。有一个测试在两个租户里都放了数据，检查任何接口都不会返回另一个租户的行。

## 返回什么

- `me`：你是谁、你的角色、你的租户的账户。
- `overview`：今天和本月的花费、每个账户的预算使用、今天按通道统计的付款数、待审批数，以及告警（余额低、agent 被停用、密钥或 Vault 客户端证书 30 天内过期）。
- `agents`：每个 agent 的状态、今日花费、预算、白名单、密钥到期时间和用过的通道。从不返回密钥。
- `payments`：两个通道上的所有付款，最新的在前，分页返回，带 Gate 的决定和 QuorumVault 的答复。
- `policies`：一个 agent 或一个账户当前生效的限额和白名单。
- `vault/status`：Gate 自己记录的、经 QuorumVault 签名的情况。不调用任何 Vault 接口。

每页最多 200 行，时间范围最多 92 天。完整说明在 [api/console-v1.yaml](../../api/console-v1.yaml)（OpenAPI 3.1），有测试保证它和服务端一致。

## 运行

设置签发方、受众、租户文件和控制台的来源地址；`.env.example` 列出了全部设置。在 Kubernetes 里，在 Helm chart 中打开 `consoleApi.enabled`。这会加一个 Deployment，带自己的 Service 和 NetworkPolicy，只允许访问 DNS、Postgres 和身份提供方。
