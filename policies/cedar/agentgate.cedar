// AgentGate runtime policy as Cedar. It mirrors policy.Evaluate in
// internal/policy and runs beside it: in shadow mode Cedar only observes, with
// the gateway's --cedar-enforce its verdict counts.
//
// One permit, then one forbid per rule. Each forbid carries @rule, the rule id
// the Go engine reports. When several forbids fire, the one earliest in the
// Go rule order is reported (see internal/cedarpolicy).
//
// Limits: an absent attribute is "no limit"; a present one, 0 included, is
// enforced. The agent's limits are on the principal, its account's on
// principal.account. Where both have a limit the stricter wins: a forbid fires
// when either is broken. The account's daily and monthly budgets count every
// agent of the account (account_*_total). The *_total values are summed by
// the caller so Cedar arithmetic cannot overflow.

permit (principal, action in [Action::"call_model", Action::"call_tool", Action::"pay"], resource);

@rule("agent_killed")
forbid (principal, action, resource)
when { principal.status == "killed" };

@rule("agent_revoked")
forbid (principal, action, resource)
when { principal.status != "active" && principal.status != "killed" };

@rule("invalid_request")
forbid (principal, action, resource)
unless { context.valid };

@rule("scope_model")
forbid (principal, action == Action::"call_model", resource)
unless { context.model_in_scope && context.account_model_in_scope };

@rule("scope_tool")
forbid (principal, action in [Action::"call_tool", Action::"pay"], resource)
unless { context.tool_in_scope && context.account_tool_in_scope };

@rule("scope_payee")
forbid (principal, action == Action::"pay", resource)
unless { context.payee_in_scope && context.account_payee_in_scope };

@rule("asset_not_allowed")
forbid (principal, action == Action::"pay", resource)
unless { context.asset_in_scope && context.account_asset_in_scope };

@rule("registry_unapproved")
forbid (principal, action, resource)
when { context.registry_on }
unless { context.registry_approved };

@rule("max_per_payment")
forbid (principal, action == Action::"pay", resource)
when {
  (principal has max_per_payment && context.amount > principal.max_per_payment) ||
  (principal.account has max_per_payment && context.amount > principal.account.max_per_payment)
};

@rule("velocity")
forbid (principal, action, resource)
when {
  (principal has velocity_per_minute && context.velocity_total > principal.velocity_per_minute) ||
  (principal.account has velocity_per_minute && context.velocity_total > principal.account.velocity_per_minute)
};

@rule("budget_task")
forbid (principal, action, resource)
when {
  (principal has task_budget && context.task_total > principal.task_budget) ||
  (principal.account has task_budget && context.task_total > principal.account.task_budget)
};

@rule("budget_daily")
forbid (principal, action, resource)
when { principal has daily_budget && context.daily_total > principal.daily_budget };

@rule("budget_monthly")
forbid (principal, action, resource)
when { principal has monthly_budget && context.monthly_total > principal.monthly_budget };

@rule("account_budget_daily")
forbid (principal, action, resource)
when { principal.account has daily_budget && context.account_daily_total > principal.account.daily_budget };

@rule("account_budget_monthly")
forbid (principal, action, resource)
when { principal.account has monthly_budget && context.account_monthly_total > principal.account.monthly_budget };

@rule("approval_threshold")
@verdict("require_approval")
forbid (principal, action, resource)
when {
  (principal has approval_threshold && context.amount > principal.approval_threshold) ||
  (principal.account has approval_threshold && context.amount > principal.account.approval_threshold)
}
unless { context.approved };
