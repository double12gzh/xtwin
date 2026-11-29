# L2 Example: Zero-Dependency MCP Server (`mcp-notes-server`)

This example demonstrates XTwin's **native MCP Client runtime** (with zero Python or Go third-party packages).

## 1. Register in Your Workspace `config.yaml`

```yaml
mcp_servers:
  - name: notes
    transport: stdio
    command:
      - python3
      - /absolute/path/to/xtwin/examples/plugins/mcp-notes-server/server.py
    env:
      XTWIN_NOTES_FILE: /tmp/xtwin_notes.json
```

## 2. Inspect, Probe, and Call Tools Directly

```bash
# Live MCP connectivity check in doctor
xtwin doctor --workspace ./my-twin

# List all discovered tools across MCP servers
xtwin mcp list --workspace ./my-twin

# Invoke tools directly
xtwin mcp call --workspace ./my-twin --tool notes__add_note --args '{"title":"Launch","content":"Ship XTwin v0.2"}'
xtwin mcp call --workspace ./my-twin --tool notes__list_notes --args '{}'
```

## 3. Automatic Multi-Turn Tool Calling

When `executor.type: openai` is enabled, XTwin automatically exposes `notes__add_note` and `notes__list_notes` to your model (OpenAI / DeepSeek / Ollama / vLLM / LiteLLM / AIHelms) and executes multi-turn tool calls transparently.
