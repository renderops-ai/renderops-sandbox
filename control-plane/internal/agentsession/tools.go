package agentsession

import "strings"

// Spawn's own tools for the agent, served inside the guest by a small MCP
// stdio server (tools.mjs, written by setupScript). Claude Code is started
// with --mcp-config pointing only at it and --strict-mcp-config, so a
// repository's .mcp.json can't add servers; claudeSettings allows the tools
// (a headless turn with --permission-prompts none denies anything that
// would ask). No credential is involved: a tool's effect is read from the
// journal (ask_user) by the decoder, never sent from the guest.
//
// Checked against Claude Code 2.1.296: the server connects, the tool is
// listed as mcp__spawn__ask_user, and a repository's .mcp.json is ignored.

// askUserTool is ask_user as Claude Code names it (mcp__<server>__<tool>).
const askUserTool = "mcp__spawn__ask_user"

const (
	maxQuestionBytes = 2000
	maxQuestionOpts  = 4
	maxOptionBytes   = 120
)

// toolServer is the guest's MCP server: newline-delimited JSON-RPC 2.0 on
// stdio, no dependencies (the guest has Node). ask_user only acknowledges:
// the decoder turns the call into a question event, and the tool's answer
// tells the agent to end its turn so the user's reply starts the next one.
const toolServer = `// spawn's tools for the agent (written by the runner; see agentsession/tools.go).
import { createInterface } from 'node:readline';

const send = (message) => process.stdout.write(JSON.stringify(message) + '\n');
const TOOLS = [
	{
		name: 'ask_user',
		description:
			'Ask the user a question they answer by clicking one of 2 to 4 short options (they can also type their own answer). ' +
			'Use it when a wrong guess would waste a lot of work or be hard to undo, not for routine choices. ' +
			'After calling it, end your turn with a one-line message: the user\'s answer arrives as their next message.',
		inputSchema: {
			type: 'object',
			properties: {
				question: { type: 'string', description: 'The question, in one or two sentences.' },
				options: {
					type: 'array',
					items: { type: 'string', description: 'A short answer the user can click, under 80 characters.' },
					minItems: 2,
					maxItems: 4
				}
			},
			required: ['question', 'options']
		}
	}
];

for await (const line of createInterface({ input: process.stdin })) {
	if (!line.trim()) continue;
	let msg;
	try {
		msg = JSON.parse(line);
	} catch {
		continue;
	}
	if (msg.method === 'initialize') {
		send({
			jsonrpc: '2.0',
			id: msg.id,
			result: {
				protocolVersion: msg.params?.protocolVersion ?? '2025-06-18',
				capabilities: { tools: {} },
				serverInfo: { name: 'spawn', version: '1' }
			}
		});
	} else if (msg.method === 'tools/list') {
		send({ jsonrpc: '2.0', id: msg.id, result: { tools: TOOLS } });
	} else if (msg.method === 'tools/call' && msg.params?.name === 'ask_user') {
		const { question, options } = msg.params.arguments ?? {};
		const ok = typeof question === 'string' && question.trim() && Array.isArray(options) && options.length >= 2;
		send({
			jsonrpc: '2.0',
			id: msg.id,
			result: ok
				? { content: [{ type: 'text', text: 'The question is shown to the user with your options. End your turn now with one short line; their answer arrives as their next message.' }] }
				: { content: [{ type: 'text', text: 'ask_user needs a question and 2 to 4 options.' }], isError: true }
		});
	} else if (msg.id !== undefined) {
		send({ jsonrpc: '2.0', id: msg.id, error: { code: -32601, message: 'Method not found' } });
	}
}
`

// mcpConfig points Claude Code at the tool server (--mcp-config).
func mcpConfig(p guestPaths) string {
	return `{"mcpServers":{"spawn":{"type":"stdio","command":"node","args":[` + jsonString(p.Base+"/tools.mjs") + `]}}}` + "\n"
}

// jsonString quotes s as a JSON string (paths here are plain ASCII).
func jsonString(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}

// question turns a successful ask_user call into a question event: the
// question and its options, cleaned and bounded. Nil when there's nothing to
// ask.
func question(in toolInput) *Event {
	text := strings.TrimSpace(clean(in.Question, maxQuestionBytes))
	if text == "" {
		return nil
	}
	options := make([]any, 0, maxQuestionOpts)
	seen := map[string]bool{}
	for _, o := range in.Options {
		o = strings.TrimSpace(clean(strings.ReplaceAll(o, "\n", " "), maxOptionBytes))
		if o == "" || seen[o] {
			continue
		}
		seen[o] = true
		options = append(options, o)
		if len(options) == maxQuestionOpts {
			break
		}
	}
	return &Event{Type: "question", Actor: "agent", Payload: map[string]any{"text": text, "options": options}}
}
