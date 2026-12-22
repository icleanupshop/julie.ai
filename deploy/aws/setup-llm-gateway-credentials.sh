#!/usr/bin/env bash
# Creates a Bedrock-only IAM user for the in-cluster LLM gateway and stores its
# credentials, plus a generated gateway API key, as Kubernetes secrets.
# Secrets are piped straight into kubectl and never printed.
set -euo pipefail

USER_NAME=${USER_NAME:-julie-llm-gateway}
NAMESPACE=${NAMESPACE:-julie}
POLICY_FILE=$(dirname "$0")/bedrock-gateway-policy.json
export AWS_PAGER=""

if kubectl -n "$NAMESPACE" get secret llm-gateway-credentials >/dev/null 2>&1; then
  echo "secret llm-gateway-credentials already exists; refusing to overwrite" >&2
  exit 1
fi

aws iam create-user --user-name "$USER_NAME" --tags Key=purpose,Value=julie-llm-gateway >/dev/null
ACCOUNT_ID=$(aws sts get-caller-identity --query Account --output text)
aws iam put-user-policy --user-name "$USER_NAME" --policy-name bedrock-invoke-claude-sonnet-eu \
  --policy-document "$(sed "s/ACCOUNT_ID/$ACCOUNT_ID/g" "$POLICY_FILE")"

read -r ACCESS_KEY_ID SECRET_ACCESS_KEY < <(aws iam create-access-key --user-name "$USER_NAME" \
  --query 'AccessKey.[AccessKeyId,SecretAccessKey]' --output text)
MASTER_KEY="sk-$(openssl rand -hex 24)"

kubectl -n "$NAMESPACE" create secret generic llm-gateway-credentials \
  --from-literal=aws-access-key-id="$ACCESS_KEY_ID" \
  --from-literal=aws-secret-access-key="$SECRET_ACCESS_KEY" \
  --from-literal=master-key="$MASTER_KEY"

# Give Julie the gateway key under a NEW key name, leaving the existing
# api-key (used by the old endpoint) untouched for rollback.
kubectl -n "$NAMESPACE" patch secret julie-credentials --type merge \
  -p "{\"stringData\":{\"gateway-api-key\":\"$MASTER_KEY\"}}"

echo "created IAM user $USER_NAME (access key ${ACCESS_KEY_ID:0:8}...) and secrets in $NAMESPACE"
