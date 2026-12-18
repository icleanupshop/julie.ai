# Julie Web Search

`julie-web-search` is a stateless MCP service. Julie continues to talk to
`julie-mcp`, which discovers and forwards `web_search` when enabled. The tool
returns titles, URLs, and snippets; it does not fetch result pages.

Start a prompt with `Use web_search` or `Search the web` to explicitly require
web search. Julie accepts a final answer only after a successful search. If
the model replies without searching and a model step remains, Julie runs a
search itself and gives the results to the model to answer. If search cannot
be completed, Julie says so. A successful call can still return insufficient
evidence to verify a claim.

Look for `Julie tool turn` in the Julie application logs. It records model call
counts, tool names, and outcomes such as `not_called`, `unavailable`, `failed`,
or `succeeded`. It does not record prompts, tool arguments, results, or errors.

Search queries are forwarded to external search engines, even with a private
SearXNG instance. Do not include secrets or private information in queries.
Enable search only for trusted Julie callers.

## Deploy

1. Publish a Julie image that includes `/julie-web-search` and use the same
   image version for the search service and Julie gateway.
2. In the Julie namespace, create `web-search-mcp-auth` with key `token`
   for a randomly generated bearer token used by both MCP services.
3. Configure the provider:

   - **SearXNG:** Use an existing private instance with `search.formats` including
     `json`, or create a `searxng-auth` Secret with a random `secret` key and
     install `helm upgrade --install searxng charts/searxng -n julie --wait`.
     SearXNG needs DNS and HTTPS egress to its configured engines. The bundled
     chart allows ingress from the search release in the same namespace when
     the cluster enforces NetworkPolicy. No Brave API key is used.
   - **Brave:** Use the default `provider=brave`, create `web-search-credentials`
     with key `api-key`, and allow HTTPS egress to `api.search.brave.com`.

4. Install search using the release name `julie-web-search`, which
   matches the default Julie gateway endpoint:

   ```sh
   helm upgrade --install julie-web-search charts/web-search -n julie \
     --set-string image.repository="$IMAGE_REPOSITORY" \
       --set-string image.tag="$IMAGE_TAG" \
       --set provider=searxng --set-string searxng.url=http://searxng:8080 --wait
   ```

   For Brave, replace the provider and URL flags with `--set provider=brave`.

5. On the next Julie chart upgrade, keep your existing values and set
   `mcp.enabled=true` and `mcp.webSearch.enabled=true`. Keep the tool-capable
   model and the gateway's own MCP authentication configured. For a different
   Service name, port, or namespace, set `mcp.webSearch.endpoint` to its `/mcp`
   URL. When search is enabled, the gateway requires the remote to be reachable
   at startup. Set `mcp.imageTag` to upgrade just the gateway image without
   changing the Julie application image. `/healthz` checks the search process,
   not the selected upstream provider.
6. Ask Julie: “Search the web for the official Go release notes and cite the
   sources.” The answer should link to the Go release notes.

## Verify Without Kubernetes

The integration test drives Julie's tool loop with a mock model and exercises
both authenticated MCP hops with a local fake provider:

```sh
go test -v ./internal/websearch -run '^TestWebSearchThroughMCPGateway$'
```

To test a real SearXNG instance through both MCP hops, set `SEARXNG_URL` and run:

```sh
JULIE_TEST_LIVE_SEARCH=1 go test -count=1 -v ./internal/websearch \
   -run '^TestLiveSearXNGSearchThroughMCPGateway$'
```

To exercise the same route against Brave, set `BRAVE_SEARCH_API_KEY` in your
environment and opt in to one public search request:

```sh
JULIE_TEST_LIVE_SEARCH=1 go test -count=1 -v ./internal/websearch \
  -run '^TestLiveBraveSearchThroughMCPGateway$'
```