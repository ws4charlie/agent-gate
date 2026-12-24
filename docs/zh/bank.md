# 银行通道

[English](../bank.md)

智能体可以请 Gate 用 ACH、国内电汇（wire）或实时支付（RTP）向银行收款方付款。Gate 先按自己的策略检查，然后把这笔付款作为一个**需要真人在银行那边批准的请求**提交给银行。Gate 从不直接转账。它会跟踪付款的每个状态，把每一步写进审计记录，并处理 ACH 退回。

银行是 Mercury，**只支持沙盒**（假钱）。这条通道默认关闭。

## 一笔付款怎么走

1. 智能体调用 `POST /v1/bank/payments`，body 为 `{recipient_id, amount_usd, idempotency_key, memo, method, purpose, duplicate_override}`。金额精确到分。`method` 为 `ach`（默认）、`wire` 或 `rtp`，其他值返回 `400`。
2. Gate 像对待其他付款一样做决定：工具为 `mercury/<method>`，网络为 `<method>`，收款方是收款方 id。智能体的收款方白名单里放 Mercury 的收款方 id。开启登记册检查时，每种方式的工具（`mercury/ach`、`mercury/wire`）各自需要已批准的登记项。收款方白名单、策略规则和预算对每种方式的作用完全相同。
   - 被拒：返回 `403`（预算类为 `429`），带规则名，写一条审计，不会向 Mercury 发任何东西。
   - 超过审批阈值：返回 `202 approval_required`。Gate 的真人运行 `agentgate approve allow <id> --by <name>`，智能体用同样的请求重试，付款就会提交。
   - 允许：先冻结资金，再向 Mercury 提交请求，返回 `202 {payment_id, state: "awaiting_bank_approval", mercury_request_id}`。
3. Mercury 的用户在 Mercury 后台批准或取消这个请求。Gate 轮询（默认每 30 秒）并更新状态。

同一个 `idempotency_key` 代表同一笔付款。同一个键换了付款方式或用途，返回 `409 idempotency_method_conflict`；换了 `duplicate_override`，返回 `409 idempotency_override_conflict`。两者都不会产生第二笔付款。付款记录在冻结任何资金之前先创建，所以同一个键的两个并发请求不会都去执行：后到的得到已保存的答复（第一个还在决定时返回 `409 request_in_flight`），银行也不会被问两次。

## 状态

`received`（幂等键的占位，决定之前）、`refused`、`awaiting_gate_approval`、`awaiting_bank_approval`、`bank_approved`、`sent`、`settled`、`cancelled`、`failed`、`returned`。

| Mercury 的状态 | Gate 状态 | 账本 |
|---|---|---|
| 请求待批 | `awaiting_bank_approval` | 资金冻结 |
| 请求已批准，交易待处理 | `bank_approved` | 冻结 |
| 交易已发出 | `sent` | 扣款 |
| 交易已发出并入账 | `settled` | 扣款 |
| 请求被取消或拒绝，交易被取消、失败或拦截 | `cancelled` 或 `failed` | 释放冻结，预算归还 |
| 交易在发出后失败或被冲回 | `returned` | 资金退回账户，预算归还 |

Gate 不认识的状态会被记录，状态保持不变。已入账的 ACH 会被继续观察五天，这是 ACH 退回可能需要的时间。已入账的 wire 不再观察。

付款一旦不可能再退回（ACH 过了这五天，wire 或 RTP 一入账），Gate 就按实付金额结清它的预算记账。这笔支出保持计入，任何操作都不能再归还它。已发出但始终没有入账的 RTP，一旦警报超过 24 小时，也按同样方式结清，因为 Gate 到那时就不再观察它了。

## Wire

wire 就是 `method: "wire"` 的付款。它必须带 `purpose`，这是 Mercury 对国内电汇的要求：

```json
{"method": "wire", "purpose": {"category": "vendor", "additional_info": "Acme Supplies"}}
```

`category` 取 Mercury 的付款类别（见 [Mercury API 文档](https://docs.mercury.com/)）。`vendor`、`contractor` 和 `other` 必须带 `additional_info`。wire 没有合法的 `purpose` 返回 `400`，ACH 带 `purpose` 同样返回 `400`。收款方在 Mercury 必须有国内电汇的收款信息。

开启 wire，要给它单独的登记项：

```bash
agentgate registry add tool mercury/wire --owner <团队> --purpose "Domestic wire through Mercury" --status approved
```

并把 `mercury/wire` 放进智能体的工具里。只被允许用 `mercury/ach` 的智能体不能发 wire。

请求提交之后，wire 走同样的状态。不同之处：

- wire 没有退回窗口。一旦 `settled`，Gate 不再观察它，之后收到的任何状态都不会改变它。
- wire 在发出前失败、被拦截或被冲回，结果是 `failed`。发出之后，结果是 `returned`，资金退回账户。
- `simulate-return` 对 wire 会被拒绝。糟糕的结局只能来自银行。

wire 不可能出现的状态：从 `settled` 到 `returned`（到达 `returned` 的唯一路径是从 `sent`）。其余状态都可能出现。

**已知的取舍：** Gate 在 wire 变为 `settled` 后就不再观察它，所以此后才失败或被召回的 wire 不会被发现，需要到银行手动核对。

## 银行没有给出明确答复时

**超时规则。** 对 Mercury 的请求如果没有得到明确答复（超时、5xx、连接中断、进程崩溃），绝不当成“没付”，也绝不改用别的方式。每个请求都把它的幂等键（`ag-<付款 id>`）放在外部备注里，Mercury 在查询时会原样返回。请求发出之前，付款先被标为“未确认”并提交，付款链里会多一个 `submit_attempt` 事件，所以崩溃也丢不了这个标记，第一次尝试结果不明时也留有痕迹；只有得到明确答复，或者在银行那边找到了这个请求，标记才会清除。标记存在时，`agentgate bank show` 会写明，资金继续冻结。下一次轮询，Gate 按这个标记向 Mercury 查请求：

- **找到：** 恰好一个请求带这个标记，付款从那里继续。
- **没找到：** Gate 用同一个幂等键、同一种方式把同一个请求再发一次，所以 Mercury 不会收两次。
- **拿不准：** 方式、收款方、金额都相同但没有标记的请求，绝不会被当成自己的。有两个请求带这个标记、或者查询本身失败，也不去猜。付款继续冻结，什么都不发。遇到相似但没标记的请求和两个匹配时会发出警报；查询失败则在下一次轮询再试。
- **不明确之后被拒：** 如果 Mercury 以 4xx 拒绝重发的请求，第一个请求可能已经在那里，所以付款不会被记为失败。它继续冻结并发出警报。只有第一次、干净的尝试被拒，付款才以 `failed` 结束。
- **太久：** 未确认超过 15 分钟的付款会发出警报。

同一时刻只有一个发送方提交某笔付款的请求（付款上的租约，只有持有者才能交还），所以创建它的请求和轮询器不会同时发送。一次发送超过 45 秒就会被中断，Mercury 客户端内部不会重试；租约的时长是发送超时再加 30 秒。两笔付款永远不会共用同一个 Mercury 请求。已有警报的付款最多每十分钟查询一次银行。银行拒绝了一次重发（`rejected_after_unclear`）之后，这笔付款不会再发出任何东西，即使之后又有别的警报。

**手动结束被冻结的付款。** 到银行核对过的人运行 `agentgate bank resolve <payment_id> --adopt <mercury_request_id> --by <姓名>` 或 `--fail --by <姓名>`。`--adopt` 会读取这个请求，方式、收款方、金额与付款不符，或者带着别的付款的标记，就拒绝。`--fail` 把付款结束为 `failed` 并释放冻结。两者都以 `human:<姓名>` 写入付款链和审计。

**第一笔实盘 RTP。** 依赖查询之前，先确认 Mercury 对 RTP 接受并返回 `externalMemo`：目前只在沙盒里用 ACH 和 wire 请求验证过，没有用 RTP 验证，因为沙盒里没有任何 RTP 能走完。确认之前，未确认的 RTP 会以警报交给人处理。

**标记对收款方可见。** 它放在 `externalMemo` 里，Mercury 会把它显示给收款方，所以收款方能看到付款上的 `ag-<付款 id>`。它不含任何别的数据。已在沙盒里验证：Mercury 对 ACH 和 wire 请求都接受这个标记，并原样返回。

**在有标记之前提交的付款。** 标记出现之前，ACH 和 wire 的请求既没有标记，也没有未确认标志。标记引入时正在等待提交请求的付款会被标为“未标记”。Gate 查不到它，所以绝不重发，也绝不把相似的请求当成它的：它会被冻结，并发出警报 `untagged_payment`，由人用 `agentgate bank resolve` 结束。这只适用于已有的付款记录。Gate 启动时也会标记这类付款：某个旧版本在迁移之后又创建了付款的情况。这个标记是幂等的，只碰没有标记历史的付款。

各方式自己的部分不变。ACH 保留退回窗口。发出之后失败或被冲回的 ACH 和 wire，仍然以 `returned` 结束并退款（“发出后不退款”的规则及其警报只属于 RTP）。

## 实时支付（RTP）

RTP 就是 `method: "rtp"` 的付款：工具 `mercury/rtp`，网络 `rtp`，有自己的登记项，收款方白名单、预算和审批规则与其他方式相同。它不需要 `purpose`。它与 wire 共用同一条流程，但不共用同一套假设：它即时到账、不可撤销，所以 Gate 用最严的方式解读它的状态。

**它需要什么。** 付款账户必须是 Mercury 合作银行（Column N.A.）提供的、能发 RTP 的账户：Mercury 在账户上用 `canSendRealTimePayments` 报告。收款方的银行也必须支持 RTP 或 FedNow。Gate 在启动时读取这个标志（日志写 `mercury rtp eligibility`），之后答案超过十分钟就重新读取。如果刷新不了，上一次的答案最多再用一小时，之后这个标志算作未知。标志为 false 时，`rtp` 仍然登记在册，但请求会被 `403 rtp_not_eligible` 拒绝：不冻结资金，也不调用 Mercury。标志未知时，返回 `503 rtp_eligibility_unknown`。已批准的 RTP 在提交之前会再检查一次资格；如果账户已经失去资格，付款以规则 `rtp_not_eligible` 结束为 `failed`。如果 Mercury 以 4xx 拒绝请求（例如收款方银行两者都不支持），付款以规则 `rtp_refused` 结束为 `failed`。

**超时规则。** 所有方式（ACH、wire 和 RTP）用同一条规则：见上面的“银行没有给出明确答复时”。对 RTP 它最重要，因为钱发出去就收不回来。

**状态。** 到 `sent` 之前与 wire 相同：发出前失败，结果是 `failed`。之后：

- `sent` 和 `settled` 是终态：没有退回窗口，`simulate-return` 会被拒绝。
- 如果 Mercury 在付款发出之后报告它失败、被冲回、被拦截或被取消，或者报告它的请求被拒绝或取消，Gate 不退款、不改变状态，也不把它记为失败。它只发出一次警报：日志写 `ALARM`，付款链多一条备注，审计记录为 `bank_alarm`，付款的警报列写明原因（`agentgate bank list` 和 `show` 会显示）。由人到银行核对。
- 已入账的 RTP 还会被继续观察 24 小时，只为警报。已发出且已有警报的付款，过了这个窗口就不再轮询。
- RTP 不可能出现的状态：`returned`。

**警报只改变这个标志。** 警报的代码有：`after_sent`、`request_rejected_after_sent`、`request_cancelled_after_sent`、`unmatched_candidate`、`ambiguous_lookup`、`unconfirmed_timeout` 和 `rejected_after_unclear`。

**沙盒可能不支持 RTP。** Mercury 的文档没有承诺 RTP 能在沙盒里走完。如果不能，规则和状态映射由自动化测试覆盖，实盘开户后再验。

每次状态变化及其涉及的资金（冻结、扣款、释放或退款，以及预算）在同一个数据库事务里提交，所以崩溃后要么都有要么都没有。常规对账器不会动未结束付款的冻结，只有银行轮询器会结算或释放它。

每次状态变化都会在同一个事务里写一行 `bank_payment_events`（只追加的链：付款、序号、前态、后态、操作者、详情）和一条审计记录。这条链能看出谁发起、金额和收款方、策略结论和规则、Gate 审批人、Mercury 审批人以及最终状态。查看：

```bash
agentgate bank list
agentgate bank show <payment_id>
```

## 开启

```bash
export AG_MERCURY_TOKEN=...         # 沙盒 token，只从环境变量读取
export AG_MERCURY_ACCOUNT=<支票账户 id>
agentgate registry add tool mercury/ach --owner <团队> --purpose "ACH through Mercury" --status approved
agentgate serve --mercury           # 或 AG_MERCURY=true
```

其他设置：`--mercury-base-url`（`AG_MERCURY_BASE_URL`，默认沙盒）、`--mercury-poll`（`AG_MERCURY_POLL`，默认 30 秒）、`--mercury-proxy`（`AG_MERCURY_PROXY`，见下）。日志会写 `mercury bank rail on (sandbox)`。不加 `--mercury` 时该路由返回 404，其他行为完全不变。

token 不会被记录或保存。它应当是只能“请求付款”、不能直接转账的 Mercury token。

## 24 小时同额拦截

同一账户、同一收款方、同一金额、同一方式，24 小时内 Mercury 会拦截，换幂等键也拦。在申请路径（Gate 用的就是这条）上，检查发生在创建申请的时候，审批通过时不再复查。Mercury 会以 4xx 拒绝，Gate 记为 `bank_refused`（付款结束为 `failed`，冻结释放）。

确有意的重复付款可以用 Mercury 的 `duplicateCheckOverride` 跳过检查。Gate 只对经过 Gate 真人批准的付款传递它，并写入审计。要用它，发送 `duplicate_override: true`：

- 带覆盖的付款一律要等 Gate 的真人批准，不论金额多少、是否超过审批阈值。任何一位 Gate 的真人都可以批准，用 `agentgate approve allow <id> --by <name>` 或在控制台里批准。智能体不能。
- 批准人能看到它为什么在等：批准项的原因写 `duplicate_override`（`agentgate approve list` 会显示）。
- 覆盖是付款的一部分。没带覆盖时给出的批准，不能用来提交带覆盖的付款，反过来也一样。同一个键换了覆盖值，返回 `409 idempotency_override_conflict`。
- 只有在提交已批准的付款时，Gate 才把 `duplicateCheckOverride` 发给 Mercury。
- 审计里看得到：决定记录是 `require_approval`，规则为 `duplicate_override`，另有一行记录这次批准。`approval_required` 事件带同一条规则，付款链上的每个事件都带 `duplicate_override: true` 和 Gate 审批人。`agentgate bank list` 和 `show` 也会显示。

每周给同一收款方付同样金额不在窗口内，不需要覆盖。

## 沙盒里看到的

- 已批准的 ACH 在 Mercury 一直是 `pending`，所以 Gate 把它停在 `bank_approved`，没有到 `sent` 或 `settled`。
- 已批准的国内 wire 在 Mercury 以一个笼统的错误失败。Gate 把它记为 `failed` 并释放冻结。
- 第一笔还在待批时，第二笔相同请求没有触发 24 小时拦截。
- 一笔经 Gate 提交的 ACH 请求，带着标记被 Mercury 接受，并且 Mercury 把这个标记作为请求的备注原样返回。
- 一笔经 Gate 提交的 wire 请求，把标记放在 `externalMemo` 里被 Mercury 接受，并且 Mercury 把这个标记作为请求的备注原样返回。
- 沙盒账户的 `canSendRealTimePayments` 为 `true`，但 Mercury 拒绝了发往沙盒 RTP 测试收款方的 RTP（“收款方的路由号不支持实时支付”）。Gate 以规则 `rtp_refused` 把它记为 `failed`，并释放冻结。沙盒里没有任何一笔 RTP 走完。

所以 `sent` 和 `settled` 目前只有自动化测试覆盖。

## 两个演示

`scripts/bank-demo.sh` 在沙盒里运行演示。需要 `DATABASE_URL`、token、`AG_MERCURY_ACCOUNT` 和 `DEMO_RECIPIENT_ID`（该沙盒里的一个 ACH 收款方）。再给 `DEMO_WIRE_RECIPIENT_ID`（一个有国内电汇收款信息的收款方），脚本还会跑一笔 wire：金额超过审批阈值，由 Gate 的真人批准，然后带着用途提交。

- **演示 A，正常 ACH。** 一笔 1 美元的付款通过策略，提交给 Mercury，停在 `awaiting_bank_approval`。脚本会打印“正在等待 Mercury 后台批准”，没人批准就以 0 退出。有人批准后 Gate 会自己继续：`sent`，然后 `settled`。
- **演示 B，超限。** 日限额 100 美元的智能体请求 150 美元，立刻被拒（`budget_daily`），写一条审计，不会调用 Mercury。

## 两人规则

Mercury 不允许创建 API token 的用户批准该 token 发起的请求，必须由另一位有批准权限的人来做。沙盒组织目前只有一个用户，所以演示付款暂时无法被批准。生产环境需要第二个有批准权限的 Mercury 用户，开户时就要加上：没有它，银行端的批准无法完成。在那之前付款会停在 `awaiting_bank_approval`，这正是设计的目的：智能体无法独自转走钱。

## 模拟退回

真实的 ACH 退回由轮询发现：Mercury 报告交易在发出后被冲回或失败，Gate 把付款改为 `returned`，把钱退回账户并归还预算。

**沙盒无法产生退回，所以这一步是模拟的。** `agentgate bank simulate-return <payment_id> [--code R01]` 运行与轮询相同的代码，操作者记为 `simulated-return`。它只对已发出或已入账的 ACH 付款（wire 会被拒绝）、并且自己的记录显示在沙盒上创建的付款有效。每笔付款都记录它所在的银行环境，所以生产网关的付款永远不会被模拟退回。

## 生产环境须知

**IP 白名单。** Mercury 只对直接付款（`createTransaction`）要求来源 IP 在 token 白名单上，因为它跳过审批。Gate 用的是申请路径（`request-send-money`），它的控制是 Mercury 后台的审批，不需要固定出口 IP，所以不需要代理。`AG_MERCURY_PROXY` 只在 Gate 将来改用直接付款时才有关系。上线时按真实的 token 和 Gate 实际调用的接口确认。

**第二位审批人。** 生产环境需要第二位有批准权限的 Mercury 用户，见上。

**部署。** 迁移 `0023` 和 `0024` 运行之前，先把旧版本排空：不给请求打标记的网关，在迁移之后不能再创建 ACH 或 wire 付款。如果它还在创建，留下的付款就没有标记历史。Gate 启动时会标记这些记录（见上），它们会被冻结并发出警报，直到有人手动处理。

离开沙盒是一次有意的改动：base URL 必须明确设置，日志会写 `NOT the sandbox`，`simulate-return` 仍然会被拒绝。
