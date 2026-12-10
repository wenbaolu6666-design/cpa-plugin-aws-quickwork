# Changelog

## 0.3.6-test.model-capabilities.1

- Rebuilt the caller tool bridge for normal Codex model use: compact tool definitions, JSON-aware tag parsing, strict object arguments, custom tools, `allowed_tools`, parallel calls, and no silent `{}` fallback for malformed calls.
- Tool-enabled streams now emit safe prose incrementally without leaking `<client_tool_call>` tags, preserve upstream finish reasons, and always emit final usage for CPA Responses translation.
- Conversation reuse now isolates by account, model, session headers, and prompt cache key; records completed assistant turns; avoids resending full instructions on reused threads; and preserves mid-conversation developer messages in order.
- The 63 KB frame limiter now protects caller instructions and tool definitions, trims history only, treats attachments as a transport channel, and no longer requires an 8 KB prompt before attachment upload.
- Frame budgeting now measures the actual Base64-wrapped WebSocket event, conversation eviction never removes active sessions, and unkeyed requests disable reuse instead of risking cross-session collisions.
- Native tool events now separate parallel call IDs, preserve prefixed tool names, ignore null placeholders, and process usage/errors packed after completion events in the same frame.
- Request-level `reasoning_effort` and `response_format` are forwarded, model metadata now advertises text-only 1M-context chat capability, and the RPC ceiling is raised to 16 MiB for CPA's duplicated/base64 request payloads.
- Added regression coverage for nested tags, malformed arguments, custom/allowed tools, streaming tag suppression, native tool progress, session isolation/reuse, protected oversized frames, finish reasons, and control frames.
