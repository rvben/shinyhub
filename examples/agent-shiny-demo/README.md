# Operations pulse: an agent-ready dashboard

This Python Shiny reference app uses synthetic operations metrics. The
dashboard, assistant tools and standalone report share `metrics.py`: metric
definitions, illustrative targets and deterministic comparisons. No data is
live and no incident causes can be inferred from these aggregates.

Run without any model credentials:

```bash
uv run --no-project --with-requirements examples/agent-shiny-demo/requirements.txt \
  shiny run examples/agent-shiny-demo/app.py
```

Try the reporting period selector and **Try a read-only agent tool**. The
browser tool returns the same target checks displayed by the app, with no
state changes. WebMCP exposes only the read tools. With chat configured,
try asking:

- Which metrics were above target last week?
- How did error rate change from last week to this week?
- Show last week.

For the last question, the approval card must appear before the period changes.
Decline it to keep the current view, or approve and use Undo to restore the
previous period. Each viewer has independent state. The only write changes
that viewer's display filter; no external systems are modified.

## Optional chat

Configure one of the existing backends using private app environment secrets:

- OpenAI: `OPENAI_API_KEY`.
- Bedrock: `SHINYHUB_AGENT_BEDROCK_MODEL_ID`, `AWS_REGION` and a workload
  identity authorized for `bedrock:InvokeModelWithResponseStream` on the model.
- AG-UI: `SHINYHUB_AGENT_AGUI_URL` (HTTPS) and optionally
  `SHINYHUB_AGENT_AGUI_TOKEN`. Configure the external agent with the same
  domain guidance in `app.py`.

AG-UI takes precedence, then Bedrock, then OpenAI. Credentials stay in the
app process. Without a backend the chat panel stays hidden.

## Reports and tests

```bash
python3 examples/agent-shiny-demo/metrics.py
make test-agent-reference
```

The first command prints the illustrative weekly report as JSON. It requires
no model, network or browser and can serve as the starting point for a
scheduled reporting job. It does not yet refresh data or send notifications.

Run `make test-browser-agent-reference` to exercise a real local Shiny session
using pinned dependencies (requires Playwright and Chrome). To repeat the check
through the ShinyHub proxy, start the app through ShinyHub:

```bash
shinyhub run examples/agent-shiny-demo --port 18765 --no-reload
# In a second terminal (requires Playwright and Chrome):
node scripts/agent-reference-browser-e2e.mjs http://127.0.0.1:18765/app/agent-shiny-demo/
```

See the [agent-assisted deployment guide](../../docs/agent-assisted-deployment.md)
for preparing a saved plan or private draft and promoting only after review.
