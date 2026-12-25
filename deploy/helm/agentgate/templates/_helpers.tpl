{{- define "agentgate.name" -}}
{{- .Chart.Name | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "agentgate.fullname" -}}
{{- if contains .Chart.Name .Release.Name -}}
{{- .Release.Name | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-%s" .Release.Name .Chart.Name | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}

{{- define "agentgate.labels" -}}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version }}
app.kubernetes.io/name: {{ include "agentgate.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/version: {{ include "agentgate.tag" . | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end -}}

{{/* selector labels: call with (dict "ctx" . "component" "gateway") */}}
{{- define "agentgate.selector" -}}
app.kubernetes.io/name: {{ include "agentgate.name" .ctx }}
app.kubernetes.io/instance: {{ .ctx.Release.Name }}
app.kubernetes.io/component: {{ .component }}
{{- end -}}

{{- define "agentgate.tag" -}}
{{- .Values.image.tag | default .Chart.AppVersion -}}
{{- end -}}

{{- define "agentgate.image" -}}
{{- if .Values.image.digest -}}
{{ .Values.image.repository }}@{{ .Values.image.digest }}
{{- else -}}
{{ .Values.image.repository }}:{{ include "agentgate.tag" . }}
{{- end -}}
{{- end -}}

{{/* AG_RPC_URL env entry, literal or from a Secret; empty when neither is set. */}}
{{- define "agentgate.rpcEnv" -}}
{{- if .Values.chain.rpcUrlSecret.name -}}
- name: AG_RPC_URL
  valueFrom:
    secretKeyRef: {name: {{ .Values.chain.rpcUrlSecret.name | quote }}, key: {{ .Values.chain.rpcUrlSecret.key | quote }}}
{{- else if .Values.chain.rpcUrl -}}
- {name: AG_RPC_URL, value: {{ .Values.chain.rpcUrl | quote }}}
{{- end -}}
{{- end -}}

{{- define "agentgate.serviceAccountName" -}}
{{- if .Values.serviceAccount.create -}}
{{- .Values.serviceAccount.name | default (include "agentgate.fullname" .) -}}
{{- else -}}
{{- .Values.serviceAccount.name | default "default" -}}
{{- end -}}
{{- end -}}

{{- define "agentgate.paidtoolHost" -}}
{{ include "agentgate.fullname" . }}-paidtool
{{- end -}}

{{- define "agentgate.paidtoolURL" -}}
http://{{ include "agentgate.paidtoolHost" . }}:{{ .Values.paidtool.port }}
{{- end -}}

{{/* "true" when QuorumVault signs: payments on a chain (anvil, base-sepolia, base).
On sim the gateway signs with a throw-away key; there is no other signer. */}}
{{- define "agentgate.vault" -}}
{{- if and .Values.payments.enabled (has .Values.payments.network (list "anvil" "base-sepolia" "base")) -}}true{{- end -}}
{{- end -}}

{{/* AG_ALLOW_MAINNET env entry for a pod on this network: only with
mainnet.allow and network base. Call with (dict "ctx" . "network" <network>). */}}
{{- define "agentgate.mainnetEnv" -}}
{{- if and (eq .network "base") (eq (include "agentgate.mainnetAllowed" .ctx) "true") -}}
- {name: AG_ALLOW_MAINNET, value: "1"}
{{- end -}}
{{- end -}}

{{/* "true" only for the boolean true: --set-string mainnet.allow=true, "yes" or 1 do not count. */}}
{{- define "agentgate.mainnetAllowed" -}}
{{- $m := .Values.mainnet | default dict -}}
{{- if and (kindIs "bool" $m.allow) $m.allow -}}true{{- end -}}
{{- end -}}

{{/* Fails the render on settings that cannot work. */}}
{{- define "agentgate.validate" -}}
{{- $_ := required "database.existingSecret is required (a Secret holding the Postgres URL)" .Values.database.existingSecret -}}
{{- range $old := list "signer" "wallet" -}}
{{- if hasKey $.Values $old -}}
{{- fail (printf "%s was removed: the gateway signs on a chain only through QuorumVault (the vault.* and gateCred.* values replace it) and on sim with a throw-away key; delete %s from your values" $old $old) -}}
{{- end -}}
{{- end -}}
{{- if and .Values.image.digest (not (regexMatch "^sha256:[0-9a-f]{64}$" .Values.image.digest)) -}}
{{- fail "image.digest must be sha256:<64 hex>" -}}
{{- end -}}
{{- if and .Values.chain.rpcUrl .Values.chain.rpcUrlSecret.name -}}
{{- fail "set chain.rpcUrl or chain.rpcUrlSecret.name, not both" -}}
{{- end -}}
{{- $chains := list "anvil" "base-sepolia" "base" -}}
{{- $payBase := and .Values.payments.enabled (eq .Values.payments.network "base") -}}
{{- $toolBase := and .Values.paidtool.enabled (eq .Values.paidtool.network "base") -}}
{{- if or $payBase $toolBase -}}
{{- if ne (include "agentgate.mainnetAllowed" .) "true" -}}
{{- fail "network base is Base mainnet, real money: it needs mainnet.allow=true (a boolean)" -}}
{{- end -}}
{{- if .Values.chain.rpcUrl -}}
{{- fail "on network base set chain.rpcUrlSecret.name, not chain.rpcUrl: a mainnet RPC URL carries a provider key" -}}
{{- end -}}
{{- end -}}
{{- if $payBase -}}
{{- $cap := toString (.Values.payments.maxTxUSD | default "") -}}
{{- if not (regexMatch "^[0-9]+([.][0-9]{1,9})?$" $cap) -}}
{{- fail (printf "payments.maxTxUSD is required on network base: a USD amount above 0 and at most 0.05, got %q" $cap) -}}
{{- end -}}
{{- if or (le (float64 $cap) 0.0) (gt (float64 $cap) 0.05) -}}
{{- fail (printf "payments.maxTxUSD on network base must be above 0 and at most 0.05, got %s" $cap) -}}
{{- end -}}
{{- end -}}
{{- if and $toolBase .Values.paidtool.payTo .Values.vault.walletAddress (eq (lower (toString .Values.paidtool.payTo)) (lower (toString .Values.vault.walletAddress))) -}}
{{- fail "paidtool.payTo must not be vault.walletAddress on network base: it is the wallet Gate pays from" -}}
{{- end -}}
{{- $needRPC := or (and .Values.payments.enabled (has .Values.payments.network $chains)) (and .Values.paidtool.enabled (has .Values.paidtool.network $chains)) -}}
{{- if and $needRPC (not .Values.chain.rpcUrl) (not .Values.chain.rpcUrlSecret.name) -}}
{{- fail "chain.rpcUrl or chain.rpcUrlSecret.name is required when payments.network or paidtool.network is anvil or base-sepolia (on base: the Secret)" -}}
{{- end -}}
{{- if and .Values.paidtool.enabled .Values.payments.enabled .Values.payments.paidtoolTools (ne .Values.payments.network .Values.paidtool.network) -}}
{{- fail (printf "payments.network (%s) and paidtool.network (%s) differ, but payments.paidtoolTools sends payments to this paid tool" .Values.payments.network .Values.paidtool.network) -}}
{{- end -}}
{{- if not (regexMatch "^[A-Za-z0-9._-]+$" .Values.gateCred.key) -}}
{{- fail "gateCred.key must be a plain file name" -}}
{{- end -}}
{{- range $name, $_ := .Values.gateway.cedarPolicies -}}
{{- if not (hasSuffix ".cedar" $name) -}}
{{- fail (printf "gateway.cedarPolicies: %q must end in .cedar (the gateway loads only *.cedar)" $name) -}}
{{- end -}}
{{- end -}}
{{- if .Values.paidtool.token -}}
{{- if ne .Values.paidtool.network "anvil" -}}
{{- fail "paidtool.token is for paidtool.network=anvil only" -}}
{{- end -}}
{{- if not (regexMatch "^0x[0-9a-fA-F]{40}$" .Values.paidtool.token) -}}
{{- fail "paidtool.token must be a 0x address" -}}
{{- end -}}
{{- end -}}
{{- if and .Values.paidtool.fund (not .Values.paidtool.fundAddress) -}}
{{- fail "paidtool.fund needs paidtool.fundAddress" -}}
{{- end -}}
{{- if and (eq .Values.paidtool.network "sim") (or .Values.paidtool.fund .Values.paidtool.fundAddress) -}}
{{- fail "paidtool.fund/fundAddress on sim: the gateway's sim key is made at start and never known in advance, so no address can be funded and sim payments are not payable in Kubernetes; to pay, use network anvil or base-sepolia, where QuorumVault signs (vault.*, gateCred.*)" -}}
{{- end -}}
{{- if include "agentgate.consoleWallet" . -}}
{{- if not (and .Values.payments.enabled (has .Values.payments.network $chains)) -}}
{{- fail "consoleApi.wallet.enabled needs payments.enabled on anvil or base-sepolia (or base): the wallet is the one Gate pays from" -}}
{{- end -}}
{{- if not .Values.vault.walletAddress -}}
{{- fail "consoleApi.wallet.enabled needs vault.walletAddress" -}}
{{- end -}}
{{- $usdc := .Values.consoleApi.wallet.usdc -}}
{{- if and $usdc (ne .Values.payments.network "anvil") -}}
{{- fail "consoleApi.wallet.usdc is for payments.network=anvil only (base-sepolia and base use Circle's USDC)" -}}
{{- end -}}
{{- if and $usdc (not (regexMatch "^0x[0-9a-fA-F]{40}$" $usdc)) -}}
{{- fail "consoleApi.wallet.usdc must be a 0x address" -}}
{{- end -}}
{{- $seen := dict -}}
{{- range .Values.consoleApi.wallet.tenants -}}
{{- if not (hasKey $.Values.consoleApi.tenants .) -}}
{{- fail (printf "consoleApi.wallet.tenants: %q is not a key of consoleApi.tenants" .) -}}
{{- end -}}
{{- if hasKey $seen . -}}
{{- fail (printf "consoleApi.wallet.tenants: %q is listed twice" .) -}}
{{- end -}}
{{- $_ := set $seen . true -}}
{{- end -}}
{{- if and (eq .Values.payments.network "anvil") (not (or $usdc .Values.paidtool.token)) -}}
{{- fail "consoleApi.wallet.usdc (or paidtool.token) is required with consoleApi.wallet.enabled on anvil: the USDC token address" -}}
{{- end -}}
{{- end -}}
{{- if .Values.networkPolicy.enabled -}}
{{- $eg := .Values.networkPolicy.egress -}}
{{- $groups := list "postgres" -}}
{{- if include "agentgate.vault" $ -}}{{- $groups = append $groups "vault" -}}{{- $groups = append $groups "tokenProvider" -}}{{- end -}}
{{- if .Values.consoleApi.enabled -}}{{- $groups = append $groups "identityProvider" -}}{{- end -}}
{{- if include "agentgate.consoleWallet" $ -}}{{- $groups = append $groups "chainRpc" -}}{{- end -}}
{{- range $g := $groups -}}
{{- $rules := index $eg $g -}}
{{- if not $rules -}}
{{- fail (printf "networkPolicy.egress.%s is required with networkPolicy.enabled (else the gateway or console API cannot reach it)" $g) -}}
{{- end -}}
{{- range $rules -}}
{{- if not .ports -}}
{{- fail (printf "networkPolicy.egress.%s: every rule needs ports" $g) -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- if .Values.payments.enabled -}}
{{- if not (has .Values.payments.network (list "sim" "anvil" "base-sepolia" "base")) -}}
{{- fail "payments.network is required when payments.enabled: sim, anvil or base-sepolia (or base, with mainnet.allow)" -}}
{{- end -}}
{{- if and .Values.payments.paidtoolTools (not .Values.paidtool.enabled) -}}
{{- fail "payments.paidtoolTools needs paidtool.enabled" -}}
{{- end -}}
{{- if and (eq .Values.payments.network "sim") (not .Values.payments.chainQueryURL) (not .Values.paidtool.enabled) -}}
{{- fail "payments.network=sim needs payments.chainQueryURL or paidtool.enabled" -}}
{{- end -}}
{{- end -}}
{{- if include "agentgate.vault" . -}}
{{- $v := .Values.vault -}}
{{- range $k := list "url" "walletId" "walletAddress" "tokenUrl" "clientId" "audience" "existingSecret" -}}
{{- if not (index $v $k) -}}
{{- fail (printf "vault.%s is required with payments on %s (only QuorumVault signs on a chain)" $k $.Values.payments.network) -}}
{{- end -}}
{{- end -}}
{{- $_ := required "gateCred.existingSecret is required with payments on a chain (anvil, base-sepolia, base)" .Values.gateCred.existingSecret -}}
{{- $_ := required "gateCred.kid is required with payments on a chain (anvil, base-sepolia, base)" .Values.gateCred.kid -}}
{{- end -}}
{{- if and .Values.gateway.cedarEnforce (not .Values.gateway.cedarPolicies) -}}
{{- fail "gateway.cedarEnforce needs gateway.cedarPolicies" -}}
{{- end -}}
{{- if .Values.paidtool.enabled -}}
{{- $_ := required "paidtool.payTo is required when paidtool.enabled" .Values.paidtool.payTo -}}
{{- if and (has .Values.paidtool.network (list "base-sepolia" "base")) (not .Values.paidtool.facilitatorKey.existingSecret) -}}
{{- fail (printf "paidtool.network=%s needs paidtool.facilitatorKey.existingSecret" .Values.paidtool.network) -}}
{{- end -}}
{{- end -}}
{{- if or (hasKey .Values.gateway.config "listen") (hasKey .Values.gateway.config "database_url") -}}
{{- fail "gateway.config must not set listen or database_url (the chart sets them)" -}}
{{- end -}}
{{- end -}}

{{/* payments file content */}}
{{- define "agentgate.paymentsJSON" -}}
{{- $tools := dict -}}
{{- range $name, $url := .Values.payments.tools -}}
{{- $_ := set $tools $name $url -}}
{{- end -}}
{{- range $name := .Values.payments.paidtoolTools -}}
{{- $_ := set $tools $name (printf "%s/%s" (include "agentgate.paidtoolURL" $) $name) -}}
{{- end -}}
{{- $f := dict "network" .Values.payments.network "tools" $tools -}}
{{- if .Values.payments.maxTxUSD -}}
{{- $_ := set $f "max_tx_usd" (toString .Values.payments.maxTxUSD) -}}
{{- end -}}
{{- if eq .Values.payments.network "sim" -}}
{{- $_ := set $f "chain_query_url" (.Values.payments.chainQueryURL | default (include "agentgate.paidtoolURL" .)) -}}
{{- end -}}
{{- toPrettyJson $f -}}
{{- end -}}

{{- define "agentgate.dnsEgress" -}}
- to:
    - namespaceSelector:
        matchLabels: {kubernetes.io/metadata.name: kube-system}
      podSelector:
        matchLabels: {k8s-app: kube-dns}
  ports:
    - {port: 53, protocol: UDP}
    - {port: 53, protocol: TCP}
{{- end -}}

{{/* "true" when the console API reads Gate's wallet from the chain. */}}
{{- define "agentgate.consoleWallet" -}}
{{- if and .Values.consoleApi.enabled .Values.consoleApi.wallet .Values.consoleApi.wallet.enabled -}}true{{- end -}}
{{- end -}}
