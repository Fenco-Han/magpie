# Accio

Accio Work is Alibaba.com's desktop agent. It takes one origin for its model
catalog (`POST /api/llm/config/v2`), sub-agent routing policy
(`/api/llm/subAgent/routing`) and inference
(`/api/adk/llm/generateContent?sg_k=…`).

`magpie accio` writes that origin into Accio's own
`~/.accio/settings.jsonc`, as `dev.environment: "pre"` and
`dev.preGatewayBaseUrl`. Accio accepts an origin there, but no path, so the
facade listens on a loopback port of its own (3426 by default), not under
magpie's gateway. Once configured, Accio is opened normally; no environment
injection or special launcher is needed.

## Responsibilities and sources of truth

| Part | Responsibility | Source |
| --- | --- | --- |
| The facade | Answers the three paths above at its root; proxies everything else to Accio's real gateway, so sign-in, uploads and the app's other tools keep working. Loopback only: it holds no key and spends magpie's models. | [`accio.go`](../../internal/accio/accio.go), [`serve.go`](../../internal/accio/serve.go), [`accio_gateway.go`](../../internal/gateway/accio_gateway.go) |
| Its port | `settings.AccioPort`; 0 means 3426. If that port is taken, `accio.Listen` chooses a free one and saves it before the origin is offered. The serving gateway starts the listener and follows changes through `followSavedAddr`/`AccioRelisten`. | [`serve.go`](../../internal/accio/serve.go), [`accio_gateway.go`](../../internal/gateway/accio_gateway.go) |
| Persistent wiring | Saves Accio's original `dev.environment` and `dev.preGatewayBaseUrl` as raw JSON in magpie's `accio-wiring.json`, then edits Accio's JSONC without losing comments or unrelated settings. Reconnecting changes only the origin; disconnecting restores only values still holding magpie's. An unreadable or malformed settings file is refused, never replaced. | [`wiring.go`](../../internal/accio/wiring.go), [`accio_cli.go`](../../internal/cli/accio_cli.go) |
| The catalog | The vendor's own model entries are kept but marked `visible: false`, because Accio's parser drops a provider with no models. Their `isDefault` is cleared too. The default Accio falls back to (a conversation naming no model) is `settings.AccioModel` when set (`magpie accio model <id>`), else magpie's model with the vendor's default name, else the first model that answers a turn. This matters: a weak or out-of-credit default breaks an agent's tool calls halfway through a task. Every model `provider.CatalogFor("accio")` shows is published once, in a group named for the provider that runs it (`servedBy`, `servedByID`), so the menu groups DeepSeek's models, WorkBuddy AI's and agnes's apart; the vendor's own group keeps its models, all hidden. The app's menu draws every group it is given, so a model in two groups shows twice. A `magpie` group stands in only when magpie's models have no provider to name. Each model's name leads with the provider that runs it (`DeepSeek · V4-Pro`), the app's chat menu having no icon field and no provider logo map to draw: a name already beginning with the provider's keeps it once. The multiple the menu shows beside a model is 1: the app derives one from `usageLevel` when none is sent (level 0 reads as ×0.5, a discount magpie never gave), and a magpie model is billed by its own provider, not in Accio's credits. Model codes are stable hashes (`1Nexus-magpie-…`). Each entry says who runs it (`servedBy`: the provider's own name, or `magpie group` for a routing group of magpie's), in the description the menu shows under the model as well as in its usage line, so two models of one name can be told apart. The catalog version and ETag change with them. | `catalog`, `addModels`, `catalogVersion` |
| Sub-agent routing | The vendor's policy plus a highest-priority rule: every sub-agent of a magpie model inherits its parent. Vendor rules remain for native parents. | `routing` |
| Tool arguments | Accio runs tool calls itself, so the facade only has to hand them over intact: a call goes out on the frame that ends the turn, a repeated call is held once as its latest (longest) form, and a call wrapped whole inside one `input` string is unwrapped. Accio sends its tools with no parameter schema, so a model that doesn't know them invents the arguments; the facade fills in the schema from Accio's own definitions (`schemas.go`) for a tool that arrives bare. A call to the `skill` tool naming one of the app's sub-agents (the dispatch card's `alibaba-chat-and-analysis`) is rewritten into the `sessions_spawn` that runs it; a real skill's call is left alone. | `accioFrames`, `unwrapInput`, `pickedSchema`, `schemas.go`, `rewriteSkillToSpawn` |
| The request | Accio's body is snake_case (its proto's JSON names: `system_instruction`, `generation_config`, `function_call`, `function_response`). Each is renamed on the way through, or the field is silently dropped — a dropped `function_response` means the model never sees a tool's result and asks again until the app's archive refuses the replay. Fields nested in `generationConfig` (max output tokens, temperature, thinking) are carried too. A deferred-tools reminder is removed, and a call already repeated twice gets a note to stop. | `aliasKeys`, `geminiParts`, `generationConfig`, `stripDeferReminders`, `repeatedCalls` |
| Inference | A magpie model is translated to Gemini's `streamGenerateContent` on magpie's `/v1beta` route (`argsJson` → `args`, `responseJson` → `response`, `parametersJson` → `parameters`, reasoning → `thinkingConfig`), and its SSE back to Accio frames, with tool arguments stringified again. A vendor model is proxied unchanged. Failures are one error frame whose code is the HTTP status Accio's UI understands. A refusal that isn't the request's (402, 403, 429, 5xx: no credit, no access, a rate limit, a vendor's service down) is answered by magpie's routing: the routing groups the refused model is in are asked first, member by member as magpie routes a group, and then the model set for Accio — so a task isn't left half done over one provider's balance or a bad minute. A call still naming the stand-in published for the vendor's default goes straight to that model. | [`inference.go`](../../internal/accio/inference.go), `fallbackModel`, `vendorStandInCode` |
| Feature flags | Accio decides whether a tool's schema is sent from `DEFERRED_TOOL`, and asks `/api/tool/featureFlag/evaluate`. The facade answers that one flag off so every tool carries its schema; the other values pass through as the gateway gave them. | [`flags.go`](../../internal/accio/flags.go) |
| Its row | Accio is an agent magpie wires, as T3 Code is: one `provider` field (magpie or nothing), whose connect writes the origin and whose disconnect restores what it replaced; `Check` says when something else rewrote it, a relay in front of the facade counting as magpie. It has no model field — the model is picked in Accio's menu. | [`agent/accio.go`](../../internal/agent/accio.go) |
| Who the turns are | The facade's calls say `magpie-accio`, so Usage and Routing count them as Accio's, drawn with its mark. | `agent.accioAgent`'s `UA`, [`agents.go`](../../internal/agent/agents.go) |

## Constraints

- A frame is Accio's only when it holds two of `content`, `turnComplete`,
  `finishReason` and `usageMetadata`: a delta carries `turnComplete: false`
  beside its content, or the app treats it as gateway passthrough.
- A `functionCall` must never ride a `turnComplete: false` frame: Accio
  reads that as a call whose arguments are still arriving, drops it, and its
  recovery then has no call to run, so a task stops halfway with the tool
  never invoked. The facade holds tool calls and sends them on the frame
  that ends the turn.
- Accio keeps a model of its own named `auto` (自动), its fallback when
  nothing else fits, and sends `auto` as the model. The facade answers it
  with the model set for Accio; passed through, the turn would run on the
  vendor's own models.
- Accio splits the model and method at the last colon of the path, so a
  magpie model whose id holds one (an Ollama tag) can't be served through
  it; the request gets an error frame saying so.
- The facade answers loopback alone and is not exposed by LAN sharing.
- `MAGPIE_ACCIO_UPSTREAM` points the proxy at another gateway (a test's).
- `MAGPIE_ACCIO_DUMP=/path` appends every tool schema sent, every tool call
  answered, and a shape of each request (its top-level fields, message
  count, whether a tool result is among them) to that file: tool names,
  schemas and sizes only, never a message's text. A diagnosis of why a tool
  ran with the arguments it did, or why it saw no result.

## Verification

`go test ./internal/accio/` covers catalog merging and hiding, routing,
request/stream translation (camelCase and snake_case bodies, tool calls on
the last frame, growing and repeated arguments, schemas filled from the
app's own definitions, the skill-to-spawn rewrite), gzip bodies, loopback
access, port selection, the flag rewrite and safe settings restore. `TestAccioFacadeHasItsOwnOrigin` in `internal/gateway`
starts the real listener. `TestEveryClientHasNameAndIcon` holds Accio's logo
to its asset.

A live check: `magpie accio`, restart Accio normally, then its model menu
should show magpie's models and no vendor model. `magpie accio off` restores
the two settings.
