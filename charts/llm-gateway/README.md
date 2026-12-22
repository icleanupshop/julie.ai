# llm-gateway

An OpenAI-compatible chat-completions gateway ([LiteLLM](https://github.com/BerriAI/litellm))
that runs in the cluster and calls either Amazon Bedrock through the **Converse API**
(default) or an Ollama server outside the cluster. Set `provider` to choose.

## Why it exists

Julie's agent speaks OpenAI chat-completions and expects tool calls as structured
`tool_calls`. The previous external endpoint and Bedrock Converse itself both return
Llama 3.3's tool calls as plain text, so Julie sent raw JSON to users and never ran
the tool.

Claude models on Bedrock return structured `toolUse` blocks through Converse, and
LiteLLM translates those to and from OpenAI `tool_calls` and `role: "tool"` messages.
So no code change is needed in Julie: it points at this gateway and asks for
`julie-default`.

```
Julie ──OpenAI chat/completions + tools──▶ llm-gateway (LiteLLM) ──Converse──▶ Bedrock eu.anthropic.claude-sonnet-5-5
```

## Choosing a provider

Both providers expose the same client model name (`julie-default`), so switching
needs no change to Julie.

| `provider` | Backend | Models from |
|---|---|---|
| `bedrock` (default) | Bedrock Converse, region `bedrock.region` | `bedrock.models` |
| `ollama` | Ollama `/api/chat` at `ollama.baseURL` (default `http://100.0.0.124:11434`, this workstation) | `ollama.models` (default `qwen3.5:9b`) |

```
# Bedrock
helm -n julie upgrade --install llm-gateway charts/llm-gateway -f charts/llm-gateway/values-k3s.yaml --wait
# Ollama on the workstation
helm -n julie upgrade --install llm-gateway charts/llm-gateway -f charts/llm-gateway/values-k3s.yaml \
  -f charts/llm-gateway/values-ollama.yaml --wait
```

Or use the helper script, which checks that Ollama and the model are reachable
from the gateway pod before switching, then runs a chat and a tool-call smoke test:

```
scripts/llm-provider.sh status
scripts/llm-provider.sh bedrock
scripts/llm-provider.sh ollama [--ollama-url http://<ip>:11434] [--model <tag>]
scripts/llm-provider.sh test
```

Ollama requirements:
- The Ollama server must listen on an address the cluster nodes can reach. By default it
  binds `127.0.0.1` only. On a systemd install, add a drop-in with
  `Environment="OLLAMA_HOST=0.0.0.0:11434"` (`sudo systemctl edit ollama`) and restart it.
  Ollama has no authentication, so allow port 11434 only from the cluster's subnet.
- Use a model with the `tools` capability (`ollama show <model>`); Julie depends on tool calls.
- If the workstation's IP changes, set `--set-string ollama.baseURL=http://<ip>:11434`.
- AWS credentials are not injected in this mode; the secret only needs `master-key`.

## Security
- AWS access uses a dedicated IAM user, `julie-llm-gateway`, whose only permission is
  invoking Claude Sonnet 5.5 through the EU inference profile
  (`deploy/aws/bedrock-gateway-policy.json`). Root credentials are never used in the cluster.
- The EU inference profile keeps inference in EU regions.
- Clients must send the gateway key (`master-key`) as a Bearer token. The admin UI is
  disabled, the Service is ClusterIP only, and the pod runs non-root without capabilities.
- The image is pinned by digest.

## Rollout
1. `deploy/aws/setup-llm-gateway-credentials.sh` creates the IAM user, its access key,
   the `llm-gateway-credentials` secret, and the `gateway-api-key` entry in `julie-credentials`.
2. `helm -n julie upgrade --install llm-gateway charts/llm-gateway -f charts/llm-gateway/values-k3s.yaml --wait`
3. Smoke-test a tool request against the Service: expect `tool_calls` in the response.
4. Switch Julie:
   ```
   helm -n julie upgrade julie charts/julie --reuse-values \
     --set-string model.id=julie-default \
     --set-string model.url=http://llm-gateway.julie.svc.cluster.local:4000/v1/chat/completions \
     --set-string credentials.apiKeyKey=gateway-api-key --wait
   ```

## Rollback
- Julie: `helm -n julie rollback julie <previous revision>` restores the old model URL and key name.
  The old `api-key` entry is left untouched.
- Gateway: `helm -n julie uninstall llm-gateway`. To remove AWS access too, delete the
  IAM user's access key and the user.
