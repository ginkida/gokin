// Opt-in compatibility fixture. Dependencies live outside the Go repository;
// GOKIN_MCP_REFERENCE_SDK points to an npm prefix with the official v2 SDK.
const { createRequire } = require('node:module');
const { join } = require('node:path');
const { createServer } = require('node:http');
const sdk = createRequire(join(process.env.GOKIN_MCP_REFERENCE_SDK, 'package.json'));
const { McpServer, inputRequired, acceptedContent, createMcpHandler } = sdk('@modelcontextprotocol/server');
const { serveStdio } = sdk('@modelcontextprotocol/server/stdio');
const z = sdk('zod/v4');

let executions = 0;
const token = '\x00 SDK opaque state / 世界 =\n';
const profile = z.object({
    displayName: z.string().min(1),
    approved: z.boolean(),
    tags: z.array(z.enum(['alpha', 'beta'])).min(1).max(2)
});
function factory() {
    const server = new McpServer({ name: 'gokin-reference-sdk-v2', version: '1' });
    server.registerTool('collect-profile', {
        description: 'Synthetic reference SDK compatibility check',
        inputSchema: z.object({ seed: z.string().meta({ 'x-mcp-header': 'Seed' }) })
    }, async ({ seed }, ctx) => {
        const answer = acceptedContent(ctx.mcpReq.inputResponses, 'profile', profile);
        if (!answer) {
            return inputRequired({
                inputRequests: { profile: inputRequired.elicit({ message: 'Reference profile', requestedSchema: profile }) },
                requestState: token
            });
        }
        if (ctx.mcpReq.requestState() !== token) throw new Error('Continuation token changed');
        executions++;
        return { content: [{ type: 'text', text: JSON.stringify({ ...answer, seed, executions }) }] };
    });
    return server;
}

if (process.argv[2] !== 'http') {
    serveStdio(factory);
} else {
    const handle = createMcpHandler(factory);
    const server = createServer(async (incoming, outgoing) => {
        const controller = new AbortController();
        outgoing.on('close', () => controller.abort());
        try {
            const chunks = [];
            for await (const chunk of incoming) chunks.push(chunk);
            const options = { method: incoming.method, headers: incoming.headers, signal: controller.signal };
            if (incoming.method !== 'GET' && incoming.method !== 'HEAD') options.body = Buffer.concat(chunks);
            const response = await handle.fetch(new Request(`http://${incoming.headers.host}${incoming.url}`, options));
            outgoing.writeHead(response.status, Object.fromEntries(response.headers));
            if (response.body) {
                for await (const chunk of response.body) outgoing.write(chunk);
            }
            outgoing.end();
        } catch (error) {
            if (!controller.signal.aborted) {
                console.error(error);
                if (!outgoing.headersSent) outgoing.writeHead(500);
                outgoing.end();
            }
        }
    });
    server.listen(0, '127.0.0.1', () => {
        process.stdout.write(`http://127.0.0.1:${server.address().port}/mcp\n`);
    });
}
