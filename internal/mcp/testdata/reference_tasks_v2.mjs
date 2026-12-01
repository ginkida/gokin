// Synthetic HTTP/stdio fixture with independent validation of both sides of the
// wire by the official Tasks extension. This is not its legacy-only receiver.
import { readFileSync } from 'node:fs';
import { createServer } from 'node:http';
import { join } from 'node:path';
import { pathToFileURL } from 'node:url';
import { createInterface } from 'node:readline';

const packageDir = join(process.env.GOKIN_MCP_REFERENCE_SDK, 'node_modules', '@modelcontextprotocol', 'ext-tasks');
const packageInfo = JSON.parse(readFileSync(join(packageDir, 'package.json'), 'utf8'));
// This package publishes import-only conditional exports, so a CJS
// require.resolve would reject its public core/v2 entry. Follow that declared
// import target rather than depending on a private bundle filename.
const tasks = await import(pathToFileURL(join(packageDir, packageInfo.exports['./core/v2'].import)));
const capabilities = { tools: {}, extensions: { 'io.modelcontextprotocol/tasks': {} } };
if (!tasks.hasTaskServerCapabilityV2(capabilities)) throw new Error('Invalid fixture capability');

const pending = new Map();
let calls = 0;
function base(task, status) {
    return { taskId: task.id, status, createdAt: task.created, lastUpdatedAt: task.created,
        ttlMs: null, pollIntervalMs: 100 };
}

const handleRequest = async (request, response) => {
    let message;
    try {
        if (request.method !== 'POST') throw new Error('Unexpected HTTP method');
        const chunks = [];
        for await (const chunk of request) chunks.push(chunk);
        message = JSON.parse(Buffer.concat(chunks).toString('utf8'));
        if (message.id === undefined) { response.writeHead(202); response.end(); return; }
        const params = message.params ?? {};
        if (request.headers['mcp-method'] !== message.method ||
            params._meta?.['io.modelcontextprotocol/protocolVersion'] !== '2026-07-28') {
            throw new Error('Missing per-request MCP framing');
        }
        let result;
        if (message.method === 'server/discover') {
            result = { resultType: 'complete', supportedVersions: ['2026-07-28'], capabilities };
        } else if (message.method === 'tools/list') {
            result = { resultType: 'complete', tools: [{ name: 'background', inputSchema: {
                type: 'object', properties: { mode: { type: 'string', enum: ['complete', 'cancel'] } }, required: ['mode']
            } }] };
        } else if (message.method === 'subscriptions/listen') {
            response.writeHead(200, { 'content-type': 'application/json' });
            response.end(JSON.stringify({ jsonrpc: '2.0', id: message.id, error: { code: -32601, message: 'Polling fixture' } }));
            return;
        } else {
            if (!tasks.hasTaskClientCapabilityV2(params)) throw new Error('Tasks not declared by requester');
            if (message.method === 'tools/call') {
                if (params.name !== 'background' || !['complete', 'cancel'].includes(params.arguments?.mode)) {
                    throw new Error('Unexpected fixture tool');
                }
                const task = { id: `reference-task-${++calls}`, created: new Date().toISOString(),
                    mode: params.arguments.mode, updates: 0, executions: 0, cancelRequested: false, cancelledPolls: 0 };
                pending.set(task.id, task);
                result = tasks.CreateTaskResultV2Schema.parse({ resultType: 'task', ...base(task, 'working') });
            } else {
                const schemas = { 'tasks/get': tasks.GetTaskRequestV2Schema,
                    'tasks/update': tasks.UpdateTaskRequestV2Schema, 'tasks/cancel': tasks.CancelTaskRequestV2Schema };
                const schema = schemas[message.method];
                if (!schema) throw new Error('Unexpected task method');
                schema.parse(message);
				if (process.argv[2] !== 'stdio' && request.headers['mcp-name'] !== params.taskId) {
					throw new Error('Task routing header does not identify the task');
				}
                const task = pending.get(params.taskId);
                if (!task) throw new Error('Unknown fixture task');
                if (message.method === 'tasks/cancel') {
                    task.cancelRequested = true;
                    result = tasks.CancelTaskResultV2Schema.parse({ resultType: 'complete' });
                } else if (message.method === 'tasks/update') {
                    const answer = params.inputResponses.approval;
                    if (task.mode !== 'complete' || task.updates !== 0 || answer?.action !== 'accept' || answer.content?.approved !== true) {
                        throw new Error('Unexpected or replayed task input');
                    }
                    task.updates++;
                    task.executions++;
                    result = tasks.UpdateTaskResultV2Schema.parse({ resultType: 'complete' });
                } else {
                    result = { resultType: 'complete', ...base(task, 'working') };
                    if (task.cancelRequested && ++task.cancelledPolls > 1) {
                        result.status = 'cancelled';
                    } else if (task.executions > 0) {
                        result.status = 'completed';
                        result.result = { resultType: 'complete', content: [{ type: 'text', text: JSON.stringify({
                            executions: task.executions, updates: task.updates, calls
                        }) }] };
                    } else if (task.mode === 'complete') {
                        result.status = 'input_required';
                        result.inputRequests = { approval: { method: 'elicitation/create', params: {
                            message: 'Reference task approval', requestedSchema: { type: 'object',
                                properties: { approved: { type: 'boolean' } }, required: ['approved'] }
                        } } };
                    }
                    result = tasks.GetTaskResultV2Schema.parse(result);
                }
            }
        }
        response.writeHead(200, { 'content-type': 'application/json' });
        response.end(JSON.stringify({ jsonrpc: '2.0', id: message.id, result }));
    } catch (error) {
        console.error(error);
        response.writeHead(200, { 'content-type': 'application/json' });
        response.end(JSON.stringify({ jsonrpc: '2.0', id: message?.id ?? null, error: { code: -32603, message: 'Reference schema validation failed' } }));
    }
};
if (process.argv[2] === 'stdio') {
    const lines = createInterface({ input: process.stdin, crlfDelay: Infinity });
    lines.on('line', line => {
        let method;
        try { method = JSON.parse(line).method; } catch { method = ''; }
        // Reuse the schema-validated receiver; framing headers are an HTTP
        // concern. The stdio transport itself carries exactly this JSON line.
        const request = { method: 'POST', headers: { 'mcp-method': method },
            async *[Symbol.asyncIterator]() { yield Buffer.from(line); } };
        void handleRequest(request, { writeHead() {}, end(body) {
            if (body !== undefined) process.stdout.write(body + '\n');
        } });
    });
} else {
    const server = createServer(handleRequest);
    server.listen(0, '127.0.0.1', () => process.stdout.write(`http://127.0.0.1:${server.address().port}/mcp\n`));
}
