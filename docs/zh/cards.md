# 银行卡

[English](../cards.md)

卡这一侧是同一个 Mercury 账户的**买方侧**：公司用 Mercury 的卡支付 API 额度、云和软件的费用。Gate 把三件事分开做：**发卡**、**消费控制**、**事后对账**。

Mercury 目前**只支持沙盒**（假钱）。卡这一侧默认关闭，需要你主动打开。

```text
发卡 / 登记  ->  消费前（Gate）  ->  刷卡时（Mercury）  ->  消费后（对账）
```

## 有哪几种卡，谁来发

| 类型 | 是什么 | 谁发 | Gate 怎么拿到 |
|---|---|---|---|
| `debit_virtual` | 普通虚拟 debit 卡 | Gate，通过 Mercury 的 API 发（`issued_by: gate_api`） | `agentgate card issue` |
| `agent_card` | Mercury 独立的 Agent Card 产品 | **真人**，在 Mercury 网页后台或手机 App 里发（`issued_by: person`） | `agentgate card register` |

智能体不能自己创建 Agent Card、不能提高它的限额、不能解冻它，Gate 也不能。Gate 只**登记**已经存在的卡：它从 Mercury 把卡读回来，如果卡的类型和你声明的不一致，就拒绝登记。没有任何代码路径会发 Agent Card，也没有任何路径会改动 Mercury 上卡的限额、冻结或状态。

每张卡，Gate 只存：Mercury 的卡 id、**后四位**、类型、谁发的、状态，以及读回来的 Mercury 限额。**绝不**存完整卡号、CVV 或有效期：Mercury 只通过单独的 reveal 接口给这些，Gate 从不调用。有一个测试会读取所有卡相关的表和日志，只要里面出现卡号、CVV 或有效期就失败。

```bash
agentgate card issue --name "api credits" --account <gate account> --idempotency-key <key> --limit-usd 500 --period month
agentgate card register <mercury_card_id> --kind agent_card --account <gate account>
agentgate card list
```

幂等键必填：用同一个键再运行 `issue`，会返回第一次的卡，绝不会再发第二张。如果某次尝试没有收到回答，Gate 无法知道 Mercury 有没有发出卡，所以用该键重试会被拒绝：请到 Mercury 里找这张卡并 `register`，或者换一个新键。`register` 也会拒绝不在已配置 Mercury 账户上的卡。

发卡只在 Mercury 基础 URL 是沙盒时才允许；要用生产环境，必须另行明确打开。持卡人用 `--user-id`（或 `$AG_MERCURY_CARD_USER`）指定；两者都没有时，Gate 用组织里唯一的用户，并且从不新建用户。

## 消费控制的三层

三层各不相同，不要混为一谈。

### 1. 消费前：Gate

当 Gate 自己发起一笔采购时，智能体先问：`POST /v1/card/purchases`，body 为 `{card_id, amount_usd, merchant, purpose, idempotency_key}`。Gate 像对待其他付款一样做决定：工具 `mercury/card`，网络 `card`，**商户**作为收款方，然后依次是登记册、策略、预算，超过审批门槛时要 Gate 的真人批准。

- 拒绝：`403`（预算或 Gate 的卡限额用 `429`），带规则名和审计记录。
- 超过门槛：`202 approval_required`。真人运行 `agentgate approve allow <id> --by <name>`，智能体再发一次同样的请求。
- 允许：`200`，采购状态为 `expected`。Gate 在智能体的预算里**记下预期支出**，不动任何钱。刷卡发生在别处。

卡消费**没有**第二名用户的银行端审批。那一步属于 ACH，这里不用。

### 2. 刷卡时：Mercury

卡被使用的那一刻，由 **Mercury** 执行这张卡自己的限额和商户限制。Agent Card 的限额由真人设定，按日、周或月。Gate 看不到、也拦不住单笔刷卡。

采购前，如果库里存的卡状态超过五分钟，Gate 会重新向 Mercury 读取。在这个窗口内、或 Mercury 连不上时发生的冻结，Gate 看不到；不过 Mercury 自己仍会拒绝这笔刷卡。

Gate 可以给卡设自己的限额（`--gate-limit-usd` 加 `--gate-period`）。这是 **Gate 的一个策略数字**：它限制 Gate 在一个周期内对这张卡最多批准多少。它不是对刷卡的拦截。登记一张卡并设了 Gate 限额，不等于 Gate 能拦住每一笔刷卡。

### 3. 消费后：对账

对账器从 Mercury 读取账户的卡交易（网关里每五分钟一次，或手动运行一次 `agentgate card reconcile`）。它按**卡、金额、时间窗口**把每笔刷卡对到 Gate 批准过的采购，Mercury 给出商户名时再加上**商户**。每个结果都写进只增不改的事件链，并带一条审计记录：

| 结果 | 含义 |
|---|---|
| `matched` | 这笔刷卡对上了一笔已批准的采购。预算占用按实际金额结清。 |
| `unmatched` | Gate 从未批准过的刷卡。这是要警惕的信号：会记一条警告日志，`agentgate card unmatched` 可以列出。Gate 从未登记过的卡上的刷卡也会记录，并有单独的警报和计数。 |
| 采购仍为 `expected` | 还没刷。它最多等七天，之后变为 `expired`，预算里的预估额度归还。 |

同一时间只有一个对账器在运行（数据库锁），已匹配的刷卡不会被改为对应另一笔采购。

两笔金额相同的采购，会按先后顺序一对一匹配，商户名用来在并列时选择。窗口结束之后才出现的刷卡记为 `unmatched`，不算迟到的匹配。

## 打开它

```bash
export AG_MERCURY_TOKEN=...          # 只从环境变量读取
export AG_MERCURY_ACCOUNT=<checking account id>
agentgate registry add tool mercury/card --owner <team> --purpose "Company purchases by card" --status approved
agentgate serve --cards              # 或 AG_CARDS=true
```

其他设置：`--card-base-url`（`AG_MERCURY_BASE_URL`，默认沙盒）、`--card-account`、`--card-reconcile`（`AG_CARD_RECONCILE`，默认 5 分钟）。不加 `--cards` 时，这些路由返回 404，其他一切不变。令牌从不写日志也不存储；Mercury 返回的错误在显示或记日志之前，只保留 HTTP 状态和错误码。

`--cards` 搭配非沙盒的基础 URL 时拒绝启动，除非设置 `AG_CARDS_PRODUCTION=true` 表明这是有意为之。

每笔采购有一个金额为零的占位 hold，因为预算占用和审批都要挂在一个 hold 上。它和其他 hold 一样通过账本创建，不预留任何钱，也不改变余额。采购未结束时，账本自己的对账器不会动它，所以迟到的刷卡仍然会计入预算。

采购不会永远等下去。审批被拒会让它变为 `refused`；审批过期，或审批在崩溃中丢失，会让它变为 `failed`；决定之前请求就消失的，五分钟后变为 `failed`。用同一个键再问，会得到对应的答复（`403`、`409`，采购过期且没有刷卡则是 `410`）。幂等键属于单个智能体：另一个智能体发同样的键，会得到它自己的决定。

## 沙盒能证明什么、不能证明什么

| | 沙盒 |
|---|---|
| 用 API 发一张虚拟 debit 卡，读回来，存后四位和限额 | 可以，**前提是令牌有卡权限** |
| 登记真人创建的 Agent Card | 可以，同样需要卡权限 |
| Gate 的消费前决定、审批、预算、审计 | 可以：不依赖 Mercury |
| 读取账户的卡交易 | 可以读，但沙盒里没有卡交易 |
| 真实刷卡，以及它的 webhook | **不能** |

所以匹配器用 `Fake` 测试来证明：匹配上、未匹配的刷卡、还没刷的采购、同一时间只有一个对账器在运行（数据库锁），已匹配的刷卡不会被改为对应另一笔采购。

两笔金额相同的采购。2026-12-01 当天，所用的沙盒令牌对发卡、读卡和列用户都返回 `403 tokenNotInScope`，因此发卡这一步还没有在沙盒里真正跑过：令牌需要先有卡权限。

## 一月实盘会验证什么

webhook 接收器不在本任务范围内。**一月，实盘**，用真实账单：

- 一笔真实的卡消费：Gate 发起时的消费前检查、Mercury 在刷卡时的限额，以及这笔刷卡对回采购和审计链；
- 一笔没有经过 Gate 的刷卡，看 `unmatched` 警报会不会触发；
- Mercury 对卡消费的真实交易形态（商户名、金额正负、状态变化），沙盒里产生不了；
- 用 webhook 取代轮询；
- 本版本不做的两件事：已经匹配的刷卡，如果 Mercury 之后修改了金额或将其冲正，不会重新检查；每次对账都会重读最近 30 天的交易，账户繁忙时成本会变高。
