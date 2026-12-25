# Gojent examples

Use Go 1.25.5 or newer. Start with a mock example to try Gojent without an
API key or a hosted model. The Google examples use the live Gemini API.

## Mock examples (no API key)

Run these commands from the repository root. Only the chatbot needs input;
the other programs use built-in prompts and exit on their own.

| Example | Command | What to expect |
| --- | --- | --- |
| [Simple agent](mock/simple_agent/) | `go run ./examples/mock/simple_agent` | Scripted replies and a model swap for the final prompt. |
| [Streaming agent](mock/streaming_agent/) | `go run ./examples/mock/streaming_agent` | Streamed reply text, finish reasons, and token counts. |
| [Tool agent](mock/tool_agent/) | `go run ./examples/mock/tool_agent` | Local calculator and weather examples, with tool calls shown in normal and streaming runs. |
| [Structured output](mock/structured_output/) | `go run ./examples/mock/structured_output` | A typed build summary from a scripted reply: `demo: 3 checks passed`. |
| [Context compaction](mock/compaction/) | `go run ./examples/mock/compaction` | Multi-turn sliding-window compaction with non-destructive checkpoints (`active` vs `raw` counts). |
| [Policy and approval](mock/policy_approval/) | `go run ./examples/mock/policy_approval` | A tool call approved by an operator, one denied by the operator, and one denied because no approver is set (fail closed). |
| [Mock chatbot](mock/chatbot/) | `go run ./examples/mock/chatbot` | An interactive chat with scripted, streamed replies. |

For either chatbot, type a message and press Enter. Type `exit` or `quit` to
leave. The [shared chatbot package](chatbot/) implements the chat loop; it
is not a standalone program.

## Google examples (API key required)

From the repository root, run `cd examples/google` first. This directory has
its own `go.mod`; run the commands below from there.

Set `GEMINI_API_KEY` in your shell, or use `GOOGLE_API_KEY` as a fallback. If
neither variable is set, the programs print a setup message and exit without
calling Gemini. The four non-interactive examples use built-in inputs.

| Example | Command | What to expect |
| --- | --- | --- |
| [Simple Gemini](google/simple_gemini/) | `go run ./simple_gemini` | A normal reply, a streamed reply, and token counts. |
| [Gemini tools](google/tool_gemini/) | `go run ./tool_gemini` | The model calls local weather and exchange-rate example tools, with the tool steps printed. |
| [Structured output](google/structured_output/) | `go run ./structured_output` | The generated fields of a typed RPG character sheet. |
| [Vision](google/vision_gemini/) | `go run ./vision_gemini` | A built-in image as input and an example tool that returns image data. No image file is needed. |
| [Gemini chatbot](google/chatbot/) | `go run ./chatbot` | An interactive chat with streamed Gemini replies. |
