#!/usr/bin/env bash
# check-chart: lint and render the Helm chart (deploy/helm/agentgate) on sim
# and on a chain (QuorumVault signs) and check what it renders:
#   - every env var name it sets is listed in .env.example (so the chart and
#     the code cannot drift apart: cmd/agentgate/envlist_test.go ties
#     .env.example to the code);
#   - payments on a chain set every AG_VAULT_* in .env.example and the Gate
#     credential key; payments on sim set none of them; neither sets a
#     retired local-key setting (AG_SIGNER, AG_WALLET_KEY*);
#   - the chart never renders a Secret;
#   - the defaults alone refuse to render (the database Secret is required);
#   - every other validation refuses its bad setting (must_fail cases).
# Needs helm. Run from anywhere: scripts/check-chart.sh
set -euo pipefail
cd "$(git rev-parse --show-toplevel)"
chart=deploy/helm/agentgate
tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT
fail=0
bad() { echo "check-chart: $*"; fail=1; }

listed=$(sed -n 's/^\([A-Z][A-Z0-9_]*\)=.*/\1/p' .env.example | sort -u)
envnames() { sed -n 's/^ *- {*name: \([A-Z][A-Z0-9_]*\)[,}]*.*/\1/p' "$1" | sort -u; }

for mode in sim vault; do
  helm lint --strict "$chart" -f "$chart/ci/$mode-values.yaml" >/dev/null || bad "helm lint ($mode) failed"
  helm template t "$chart" -f "$chart/ci/$mode-values.yaml" > "$tmp/$mode.yaml"
  n=$(envnames "$tmp/$mode.yaml" | wc -l | tr -d ' ')
  [ "$n" -gt 5 ] || bad "$mode: found only $n env names; the pattern no longer matches the templates"
  for v in $(envnames "$tmp/$mode.yaml"); do
    grep -qx "$v" <<<"$listed" || bad "$mode: env $v is not in .env.example"
  done
  if grep -q '^kind: Secret$' "$tmp/$mode.yaml"; then bad "$mode: the chart renders a Secret"; fi
  echo "check-chart: $mode: $n env names checked"
done

for v in $(grep -o '^AG_VAULT_[A-Z_]*' .env.example) AG_GATE_CRED_KEY_FILE AG_GATE_CRED_KID; do
  envnames "$tmp/vault.yaml" | grep -qx "$v" || bad "vault: $v is not set"
  if envnames "$tmp/sim.yaml" | grep -qx "$v"; then bad "sim: $v is set"; fi
done
for mode in sim vault; do
  if grep -q 'AG_SIGNER\|AG_WALLET_KEY' "$tmp/$mode.yaml"; then bad "$mode: renders a retired local-key setting"; fi
done

if helm template t "$chart" >/dev/null 2>&1; then bad "the defaults render without database.existingSecret"; fi

# The console API: rendered only when enabled (vault values), never on the
# default (sim values). It gets the Vault URL and the client certificate only:
# no key, CA, client secret or Gate credential key.
grep -q 'name: t-agentgate-console-api$' "$tmp/vault.yaml" || bad "vault: consoleApi.enabled renders no console-api objects"
for k in Deployment Service ConfigMap NetworkPolicy; do
  awk -v k="$k" '/^kind: /{kind=$2} /name: t-agentgate-console-api$/{if (kind==k) found=1} END{exit !found}' "$tmp/vault.yaml" ||
    bad "vault: no console-api $k"
done
if grep -q 'console-api' "$tmp/sim.yaml"; then bad "sim: renders console-api with consoleApi.enabled=false"; fi
helm template t "$chart" -f "$chart/ci/vault-values.yaml" --set consoleApi.readOnly=true | grep -q 'name: AG_CONSOLE_API_READ_ONLY, value: "true"' ||
  bad "consoleApi.readOnly=true does not set AG_CONSOLE_API_READ_ONLY"
capi=$(awk '/^kind: Deployment$/{d=1; buf=""} d{buf=buf"\n"$0} /^---$/{if (d && buf ~ /console-api/) print buf; d=0} END{if (d && buf ~ /console-api/) print buf}' "$tmp/vault.yaml")
for v in AG_CONSOLE_API_ISSUER AG_CONSOLE_API_AUDIENCE AG_CONSOLE_API_TENANTS AG_CONSOLE_API_ORIGINS AG_VAULT_URL AG_VAULT_CERT DATABASE_URL; do
  grep -q "name: $v" <<<"$capi" || bad "console-api: $v is not set"
done
for v in AG_VAULT_KEY AG_VAULT_CA AG_VAULT_CLIENT_SECRET_FILE AG_GATE_CRED AG_PAYMENTS tls.key client_secret AG_RPC_URL WALLET; do
  if grep -q "$v" <<<"$capi"; then bad "console-api: gets $v (consoleApi.wallet is off)"; fi
done
# consoleApi.wallet: the console API reads Gate's wallet over the chain RPC
# (from its Secret), with the chain RPC egress; off, it gets neither.
# doc <file> <kind> <name>: one rendered object.
doc() { awk -v k="$2" -v n="$3" '/^---$/{if (kind==k && named) print buf; buf=""; kind=""; named=0; next} {buf=buf"\n"$0} /^kind: /{kind=$2} $0 ~ "^  name: "n"$"{named=1} END{if (kind==k && named) print buf}' "$1"; }
helm template t "$chart" -f "$chart/ci/vault-values.yaml" --set consoleApi.wallet.enabled=true,paidtool.token=0x00000000000000000000000000000000000000aa,consoleApi.wallet.minGasETH=0.001,'consoleApi.wallet.tenants={acme}' > "$tmp/wallet.yaml" ||
  bad "consoleApi.wallet.enabled does not render"
wdep=$(doc "$tmp/wallet.yaml" Deployment t-agentgate-console-api)
for v in 'AG_CONSOLE_API_WALLET_NETWORK, value: "anvil"' 'AG_VAULT_WALLET_ADDRESS, value: "0x0000000000000000000000000000000000000001"' \
  'secretKeyRef: {name: "agentgate-rpc", key: "AG_RPC_URL"}' 'AG_CONSOLE_API_WALLET_USDC, value: "0x00000000000000000000000000000000000000aa"' \
  'AG_CONSOLE_API_WALLET_MIN_GAS_ETH, value: "0.001"' 'AG_CONSOLE_API_WALLET_TENANTS, value: "acme"'; do
  grep -qF "$v" <<<"$wdep" || bad "consoleApi.wallet: console-api lacks $v"
done
for v in AG_VAULT_KEY AG_VAULT_CA AG_VAULT_CLIENT_SECRET_FILE AG_GATE_CRED AG_PAYMENTS tls.key client_secret AG_FACILITATOR_KEY; do
  if grep -q "$v" <<<"$wdep"; then bad "consoleApi.wallet: console-api gets $v"; fi
done
doc "$tmp/wallet.yaml" NetworkPolicy t-agentgate-console-api | grep -q 'port: 8545' || bad "consoleApi.wallet: the console-api NetworkPolicy has no chain RPC egress"
if doc "$tmp/vault.yaml" NetworkPolicy t-agentgate-console-api | grep -q 'port: 8545'; then bad "console-api NetworkPolicy reaches the chain RPC with consoleApi.wallet off"; fi
helm template t "$chart" -f "$chart/ci/vault-values.yaml" --set consoleApi.wallet.enabled=true,consoleApi.wallet.usdc=0x00000000000000000000000000000000000000bb |
  grep -qF 'AG_CONSOLE_API_WALLET_USDC, value: "0x00000000000000000000000000000000000000bb"' || bad "consoleApi.wallet.usdc is not rendered"

# consoleApi.issuerCA and rolePrefix: the CA file is mounted read-only from
# its Secret or ConfigMap key and named by AG_CONSOLE_API_ISSUER_CA; the
# prefix is passed. Off by default: neither is set.
dep() { awk '/^kind: Deployment$/{d=1; buf=""} d{buf=buf"\n"$0} /^---$/{if (d && buf ~ /console-api/) print buf; d=0} END{if (d && buf ~ /console-api/) print buf}'; }
for src in secretName configMapName; do
  ca=$(helm template t "$chart" -f "$chart/ci/vault-values.yaml" --set consoleApi.issuerCA.$src=kc-ca,consoleApi.issuerCA.key=ca.crt,consoleApi.rolePrefix=console- | dep) ||
    bad "consoleApi.issuerCA.$src does not render"
  grep -qF 'AG_CONSOLE_API_ISSUER_CA, value: /etc/agentgate/issuer-ca/ca.crt}' <<<"$ca" || bad "issuerCA ($src): AG_CONSOLE_API_ISSUER_CA is not set"
  grep -qF '{name: issuer-ca, mountPath: /etc/agentgate/issuer-ca, readOnly: true}' <<<"$ca" || bad "issuerCA ($src): not mounted read-only"
  grep -qF -- '- {key: "ca.crt", path: "ca.crt"}' <<<"$ca" || bad "issuerCA ($src): not just its key"
  grep -qF 'AG_CONSOLE_API_ROLE_PREFIX, value: "console-"' <<<"$ca" || bad "consoleApi.rolePrefix is not passed"
done
grep -A3 'name: issuer-ca$' <<<"$(helm template t "$chart" -f "$chart/ci/vault-values.yaml" --set consoleApi.issuerCA.secretName=kc-ca,consoleApi.issuerCA.key=ca.crt)" |
  grep -q 'secretName: "kc-ca"' || bad "issuerCA.secretName: the volume is not that Secret"
grep -A3 'name: issuer-ca$' <<<"$(helm template t "$chart" -f "$chart/ci/vault-values.yaml" --set consoleApi.issuerCA.configMapName=kc-ca,consoleApi.issuerCA.key=ca.crt)" |
  grep -q 'name: "kc-ca"' || bad "issuerCA.configMapName: the volume is not that ConfigMap"
if grep -qE 'ISSUER_CA|ROLE_PREFIX|issuer-ca' "$tmp/vault.yaml"; then bad "the defaults set an issuer CA or a role prefix"; fi

# Each validation refuses a bad setting with its own message.
# must_fail <base: sim|vault> <expected message part> <helm args...>
must_fail() {
  local base=$1 want=$2; shift 2
  local out
  if out=$(helm template t "$chart" -f "$chart/ci/$base-values.yaml" "$@" 2>&1); then
    bad "renders, but should fail ($want): $*"
  elif ! grep -qF -- "$want" <<<"$out"; then
    bad "fails with the wrong message for $*: $(tail -n1 <<<"$out")"
  fi
}
must_fail vault "not both" --set chain.rpcUrl=http://anvil:8545
must_fail vault "chain.rpcUrl or chain.rpcUrlSecret.name is required" --set chain.rpcUrlSecret.name=
must_fail sim "chain.rpcUrl or chain.rpcUrlSecret.name is required" --set paidtool.network=anvil,payments.network=anvil
must_fail sim "differ" --set paidtool.network=anvil,chain.rpcUrl=http://anvil:8545
must_fail sim "networkPolicy.egress.postgres is required" --set networkPolicy.egress.postgres=null
must_fail vault "networkPolicy.egress.vault is required" --set networkPolicy.egress.vault=null
must_fail vault "networkPolicy.egress.tokenProvider is required" --set networkPolicy.egress.tokenProvider=null
printf 'networkPolicy:\n  egress:\n    vault: [{to: [{namespaceSelector: {}}]}]\n' > "$tmp/noports.yaml"
must_fail vault "every rule needs ports" -f "$tmp/noports.yaml"
must_fail sim "image.digest must be" --set image.digest=latest
must_fail vault "consoleApi.issuer is required" --set consoleApi.issuer=
must_fail vault "consoleApi.audience is required" --set consoleApi.audience=
must_fail vault "consoleApi.tenants is required" --set consoleApi.tenants=null
must_fail vault "consoleApi.origins" --set 'consoleApi.origins={*}'
must_fail vault "consoleApi.origins" --set 'consoleApi.origins={http://console.example.invalid}'
must_fail vault "consoleApi.origins" --set 'consoleApi.origins={http://localhost.evil.com}'
helm template t "$chart" -f "$chart/ci/vault-values.yaml" --set 'consoleApi.origins={http://localhost:5173}' >/dev/null ||
  bad "consoleApi.origins http://localhost:5173 does not render"
must_fail vault "networkPolicy.egress.identityProvider is required" --set networkPolicy.egress.identityProvider=null
must_fail vault "consoleApi.issuerCA.key must be a plain file name" --set consoleApi.issuerCA.secretName=kc-ca
must_fail vault "consoleApi.issuerCA.key must be a plain file name" --set consoleApi.issuerCA.secretName=kc-ca,consoleApi.issuerCA.key=../ca.crt
for k in . .. ..data .ca.crt; do # a Secret volume's own entries (..data) and hidden names
  must_fail vault "consoleApi.issuerCA.key must be a plain file name" --set consoleApi.issuerCA.secretName=kc-ca,consoleApi.issuerCA.key=$k
done
must_fail vault "set secretName or configMapName, not both" --set consoleApi.issuerCA.secretName=a,consoleApi.issuerCA.configMapName=b,consoleApi.issuerCA.key=ca.crt
must_fail vault "consoleApi.issuerCA.key is set without" --set consoleApi.issuerCA.key=ca.crt
must_fail vault "consoleApi.rolePrefix may not contain" --set 'consoleApi.rolePrefix=a b'
printf 'consoleApi:\n  rolePrefix: "console-\\n"\n' > "$tmp/nl.yaml"
must_fail vault "consoleApi.rolePrefix may not contain" -f "$tmp/nl.yaml"
must_fail vault "consoleApi.wallet.usdc (or paidtool.token) is required" --set consoleApi.wallet.enabled=true
must_fail vault "consoleApi.wallet.usdc must be a 0x address" --set consoleApi.wallet.enabled=true,consoleApi.wallet.usdc=usdc
must_fail vault "networkPolicy.egress.chainRpc is required" --set consoleApi.wallet.enabled=true,paidtool.token=0x00000000000000000000000000000000000000aa,networkPolicy.egress.chainRpc=null
must_fail vault "needs payments.enabled on anvil or base-sepolia" --set consoleApi.wallet.enabled=true,payments.enabled=false
must_fail vault "is not a key of consoleApi.tenants" --set consoleApi.wallet.enabled=true,paidtool.token=0x00000000000000000000000000000000000000aa,'consoleApi.wallet.tenants={initech}'
must_fail vault "is listed twice" --set consoleApi.wallet.enabled=true,paidtool.token=0x00000000000000000000000000000000000000aa,'consoleApi.wallet.tenants={acme,acme}'
# minUSD 0 (a number) turns the alert off: it must reach the binary, not fall back to its $1 default.
for flag in --set --set-string; do # the number 0 and the string "0"
  helm template t "$chart" -f "$chart/ci/vault-values.yaml" --set consoleApi.wallet.enabled=true,paidtool.token=0x00000000000000000000000000000000000000aa "$flag" consoleApi.wallet.minUSD=0 |
    grep -qF 'AG_CONSOLE_API_WALLET_MIN_USD, value: "0"}' || bad "consoleApi.wallet.minUSD=0 ($flag) does not render AG_CONSOLE_API_WALLET_MIN_USD=0"
done
helm template t "$chart" -f "$chart/ci/vault-values.yaml" --set consoleApi.wallet.enabled=true,paidtool.token=0x00000000000000000000000000000000000000aa,consoleApi.wallet.minGasETH=0,consoleApi.wallet.ttl=10s > "$tmp/wallet0.yaml"
grep -qF 'AG_CONSOLE_API_WALLET_MIN_GAS_ETH, value: "0"}' "$tmp/wallet0.yaml" || bad "consoleApi.wallet.minGasETH=0 is not rendered"
grep -qF 'AG_CONSOLE_API_WALLET_TTL, value: "10s"}' "$tmp/wallet0.yaml" || bad "consoleApi.wallet.ttl is not rendered"
# Left empty (the default), none of the three is set: the binary's defaults apply.
helm template t "$chart" -f "$chart/ci/vault-values.yaml" --set consoleApi.wallet.enabled=true,paidtool.token=0x00000000000000000000000000000000000000aa |
  grep -qE 'AG_CONSOLE_API_WALLET_(TTL|MIN_USD|MIN_GAS_ETH)' && bad "empty consoleApi.wallet ttl/minUSD/minGasETH are rendered"
# Without tenants the wallet is on but no tenant sees it: no AG_CONSOLE_API_WALLET_TENANTS.
helm template t "$chart" -f "$chart/ci/vault-values.yaml" --set consoleApi.wallet.enabled=true,paidtool.token=0x00000000000000000000000000000000000000aa |
  grep -q AG_CONSOLE_API_WALLET_TENANTS && bad "consoleApi.wallet.tenants empty still sets AG_CONSOLE_API_WALLET_TENANTS"
# Payments on a chain without the Vault settings: there is no other signer.
must_fail sim "vault.url is required with payments on anvil" --set payments.network=anvil,paidtool.network=anvil,chain.rpcUrl=http://anvil:8545,networkPolicy.enabled=false
must_fail sim "gateCred.existingSecret is required" --set networkPolicy.enabled=false,payments.network=base-sepolia,payments.paidtoolTools=null,chain.rpcUrl=http://rpc,vault.url=u,vault.walletId=w,vault.walletAddress=a,vault.tokenUrl=t,vault.clientId=c,vault.audience=q,vault.existingSecret=s
must_fail vault "vault.audience is required" --set vault.audience=
# An old deployment's signer values stop the render, never pick another signer.
must_fail vault "signer was removed" --set signer=wallet
must_fail sim "wallet was removed" --set wallet.existingSecret=agentgate-wallet
must_fail sim "must end in .cedar" --set gateway.cedarPolicies.policy=x
must_fail vault "paidtool.fund needs paidtool.fundAddress" --set paidtool.fund=5
# sim in k8s cannot be funded: the gateway's sim key is ephemeral.
must_fail sim "sim payments are not payable in Kubernetes" --set paidtool.fund=5,paidtool.fundAddress=0x70997970C51812dc3A010C7d01b50e0d17dc79C8
must_fail sim "sim payments are not payable in Kubernetes" --set paidtool.fundAddress=0x70997970C51812dc3A010C7d01b50e0d17dc79C8
must_fail sim "paidtool.token is for paidtool.network=anvil only" --set paidtool.token=0x00000000000000000000000000000000000000aa
must_fail vault "paidtool.token must be a 0x address" --set paidtool.token=usdc
must_fail vault "gateCred.key must be a plain file name" --set gateCred.key=../k

# The settings that pass: the literal RPC URL, and the image by digest.
lit=$(helm template t "$chart" -f "$chart/ci/vault-values.yaml" --set chain.rpcUrlSecret.name=,chain.rpcUrl=http://anvil.qv.svc:8545) ||
  bad "vault with a literal chain.rpcUrl does not render"
grep -q 'name: AG_RPC_URL, value: "http://anvil.qv.svc:8545"' <<<"$lit" || bad "literal chain.rpcUrl is not rendered"
tok=0x00000000000000000000000000000000000000aa
withtok=$(helm template t "$chart" -f "$chart/ci/vault-values.yaml" --set paidtool.token=$tok) || bad "paidtool.token does not render"
grep -q -- "- --token=$tok" <<<"$withtok" || bad "paidtool.token is not passed as --token"
# The Gate credential init container runs this chart's own image, not another one.
grep -A3 'name: gate-cred$' "$tmp/vault.yaml" | grep -q 'image: "agentgate:' || bad "the gate-cred init container does not use the agentgate image"
d=sha256:$(printf '%064d' 0)
helm template t "$chart" -f "$chart/ci/sim-values.yaml" --set image.digest=$d | grep -q "image: \"agentgate@$d\"" ||
  bad "image.digest is not rendered as repository@digest"

[ $fail -eq 0 ] && echo "check-chart: ok"
exit $fail
