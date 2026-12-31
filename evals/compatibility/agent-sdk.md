# Official Agent SDK acceptance

Initially verified on 2026-11-16 with **0.3.325**. The current suite has **153
process scenarios** for `@anthropic-ai/claude-agent-sdk` **0.3.328**.
These tests cover selected model, tool, hook and MCP
interoperability. Complete SDK, IDE and live-model acceptance remain open.

The official client launches the native Gokin executable with its default process
transport. The test does not rewrite the SDK's arguments or replace its transport.
It supplies an isolated config and a loopback HTTP model fixture through normal
SDK `extraArgs`. Child state lives outside the repository. Credential variables
are removed from the child environment; the fixture asserts a synthetic key.
The child binary itself is built with Go's race detector.

Reproduce without an actual model account:

```sh
npm install --prefix /private/tmp/gokin-agent-sdk-reference \
  --cache /private/tmp/gokin-agent-sdk-npm-cache \
  --omit=optional --ignore-scripts --no-audit --no-fund \
  @anthropic-ai/claude-agent-sdk@0.3.328
GOKIN_AGENT_SDK_REFERENCE=/private/tmp/gokin-agent-sdk-reference \
  go test -race ./cmd/gokin -run '^TestOfficialAgentSDKTextCompatibility$' \
  -count=1 -v -timeout 8m
```

Ordinary Go tests skip this opt-in suite and require no npm or model account.
The tests in `cmd/gokin/testdata/reference_agent_sdk.mjs` assert:

- One text prompt, one model request and one successful result.
- Two sequential prompts/results, with one initialization and stable session ID.
- An API authentication error yields an error result with no model retry. The
  official SDK then raises its returned-error-result exception, preserving the
  original API 401 cause; the test rejects unrelated errors and timeouts.
- SDK interrupt cancels a pending model request; a second prompt succeeds in the
  same process and session.
- Three same-name reads retain their original call IDs: two read real fixture
  files and the third reports a missing-file error.
- `includePartialMessages` receives SDK block events for model text and tools.
- Missing provider call IDs are assigned once and agree between SDK events,
  results and the next model request.

`--verbose --output-format stream-json` selects SDK model/history envelopes. The SDK's
stream-json input/output plus verbose flags imply headless operation, matching
its actual invocation without adding `--print`. Output contains `system/init`,
assistant text/tool-use, user tool-result and terminal SDK results, while the original native terminal
result remains under `gokin`. Usage is per turn and estimated cost accumulates
across text turns in the query. Effective tool ceilings constrain init metadata.
Without `--verbose`, existing native JSONL progress remains unchanged.

Required remaining work:

- Low-latency text deltas with safe cross-chunk redaction and incremental tool
  argument JSON (current block events arrive at model-round completion).
- Broader `updatedPermissions` destinations, mixed updates, rule replacement,
  and removal of `ask` and `deny` rules.
- Remaining SDK hook events/output fields, async hook results and lifecycle owner
  integration; advanced embedded MCP settings, controls and reverse interactions.
- Startup-failure envelopes and new user-message UUID/acknowledgement APIs.
- Broader resume variants, fork, session reset and concurrent SDK control
  acceptance, plus standalone transcript readers and editors.
- Full model-call coverage and API-only timing across all auxiliary paths.
- Native session-identifier compatibility.
- External SDK/IDE hosts and live model/tool tasks.

Model/conversation events now drive the SDK presenter directly. It retains call
identity and parent attribution instead of deriving events from UI tool names.
Text stream deltas are buffered until model-round completion to redact secrets
that span provider chunks. Image base64 remains binary payload, not secret text.
The SDK tests also cover nested foreground transcripts and interruption of a
foreground subagent. A partial reply is saved with its streamed UUID and
`aborted: true`. When `Task` resumes the subagent in the same session after a
restart, the provider sees that text, and SDK frames keep the agent ID and
original parent tool call. Tools proposed during the interrupted round are
omitted from restored history. These tests use a loopback provider. [Agent SDK assistant messages](https://code.claude.com/docs/en/agent-sdk/typescript#sdkassistantmessage)

An open SDK connection supports `Task` with `run_in_background: true`.
Subagent frames can arrive after the main result and retain their UUIDs in the
saved session. Frames from earlier subagents share the journal with frames from
the next turn. Closing stdin cancels unfinished agents and joins them before
releasing the session writer. The SDK process test uses a loopback model to
hold a child reply until after the main result. It also verifies that `/clear`
preserves the old child transcript in the original session.

Subagents send a first `user` frame with the submitted task prompt, including
when a model calls `Skill` to start a fork. Each frame uses the original
`Agent` or `Skill` call ID. The prompt is also saved with the same UUID in the
delegated journal. Foreground subagents then send completed tool-call and
tool-result blocks by default. `forwardSubagentText`, `--forward-subagent-text` or
`CLAUDE_CODE_FORWARD_SUBAGENT_TEXT=1` additionally forward text and thinking.
Tracked background subagents continue to send completed text. The persisted
journal keeps foreground text even when the live stream omits it. Subagent
messages retain their parent ID, and partial stream events are scoped to the
main session. A user prompt such as `/<skill-name>` gives the fork a
`forked-command-` parent ID. Its conversation frames are emitted together
when the fork finishes, including when the root turn has already returned.
Nested runs keep their own tool call IDs. Native headless tests with a mock
provider cover foreground and background slash commands. A presenter test
checks nested attribution, journal UUIDs and late replies. External SDK
acceptance for these cases remains open.
[Claude Code subagent messages](https://code.claude.com/docs/en/headless#follow-subagent-messages)

Local background subagents emit `task_started`, `task_updated` and
`task_notification`. Membership changes emit `background_tasks_changed`
with the live set, which a repeated `initialize` also returns as an event.
`stopTask(task_id)` cancels only the matching task in that connection.
A resumed task keeps its ID and receives a new sortable run ID.
The task event's tool call identifies the resume invocation, while the
subagent transcript keeps the original parent call. [Agent SDK task events](https://code.claude.com/docs/en/agent-sdk/typescript#sdktaskstartedmessage)

`backgroundTasks(tool_use_id)` moves a running foreground subagent or an
eligible Bash command to the background. Omitting the ID moves all eligible
tasks in the connection. The move keeps the task and run IDs and emits an
`is_backgrounded` patch. A follow-up turn receives the report. An unknown
tool-use ID yields `false`. Setting `CLAUDE_CODE_DISABLE_BACKGROUND_TASKS=1`
disables the control. [Agent SDK backgroundTasks](https://code.claude.com/docs/en/agent-sdk/typescript#backgroundtasks)

Bash tasks emit `local_bash` events and keep the same process, sandbox and
output on transfer. `run_in_background: true` starts Bash in the background
and `stopTask(task_id)` can stop it. The terminal notification includes the
output file when the task log is available. Scoped plan approvals, commands
in isolated apply-back workspaces and internal verification commands remain
foreground.

The local SDK emits `task_progress` every five seconds for tracked subagents
and background Bash tasks. Progress carries the existing `task_id` and
`run_id`, elapsed time, subagent token and tool-use counts, and the latest
tool name when available. Bash begins reporting after it enters the background.
Set `agentProgressSummaries: true` in the SDK initialization to add one-line
model summaries for foreground and background subagents. This is off by
default. An isolated auxiliary request generates the summary from recent
activity, subject to the invocation budget. Progress events continue while the
request runs. Reinitializing with `false` cancels pending summaries. External
SDK hosts and progress from other task types remain open.
[Agent SDK task progress](https://code.claude.com/docs/en/agent-sdk/typescript#sdktaskprogressmessage)

The SDK stream emits `tool_progress` with `heartbeat: true` every 30 seconds
during main-thread tool execution. The event carries the original tool-use ID,
the tool name, and elapsed seconds. Synchronous Claude-style hooks observed
during the turn use their event name and a distinct `hook-` ID. The emitter
stops when execution finishes or its context is canceled.

During a subagent model retry, `tool_progress` includes `subagent_retry`
with the agent ID, attempt, retry limit, delay and provider error category.
The event uses the current tool-use ID and retains the subagent's original
parent tool-use ID after resume. It clears the wait indicator when the delay
ends or the wait is canceled. Attempts follow Gokin's existing transport and
stream retry policies. Auxiliary summary requests do not update the subagent's
retry indicator. External-host and live-provider coverage remain open.
[Agent SDK tool progress](https://code.claude.com/docs/en/agent-sdk/typescript#sdktoolprogressmessage)

The stdio control `get_task_output` accepts a Bash `task_id` and reads its
latest 8 KiB, with `total_bytes` and `truncated`, without starting a model
turn. It works while the shell runs and after it exits. Gokin keeps the
latest 128 completed tails per persistent session in private storage, scoped
to exact-session resume. Local tests cover session separation, and a
control-only CLI run verified access after `--resume` and an empty response
from an unrelated session. Monitor tasks and remote hosts remain open.

The streaming SDK dispatches reports from main-thread background tasks as
follow-up turns while the connection is open. A report that arrives during a
parent turn waits for that turn to finish. Already queued user prompts
keep their order. Completed reports carry escaped result text. Stopped and
failed reports carry the task status. The turn skips `UserPromptSubmit` and
its result carries `origin.kind: "task-notification"`,
`origin.producer: "session-task"`, and the task's `runId`. A report cannot
cross `/clear` or acknowledge pending recovery for a user turn. Reports from
nested tasks go to the launching subagent's next model request, after any
tool results. If that invocation finishes without another request, the main
conversation receives the report. Saved sessions restore queued reports on
exact-session reconnect. Gokin records a claim before model dispatch and
commits the completed main report turn and queue removal in one snapshot.
An interrupted claim emits a warning on reconnect because its model or tool
calls may have run. Forking starts without the source report queue.
[Agent SDK task notifications](https://code.claude.com/docs/en/agent-sdk/typescript#sdktasknotificationmessage)

## Host permission callbacks and updated input

`--permission-prompt-tool=stdio` is supported with SDK stream-json input/output.
The SDK selects it when `canUseTool` is supplied. The callback is an approval
UI for native `ask` decisions: it does not override an explicit deny, dontAsk,
skill restriction, tool ceiling, path validator or sandbox. Preflight can retain
ask tools when a host exists, without issuing approval requests during discovery.

Allow is one-shot and bound to the actual tool invocation. Deny, host exceptions,
invalid replies, EOF and cancellation authorize no action. Cancellation notifies
the SDK so its callback signal aborts; a late reply cannot authorize a later call.
Deny with `interrupt` cancels the active turn. Persistent permission updates are
currently rejected explicitly.

Changed `updatedInput` is supported. The dispatcher owns a copy, repeats native
validation/safety/access checks, and rechecks its policy revision and Bash
execution scope before dispatch. It does not run PreToolUse a second time or bind
an old hook grant to changed input. Approval cannot transfer to a different tool,
ID, input or permission request. The original model-history call stays immutable;
actual command/file effects and tool results reflect the validated replacement.

The added independent scenarios assert real file creation after allow, no file
after deny, a replacement command after updatedInput, cancellation while the host
is waiting, hard deny/dontAsk without invoking the host, and deny+interrupt. Denied
non-strict operations can finish with an ordinary SDK success envelope while
native `gokin.incomplete` and permission-denial metadata preserve the unmet work;
this is not evidence that the requested mutation occurred.

Additional native tests cover out-of-workspace/invalid updated input, cancellation,
policy changes during and after approval, changed Bash cwd/environment, exact
request correlation, stale replies, closed input and one-time hook execution.

## SDK hook callbacks

The current official SDK 0.3.327 passes **25 process scenarios**: the prior
fourteen plus eleven hook cases in `reference_agent_sdk_hooks.mjs`. This uses
the same default process transport, isolated state, synthetic key, loopback
model and race-built child. Hook fixtures use the ordinary runtime: `--bare`
deliberately disables hooks. No live provider account is involved.

Initialization registers `PreToolUse`, `PostToolUse`, `PostToolUseFailure`,
`UserPromptSubmit`, `Stop` and `SubagentStop`. Callback IDs remain opaque and
connection-owned; tool IDs and payloads come from the actual lifecycle.
Matchers, timeouts and `onFailure` flow through the existing hook executor.
The initialization response advertises `hook_on_failure_supported`, which the
SDK requires before submitting a prompt with a blocking failure policy.
Other event subscriptions fail explicitly, including events whose native
implementation currently has a different owner, such as SessionStart.

Independent cases verify prompt/post-tool context in the next model request,
ordinary command execution, denial, rewritten command effects, thrown/invalid
callback output with blocking policy, errors with continue policy, cancellation,
native hard-deny precedence, tool-failure notifications and rejected unsupported
or disabled setup. A blocked command produces a paired error tool result and
may reach a model continuation, but the terminal headless result remains an
error and no file is created. Cancellation aborts the host callback signal;
a late allow does not execute the command. SubagentStop routing currently has
native unit coverage, not independent nested-agent SDK acceptance.

SDK hooks obey disabled/managed-only policy. Registrations are replaced
atomically and failed setup retains the previous generation. Reinitialization
or disconnect cancels old callbacks; completed grants/updated input are fenced
again immediately before root or delegated-tool dispatch. Native tests cover
policy changes while awaiting a reply, stale registration results, original
model-input integrity, hard deny, invalid/outside rewrites and late revocation.
An initialization canceled while awaiting publication retains the previous
generation. Malformed JSON, invalid user/control records and other fatal input
errors close the callback broker before draining accepted work, so a turn
cannot hang awaiting a reply that the input loop can no longer read.

Support remains partial. Async outputs, terminal sequences, tool-output rewrites,
classifier context and other unsupported output fields return callback errors,
subject to `onFailure`. A top-level `systemMessage` is supported only for
UserPromptSubmit. Session/background lifecycle registration, full hook progress
messages, nested-agent acceptance, advanced embedded MCP and live-model quality remain
open, including complete hook progress/warning messages in the SDK stream. The
separate native hook inventory still recognizes 14 of 33 events.

## Embedded SDK MCP servers

`reference_agent_sdk_mcp.mjs` adds twelve independent cases through the official
SDK's `createSdkMcpServer`, `tool` and default process transport. The initial
twenty-five scenarios still pass, giving **37** total on SDK 0.3.327. The same
race-built child, isolated HOME, synthetic API key and loopback model are used.
No real provider account or remote MCP service is contacted.

`initialize.sdkMcpServers` creates private connection-owned MCP configurations.
They use the existing native client for initialization, tool schemas, validation,
calls, errors and cancellation. They enter the normal tool registry and permission
checks. Registration explicitly enables these host-provided services for the
session even if automatic MCP discovery is off; persistent config is unchanged.
`--bare` rejects registration. User/plugin servers and unrelated implementations
cannot be replaced. Failed batches do not partially add server names.

The SDK's correlated control requests carry MCP JSON-RPC messages. Reverse
requests/notifications bypass the serialized control worker so they can arrive
while initialize waits for a host response. Queue budgets limit a transport to
256 messages and 8 MiB. Responses must use their correlated control reply and
match the exact request. Wire IDs include a transport-generation namespace;
native IDs are restored only after validation, and cancellation uses the same
wire identity. This prevents an old SDK response from matching a freshly-created
native client's restarted integer counter.

SDK tools advertise canonical MCP names, including when a provider needs a
shortened or disambiguated alias. Approval callbacks receive actual invocation
IDs, inputs and genuine `{name, source: "sdk"}` metadata. Delegated-agent calls
bind their own approval identity rather than inheriting a parent's ID. Native
denies, CLI deny rules and lack of approval still prevent execution. A stale
configuration cannot create a new transport after removal, replacement or
manager shutdown. Removing a server also unregisters its lifetime observer.

Independent SDK cases cover a real server-side file effect, hyphen/underscore
namespaces, error results, config deny, an exact CLI deny installed before the
tool exists, host allow/deny with source metadata, interruption, a configured
timeout with actual handler signal abort, rejected unsupported settings and
bare mode. Failed startup initialization stops queued prompts before any model
request. Native race tests additionally cover reverse traffic during initialize,
stale/mismatched replies, malformed JSON, bounded queues, multi-host ownership,
atomic conflict handling, config forgery, closure, canceled publication and old
tool/config references. A native agent test verifies the child's approval ID.

Compatibility remains partial. `sdkMcpServerManifests` is an optional optimization:
this implementation reports `not_honoured` and performs the documented full live
handshake fallback; malformed entries are reported separately. A per-server
`timeout` currently uses the native connection/RPC budget (default 60 seconds,
maximum one hour). Exact tool-only timeout/environment precedence remains open.
Per-tool policies are now implemented as described below. Other unsupported
settings are rejected explicitly. Startup config precedence, modern-only SDK peers/subscriptions, full reverse request attribution/elicitation,
nested-agent SDK acceptance, images and live-service/model acceptance remain open.

## Per-tool SDK MCP policies

Nine additional official SDK cases verify `always_ask`, `always_deny`, unknown
policy fallback, ignored `always_allow`, bypass/dontAsk behavior and rewritten
approved input. The suite now contains 46 scenarios on SDK 0.3.327, which the npm
registry still reported as current on 2026-11-19.

SDK restrictions narrow the native permission manager. `always_ask` requires a
fresh approval despite native allows, skill/hook grants, cached session allows
or `bypassPermissions`. `dontAsk` denies it without contacting the host.
`always_deny` blocks even under bypass and direct native MCP client calls.
`always_allow` and SDK `org_max_permission` do not grant permission. Unknown
policies require approval; entries without a string name are ignored. Invalid
non-list policy values add no policy, following the SDK wire contract.

Repeated initialize adds restrictions: absent rules or a later `always_allow`
cannot remove an earlier ask/deny, and deny wins. Policy lists and accumulated
names are bounded to 1024 tools. Native permission requirements capture the
exact tool/input and server policy revision. Changes during host approval or
before dispatch revoke the captured authorization. A private one-shot backend
grant then binds server identity, raw tool name, arguments and revision; it
cannot execute twice or authorize changed input. Missing backend grants fail
closed, including direct hook/client paths that did not obtain approval.

Native race tests cover allows/session caches/temporary grants, bypass/dontAsk,
changed arguments, policy changes, backend grant reuse and initialize unions.
Independent process tests assert actual file effects and no effects after deny,
as well as native permission-denial metadata. Model schemas hide unconditional
server denies and asks without an available approval channel. Dynamic policy
replacement through `mcp_set_servers` remains open, as do complete auto-mode/mod
exceptions and broader external/live acceptance. Ordinary native permission
rules and tool ceilings continue to apply.

## SDK MCP status

`mcpServerStatus()` uses the official `mcp_status` control and its `mcpServers`
response field. The same snapshot supplies `system/init.mcp_servers`. It reports
connected, pending, disabled, failed and needs-auth states, the connected server
name/version, and registered raw tool names/descriptions with optional read-only,
destructive and open-world hints. Hints do not grant execution permission.

Source `sdk` or `plugin` comes only from private registration provenance. Native
configuration scopes are not guessed. A host cannot list another SDK connection
through this control. The detached, sorted snapshot omits transport configuration,
credential-bearing URLs, command arguments, environment, headers and arbitrary
server-info extensions. Failure text is a fixed classification; authentication
state is bound to the exact server configuration generation.

The added official SDK case queries status while the model response is held,
then releases the response and verifies a real tool effect. Native tests cover
owner visibility, spoofed transport names, whitelist filtering, metadata ownership,
pending handshakes, authentication failures and replaced configurations. The
focused tests and official SDK case passed. A final frozen-source race run passed
all 59 packages with all 47 official SDK cases enabled; whole-project vet and
binary build/version checks passed.
Dynamic SDK server set and embedded server lifecycle controls are described below. External-server controls remain open.

The [control inventory](agent-sdk-controls.json) tracks every one of the 41
variants declared in SDK 0.3.327 `SDKControlRequestInner`, including request
direction, local evidence and known gaps. It is deliberately narrower than a
complete inventory of runtime extensions, CLI flags and SDK options; those
remain an acceptance requirement. Native slash commands alone do not count as
implementation of an SDK control.

## Dynamic SDK MCP servers

`setMcpServers()` now supports connection-owned in-process SDK servers. A set
adds new servers, disconnects omitted SDK servers and reports `added`, `removed`
and `errors`. A server retained by name keeps its transport and initial lifetime
settings; its per-tool rules are replaced. A missing or non-list `tools` on the
wire clears those rules. Through the official SDK API, omitting `tools` retains
the host's registered list, which it resends; use `tools: []` to clear explicitly.

Batches are validated before publication. Embedded registrations reject
existing names owned by another source. External stdio, HTTP and SSE sets
can replace configured and plugin names as described below.
An empty set never enables discovery or creates a manager. Removed config/tool
references lose authority; replaced policies invalidate captured approvals and
backend grants before dispatch. Native permission rules still apply.

Seven independent SDK scenarios pass: add, remove, explicit clear, omitted-list
retention, deny, ask, and replacing ask with deny while the host approval is
waiting. The last case replies allow to the old request and asserts no server
execution. Each case checks schemas, status, genuine call IDs/source, actual
effects or their absence. Complete CLI/MCP/application race suites passed on
final production sources. After test-only shutdown/race-diagnostic hardening, all
54 SDK modes passed again. Whole-project vet and binary build/version passed.

## Embedded MCP connection controls

`reconnectMcpServer()` and `toggleMcpServer()` operate on an embedded MCP
server registered by the requesting SDK connection. Reconnect and enable
perform a fresh handshake. Disable keeps the registration visible in status
and withdraws its tools. Replaying the server set preserves the disabled state.
Settings and per-tool restrictions survive these operations. A replaced
connection cancels outstanding exchanges and invalidates old approvals.

Official SDK 0.3.327 passed four new process scenarios covering reconnect,
disable, reenable and reconnect while a permission callback is waiting.
Configured and plugin server controls are covered below.

The [official TypeScript reference](https://code.claude.com/docs/en/agent-sdk/typescript#togglemcpserver) describes the lifecycle and its version requirements.

The 58-case regression run passed. A separately added case on the same
production sources held an MCP handler open while disabling the server.
The matching SDK tool result reported an error and the model continued
before the handler was released. Focused native race tests, whole-project
vet and a fresh binary build and version check also passed.

## External MCP servers at SDK startup

Local SDK stream-json accepts `mcpServersDelivery: "initialize"` with
`--await-initialize` and the legacy argv delivery through `--mcp-config`.
The argv flag takes a JSON document or a file with a `mcpServers` map.
The first SDK input record must be initialize. Resending the same stdin
configuration acknowledges the original load without restarting servers.
Changed configuration is not loaded by a repeated initialize. Invalid
entries are reported in `initialize.mcp_errors` and valid entries can
connect independently. The launch acknowledgment describes receipt,
while `mcpServerStatus()` reports the connection outcome.

External stdio, HTTP and SSE use the native MCP client. Explicit env and
headers are passed as literal values. HTTP requires HTTPS outside loopback.
Status and permission prompts identify the source as `dynamic` and omit
transport credentials. Launch servers belong to their SDK connection, can
be reconnected and toggled by it, and survive an empty server set. External entries and session overrides through `setMcpServers()` are described below.

Official SDK 0.3.327 process tests passed with stdio over argv delivery and
HTTP and legacy SSE over initialize delivery. They check actual tool effects,
permission provenance, omitted launch-server retention and isolation of an
invalid neighbor. All 62 SDK cases passed in the final CLI run. Complete MCP
and application race suites passed on the same sources.

## Dynamic external MCP server sets

A local Agent SDK host can supply stdio, HTTP and SSE definitions in
`setMcpServers()`. An unchanged definition keeps its connection and a
changed one starts a replacement connection. A changed entry is listed
in `added`. Removal revokes the previous configuration and closes its client.

Omitting an external launch server preserves it until a successful set names
it. An invalid external entry reports a per-server error and retains any prior
registration under that name. HTTP/SSE rules support always-ask, always-deny and restrictive
organization ceilings. Always-allow does not grant permission in this path.

The official SDK 0.3.327 run passed all 65 scenarios. HTTP checked unchanged
connection reuse, invalid replacement retention, and reconnection with a
changed header. Stdio and SSE checked removal and re-addition. All three
verified the actual server effect after calling its tool.

External sets can override a configured native or plugin name for the
current session. They close the displaced client before connecting the new
server. The replacement retains the local tool allowlist, risk setting and
canonical plugin namespace without inheriting connection credentials.
Plugin reload respects the override. If a later set omits the name, it removes
the replacement without loading the plugin back while the host remains connected.
Built-in names and active foreign owners remain protected. Launch-time collisions remain open.

The official SDK passed the configured HTTP override scenario alongside
the existing 65 cases. A separate rerun verified allowlist filtering in
status and the model schema after replacement and re-addition. A native
HTTP plugin test verified old-tool revocation and reload precedence.

## Configured MCP connection controls

A local SDK process can reconnect, disable and enable ordinary configured
MCP servers and servers supplied by plugins. These operations use the active
server under the exact name reported by status. They keep native config,
credentials, permission rules and plugin provenance. Toggle state is held in
the running session. Plugin reload carries it over to a changed definition.
An embedded SDK connection still controls only its own registrations.

The official SDK scenario checked idempotent disable and enable, disabled
status, rejection of reconnect while disabled, fresh handshakes and a real
tool call after reconnect. Native HTTP plugin coverage checked that changing
the plugin manifest while disabled does not reconnect it, and that enabling
it subsequently uses the new configuration.

## Runtime permission modes

Local SDK streams support `setPermissionMode()` for `default`, `acceptEdits`,
`dontAsk`, `plan` and `bypassPermissions`. The latter is available only when
authority was present at launch. Retained session limits still constrain mode
changes. The native allow/deny rules, tool ceilings, workspace limits and sandbox
remain in force. `acceptEdits` grants the native file-edit tools temporarily.
Changes invalidate previous approval decisions and cancel outstanding host
permission prompts. Root and delegated dispatch recheck the mode before
executing a tool.

On an eligible workspace Edit or Write approval in default mode, the local
SDK can select the offered session `setMode` update for `acceptEdits`.
The change applies before dispatch and follows the retained launch ceiling
and managed policy. The process fixture checks the accepted edit, a later
edit without a prompt, explicit deny enforcement, rejection of an unoffered
mode, and restored prompting after a reset. Claude Code 2.1.332 likewise
completed two fixture writes with one prompt after selecting its offer.

On Unix, `acceptEdits` also auto-approves foreground Bash calls to
`mkdir`, `touch`, `rm`, `rmdir`, `cp`, and `mv` with literal paths inside
the workspace or an authorized additional directory. `mkdir -p`, `rm -f`,
and an initial `--` are supported. `cp` and `mv` accept a single file and
an explicit destination file or existing directory. Permission checks include
the resulting file inside the destination and directories created by
`mkdir -p`. Explicit ask and deny rules, protected paths, and the shell
sandbox still apply. Other options, expansions, redirection, and nonempty
shell setup scripts follow the ordinary permission policy.
Wider filesystem-command coverage remains open. Claude Code 2.1.332
allowed the tested read-only `sed` command and prompted on in-place edits.

With a local SDK approval callback, `plan` advertises `Edit`, `Write`, and
`NotebookEdit` and asks for each operation even if a pre-approval matches. The change
applies only to the approved input and leaves the mode in `plan`.
The approved reply can replace the input. Gokin validates the replacement
against current denies and directory boundaries before running it.
Approval replies that update session permissions are rejected. Without a
local SDK callback file edits remain blocked. Local Unix SDK plan sessions
support Bash `pwd`, `cat`, `head`, `tail`, `wc`, `grep`, nonrecursive `ls`,
`sed -n` with a print address or range, and `find -maxdepth 1 -name`.
Pipelines and `&&` can combine approved commands. File readers require literal
paths in authorized directories, with current Read permissions. Directory
inspection checks immediate entries and refuses the command if one is restricted.
Shell expansions, redirections, recursive scans and mutations are blocked.
Claude Code 2.1.332 ran the tested readers and blocked `touch` and file output
redirection. `git status` and `git diff` use isolated Git metadata with
selected display options and staged diff support. They can run alone or
combine with approved readers through `&&` and pipes. Gokin checks every
branch of the expression and uses one isolated Git snapshot per command.
Literal repository-relative
paths after `--` select files or directories. Quoted `:(glob)` patterns can
be combined with literal paths and `:(exclude)` selections. Git applies
exclusions after positive selectors, or to the whole checkout when only
exclusions are supplied. Gokin checks the resulting paths in the working tree,
index and `HEAD` against Read policy. For a linked worktree,
Gokin verifies its reciprocal Git registration, copies the worktree's own
`HEAD` and index, and uses the shared refs and object store. Alternate object
stores and other Git pathspec modifiers remain open,
along with wider shell coverage and the model-backed `auto`
classifier. Live mode changes are process-local.

`NotebookEdit` supports `replace`, `insert`, and `delete` for nbformat 4
notebooks. Call `Read` first, then address a cell by ID or by a zero-based
`cell-N` address. Insertion without a cell ID prepends the cell. Editing a
code cell clears its execution count and outputs. Unrelated cells and notebook
metadata are preserved. Consecutive edits can use the updated state from the
previous tool call. Changes made outside the tool require another `Read`.
Each call in `plan` requires fresh approval. In default mode, workspace
NotebookEdit prompts can offer `acceptEdits` for the session.
Successful SDK results include the original and updated notebook in
`tool_use_result`. See the [TypeScript SDK tool reference](https://code.claude.com/docs/en/agent-sdk/typescript#notebookedit).

The six added official SDK scenarios verify switching modes, native writes,
restoring prompt behavior, no-prompt denial, plan tool filtering, bypass
authority and cancellation of pending approval. See the [Agent SDK permission
reference](https://code.claude.com/docs/en/agent-sdk/permissions#set-permission-mode).

The final official SDK run passed all 73 scenarios. A preceding full
permission/CLI/agent/app/tools race run passed before CLI launch hardening.
The later complete CLI run encountered a timeout in the existing local OAuth
callback test. That test passed separately on the final sources.

## Runtime model selection

`setModel(id)` selects a model on the launch provider for the next turn.
`setModel()` and `setModel('default')` restore the launch selection. A
selection received inside a tool approval callback takes effect after the
current turn finishes. The history, session ID, launch endpoint and permission
policy carry over. The settings file stays intact. Foreign-provider model IDs
are rejected. Custom model IDs go through the configured provider, which
determines whether they are available.

The official SDK fixture uses six turns and compares seven HTTP model IDs with
the corresponding assistant envelopes. It changes the selection from a pending
write approval, verifies both rounds of that turn use the initial model, checks
that rejection leaves the selection in effect, and exercises both forms of
default reset. It also checks retained history, the actual write effect and
byte-identical configuration.

All 74 official SDK scenarios passed with a race-built child (132.435 s).

[Agent SDK TypeScript reference](https://code.claude.com/docs/en/agent-sdk/typescript#methods)

## Launch and live flag settings

The official SDK passes a settings object, an inline JSON string and a
relative JSON path to the native executable. The process fixtures verify
the selected model and GLM effort in the HTTP payload, a bare Write deny
in the advertised schema, and the precedence of explicit model and effort
options. Managed agent selection stays above a launch settings agent.

Streaming hosts can call `applyFlagSettings()` to set model, effort and
permission rules for the next Gokin turn, or update hooks for subsequent
hook events. Fixtures exercise separate updates, rollback on invalid input,
and independent null resets.
Configuration stays byte-identical. Mid-turn model switching, main-agent
selection and other settings fields remain open.

SDK 0.3.328 can also deliver inline settings, `disallowedTools`, or both
through the first `initialize` record. Gokin reads the declared inputs
before building the session and returns the corresponding
`settings_applied` and `disallowed_tools_applied` acknowledgements.
Tests inspect model and tool schemas at the local endpoint, check that
malformed settings cause zero requests, and verify that records already
buffered behind `initialize` still run in order. A settings file uses
argv delivery when the official SDK receives a file path.

A Claude Code 2.1.331 settings probe confirmed that a live `permissions`
object replaces the prior live object, while the launch rules still
contribute their lists to the effective settings. Clearing the live object
restored the launch lists. The probe read the SDK's effective settings
without sending a model prompt.

The process test exercises live `allow`, `ask` and `deny` rules against
actual writes in a temporary workspace. A request sent during approval
takes effect at the next turn boundary. A bare deny removes the tool from
the schema. Both launch settings and explicit CLI denies survive replacement
and reset. A scoped grant continues to follow changes to its parent
permission rules. In a separate loopback check, the installed Claude Code
kept its current mode after updates to `permissions.defaultMode` and switched
after `setPermissionMode()`.

`listPermissionRules()` returns a read-only snapshot of the committed
launch and live flag rules, CLI rules and tool narrowing, and the
requesting connection's installed SDK MCP policies. Local SDK hosts
also see the original workspace and additional directory grants.
The process tests compare the snapshot during a pending approval,
after the next turn installs the new rules, and after reset. Responses
outside the local process transport withhold the original workspace,
directory grants, CLI rules and scoped settings rule contents.

Settings-file rules are loaded for a session from selected user files,
trusted project and checkout-local files, and local managed policy.
Source-relative paths use the user settings directory or the session's
primary working directory. The process test compares SDK rows with an
actual allowed write, prompted write, denied write and denied SDK read
through the same permission manager. Disk changes are picked up on a
new launch. Local managed-only policy disables ordinary file rules and
pre-approvals from CLI and SDK flag settings. Gokin retains explicit
process denies and asks. Ordered relative patterns in the same settings
file support `!` exclusions in `ask` and `deny` lists. Independent
sources, anchored rules and restricted ancestor directories retain their
authority. The process fixture checks an allowed exception, a recursive
deny and a deny from a separate source. Scoped file `ask` and `deny`
rules also apply to literal operands of recognized Bash commands and
file redirections. The Bash process test checks allowed reads and
writes, an explicit prompt, protected input and output, and continued
use of the accepted shell working directory. Gokin applies its protected
read paths to shell writes and preserves scoped asks under a Bash
pre-approval. Claude Code 2.1.332 allowed two corresponding fixture
writes. General shell expansion
and arbitrary scripts, CLI and SDK flag exclusions, other managed
delivery sources and other approval updates remain open.

The local SDK can return an offered `addRules` approval for an exact
simple Bash command or a workspace file targeted by Read, Edit or Write.
The destinations are `session` and `localSettings`. File names containing
glob metacharacters are escaped. Gokin checks the file the tool actually
accessed before committing the approval. Rules activate after execution
and a fresh authority check. A nonzero shell exit can still save the rule.
Local approval persists in the trusted checkout's
settings file. The process test checks subsequent runs, process restart,
preservation of unrelated settings, nonzero exit, and rejection of
broader grants. Managed-only mode keeps the existing control of pre-approvals.
The file fixture also checks a lookalike path and expiration of a
session Edit rule on restart. Claude Code 2.1.332 accepted an explicit
escaped Write approval supplied as an Edit rule and reused it after
restart. Its automatic callback suggestion in that fixture was a
session permission-mode change.
Local SDK directory approval accepts the exact offered `addDirectories`
update with destination `session` for an outside-workspace Read, Edit or
Write target. Gokin verifies the directory identity and file containment
before applying the choice. The session snapshot lists the directory.
The tests check a current Read, a later tool call and a direct SDK read,
rejection of a wider parent scope, and expiration on process restart.
Claude Code 2.1.332 accepted the explicit directory update and reported
it as session access. Its automatic Read suggestion was a scoped rule.
A later local SDK tool approval can return one session `removeDirectories`
update with absolute, normalized paths. Gokin applies the revocation before
the approved call and preserves configuration and command-line directories.
The test checks direct SDK reads and a fresh approval after revocation. The
Claude Code reference also requested new approval after the directory was
removed.
Local SDK tool approvals accept a single `removeRules` update for exact
`allow` rules in `session` or trusted `localSettings`. The change takes
effect before the approved call. Local removals edit the main checkout's
settings file atomically. The fixture checks freshly prompted commands,
unrelated settings, and persistence after restart. Claude Code 2.1.332
also removed the listed rule and prompted for the next matching call in
loopback probes for both destinations.

Flag hooks use Gokin's ordinary hook enablement and the existing managed
hook policies. Launch hook maps work through argv and SDK initialize
delivery. A live hook map replaces the preceding live map, while launch
handlers stay registered. The process test records actual pre-tool and
post-tool command executions, including a replacement submitted during
approval. The updated post-tool handler runs after that approval, as
observed with Claude Code 2.1.331. The fixture also exercises an invalid
matcher and a null reset. Native tests cover the managed-only gate, the
combined handler limit and the execution fence for managed policy changes.

`getHooksListing()` returns the local session's hook rows, event counts,
supported event catalog and managed policy flags. The snapshot reflects
live settings changes and lists gated launch hooks as disabled. As in the
installed Claude Code, SDK callback registrations stay outside the list.
Gokin follows its terminal hook listing's privacy boundary for HTTP
addresses and headers. Editable settings rows, the full upstream event
catalog, and additional policy metadata remain open.

`getSettings()` returns a read-only projection of imported file settings,
launch flags and the live overlay. It keeps declared aliases and effort
labels in `effective` and reports the selected provider model and effort in
`applied`. Gokin's active model and committed run permission rules are
available separately, including when a later permission update is queued.
An adaptive effort that depends on the next prompt can be null. The
projection excludes environment values, provider credentials and HTTP
hook transport details. Raw settings export and served settings remain open.

Local streaming SDK hosts can call `updateSettings()` to save
`localSettings.outputStyle` or `userSettings.effortLevel`. A built-in
style reaches the next provider request and survives a restart. Reasoning
effort persists per model and later GLM 5.3 sessions load it when the
user source is enabled. A persistence call leaves the current effort in
place. The process fixture checks unrelated settings, both source exclusions,
invalid fields, privacy of nested user fields, and the session-only `max`
value. The native worktree fixture checks the main checkout destination
and rejects a symlinked settings file.

The startup catalog includes user, trusted project, local managed and
selected plugin styles. Project styles are read from the working directory
through the Git root. Plugin styles use the plugin name as a prefix. The
new process fixture selects a custom style, edits and deletes its file,
and checks the next provider request after each `reloadOutputStyles()`.
It also verifies `keep-coding-instructions`, explicit and forced plugin
styles, malformed frontmatter fallback and source exclusion. Gokin
retains its workspace trust requirement for project
style content and reads regular Markdown files. The custom instruction
can replace optional coding guidance while retaining security and tool
instructions.

[CLI reference](https://code.claude.com/docs/en/cli-reference)
[Agent SDK TypeScript reference](https://code.claude.com/docs/en/agent-sdk/typescript#updatesettings)
[Claude Code output styles](https://code.claude.com/docs/en/output-styles)

## Runtime thinking budget

The SDK's launch options select a fixed budget, adaptive thinking or disabled
thinking. `setMaxThinkingTokens(n)` overrides the launch policy for the next
turn and its tool continuations. `null` restores the launch policy. A request
that omits the budget keeps the current selection. The override is
request-scoped and the configuration file stays intact.

- Optional-thinking GLM models use a numeric budget subject to the output
  limit and accept an explicit disable.
- GLM 5.3 uses its effort levels. A zero budget selects low effort because
  reasoning is always enabled.
- DeepSeek uses its thinking toggle and effort levels. [DeepSeek API docs](https://api-docs.deepseek.com/guides/thinking_mode/)
- Ollama receives its boolean `think` request control. Its model determines
  the available behavior. [Ollama docs](https://docs.ollama.com/capabilities/thinking)

SDK output omits reasoning traces. The display-only `omitted` option
is accepted. Provider-generated `summarized` and `highlights` remain open.
A valid runtime budget in the same request as an unsupported display still
takes effect.

Four official SDK cases compare the actual provider payloads for fixed,
disabled and adaptive launch behavior. Each changes the budget from a tool
approval, checks both rounds of the original turn, tests invalid and
display-only requests, and checks reset to the launch policy. A native
Ollama HTTP fixture covers the toggle for prompts and tool results.

All 78 official SDK scenarios passed with a race-built child (152.864 s).

[Agent SDK TypeScript reference](https://code.claude.com/docs/en/agent-sdk/typescript#methods)

## Session titles and resume

The SDK `title` option sets the initial title for a new session. The local
`rename_session` control retitles the active session, verifies an explicit
session ID, and saves synchronously when persistence is enabled. Failed saves
before the atomic write retain the old title.

The CLI and SDK process can resume a session by exact ID or explicit title in
the current workspace. Exact IDs take precedence. Duplicate titles within
the workspace require an ID. Title lookups use case-sensitive, normalized
metadata and retain CLI preflight restrictions on path-like selectors.
The restored title takes precedence over the SDK's new-session option.

The official SDK fixture checks the saved startup title, rejects a stale
target and a blank title, verifies the renamed title on disk immediately on
acknowledgement, and starts a new SDK process that resumes by title.
The model fixture confirms both sides of the earlier exchange are retained.
Native tests cover workspace boundaries, exact-ID priority, ambiguous
titles and rollback on a storage error. Standalone SDK helpers that edit
Claude Code JSONL transcripts remain outside this process compatibility.

All 79 official SDK scenarios passed with a race-built child (116.788 s).

[Agent SDK reference](https://code.claude.com/docs/en/agent-sdk/typescript#options)

## Context usage

`getContextUsage()` reports the active model's context limit, the prepared
system prompt, published tool schemas, and committed conversation history.
The tool count follows the actual provider transport and active schema
profile. Loaded MCP entries follow the SDK connection's server visibility.
The context report includes its free space and compacting reserve when
configured. Before Gokin prepares the first turn, an unpublished prompt has
no footprint.

Both detail modes return local estimates marked with `gokin.estimated`.
They issue no provider requests. The separate `apiUsage` field reports the
latest observed root response in the current conversation with independent
uncached input, cache reads, cache creation and output counters. A headless
`/context` prompt uses the same estimate to render a Markdown report and,
in SDK stream mode, attaches a `context_usage` object to its assistant
frame. It leaves the model history intact and adds no provider turn. Native
per-category counting in full mode and detailed per-file, per-agent, skill
and message-part attribution are open.

The official SDK checks the report before the first turn, from a pending
tool permission callback, after a tool continuation and after a model change.
The MCP case checks that a published tool appears under its visible server.
The new slash-command branch has passed native dispatcher and stream tests.
A compiled CLI process also emitted one report and a successful terminal
result with zero provider turns.
The updated official SDK fixture still needs a process run.

All 80 official SDK scenarios passed with a race-built child (147.482 s).

[Agent SDK reference](https://code.claude.com/docs/en/agent-sdk/typescript#sdkcontrolgetcontextusageresponse)

## Query usage and cost

SDK terminal results carry cumulative `modelUsage` and `total_cost_usd`
for the active session. Each row retains the serving
provider and model, disjoint prompt/cache counters, completion tokens and
known estimated cost. `usage` reports the current turn's main loop. The
ledger collects observed main, delegated and context-attached auxiliary
responses, including partial output where it is measurable. An unpriced
row keeps its token counters and has `costBasis: "unknown"`.

The experimental `get_usage` control reads the same ledger without provider
requests. Gokin's interactive and headless `/usage` reports read that ledger
with token counts, recorded time and supported cost estimates. The SDK stream
attaches a `usage_report` object with `session` and `rate_limits` to its
assistant frame. Reading the report does not append a turn to history or add
to recorded usage. Ordinary model turns use the same accounting path.

The control response includes completed-turn duration and timed observed
model rounds. A fresh session starts a new ledger. Resume restores saved
figures and a fork keeps an independent copy. Rewinding conversation history
retains usage already incurred. Legacy sessions without recorded usage start
with empty totals. Plan limits, behavior and changed-line counts, and
coverage of all internal model requests remain open.

The official SDK fixture verifies separate rows through a provider-side
model change and a tool continuation, query-wide cost, per-turn counters and
agreement with `get_usage`. The native test covers unknown pricing, partial
output and rejection of late responses attributed to an old session.
The new `/usage` branch passes a native headless test covering a prior native
turn, the command result and matching `get_usage` totals. Its official SDK
fixture has been updated and still needs a process run.

The previous 81-scenario suite passed on SDK 0.3.327 (236.698 s) and 0.3.328
(164.168 s). The declared 41-control inventory matches both packages. An
additional fixture checks a new SDK process reading restored totals before
it sends any model requests, then forks and verifies that the source file
is byte-identical after the fork's turn. All 82 scenarios passed on SDK
0.3.328 with a race-built child (174.227 s).

[Agent SDK model usage](https://code.claude.com/docs/en/agent-sdk/typescript#modelusage)

## Streaming query budget

`maxBudgetUsd` shares a single enforcement ledger across turns in a local
SDK stream. Each new process starts with its full allowance. A successful
`/clear` replaces the ledger. Late work from an earlier turn retains its
original ledger. The native result nested under `gokin` reports the cost
incurred during the individual turn.

Provider cost is known after the response arrives. A response that crosses
the ceiling is recorded and pending tool calls are stopped. Once the ledger
reaches the limit, subsequent model requests are refused. The SDK receives
`error_max_budget_usd`.

Focused SDK cases cover cumulative spend, an exact ceiling with no second
provider request, a blocked file write after crossing the ceiling, reset
through `/clear`, and fresh allowances on resume and fork.
All 85 official SDK 0.3.328 scenarios passed with a race-built child (206.353 s).

[Agent SDK reference](https://code.claude.com/docs/en/agent-sdk/typescript#options)

## Interrupt receipts

The local SDK stream reports valid UUIDs for user prompts still waiting
in its FIFO queue. Explicit queue cancellation drops those prompts and
reports their UUIDs in `cancelled`. Prompts without UUIDs can be dropped
and have no receipt entry. The control reply precedes cancellation of the
active turn. Later input can start a new turn on the same connection.

The official fixture checks both keeping and cancelling pending prompts
via `Query.interrupt()`. Its loopback server confirms which prompt actually
reaches the next request. Native tests check receipt ordering. Special
handling before the first admission, absorbed input and remote transports
remain open.

All 87 process scenarios passed with Agent SDK 0.3.328 and a loopback
provider under the Go race detector.

[Agent SDK interrupt receipt](https://code.claude.com/docs/en/agent-sdk/typescript#sdkcontrolinterruptresponse)

## Direct file reads

`Query.readFile()` can read regular files under the local session working
directories, including SDK `additionalDirectories`. It defaults to UTF-8 and
a 1 MiB limit, supports base64 and caps the request at 10 MiB. The response
includes the original requested path and its absolute spelling. It reports
truncation and marks UTF-8 decoding that replaced malformed bytes. These
response fields and symlink behavior were compared against Claude Code 2.1.329
using the official SDK in an isolated workspace. The control sends no request
to the model and never prompts for file approval. Gokin's Read and credential
rules apply to the requested path and
the resolved target. The open checks each resolved path component against
replacement and rejects special files.

The official SDK scenario checks text, base64, default and maximum limits,
additional directories, symlinks, missing files and permission denials before
sending a prompt. Session-private tool result files and remote access remain
open. [Agent SDK file read contract](https://code.claude.com/docs/en/agent-sdk/typescript#sdkcontrolreadfileresponse)

## Reload configured plugins

`Query.reloadPlugins()` adopts pending changes to configured plugins and returns
commands, agents, plugin metadata, MCP status and a diagnostic count. An SDK
request with `holdOnCacheImpact` checks for additions or removals in plugin
MCP server names and LSP availability once the session has used context. A held
reload keeps the current selection and returns the proposed changes. Checked
reloads inspect existing files, so dependency repair and source restoration
are performed by an unchecked reload. `refuseIfBusy` covers active and queued
local turns, in-process agents and native remote tasks.

The installed Claude Code 2.1.329 served as the reference for the response
shape and inline plugin metadata. The official SDK fixture checks refusal
during a provider request, held LSP activation, and adoption on retry. Native
tests cover held MCP additions and removals with a loopback server. Runtime
addition of plugin roots, complete upstream busy capability and remote hosting
remain open. [Agent SDK plugin reload contract](https://code.claude.com/docs/en/agent-sdk/typescript#sdkcontrolreloadpluginsresponse)

## Read MCP Apps resources

The local process advertises `mcp_read_resource_v1`. SDK clients can request a
`ui://` resource from an exact connected MCP server name without starting a
model turn or prompting for input. The response preserves text, base64 and
resource metadata, with CLI-reserved `com.anthropic/` keys removed. Servers that
are disabled, disconnected or supplied by the SDK host are rejected. A response
from a replaced connection is discarded.

The official SDK test checks widget content, metadata, server selection,
rejections, and absence of model calls during the resource reads. The installed
Claude Code 2.1.329 returned the same three fixture contents and stripped the same
reserved key. Its HTTP transport accepted an 8 MiB plus one byte text resource
that exceeds Gokin's existing transport budget. Browser rendering, cached
reconnect and remote routes remain open. [Agent SDK resource contract](https://code.claude.com/docs/en/agent-sdk/typescript#sdkcontrolmcpreadresourceresponse)

The local process also advertises `mcp_tool_ui_meta_v1`. The SDK status
includes the bounded `ui` object and legacy `ui/resourceUri` entry, with other
tool metadata omitted. An invalid UI object can retain only its recognized
visibility. App-only tools remain discoverable in SDK status and cannot be
published to the model or executed through a retained model tool after a
visibility change. The official SDK fixture reads a resource using the URI it
discovered, compares status metadata for six valid and invalid examples, and
checks the loopback model's tool declarations. Claude Code 2.1.329 produced the
same metadata for the six examples. [Agent SDK MCP status contract](https://code.claude.com/docs/en/agent-sdk/typescript#mcpserverstatus)

### Local host-to-tool calls

The local SDK control `mcp_call` invokes a published tool on a CLI-dialed
server, including tools visible only to the app. For a configured server
that is disconnected, a unique fully qualified tool name can start the
connection and discover the catalog before the first model turn. The dial
uses a 30-second upper bound. The call uses an isolated executor, so its
arguments and output stay outside the model
conversation. The host can request typed output with `result_not_for_model`
and the session's permission and hook checks with `check_permissions`.
Approval can replace the input, and a PostToolUse output replacement drops
the superseded structured content and metadata.

The official SDK process fixture covers explicit permission and hook
denials, a rule denial, a rewritten input, a replaced result, raw MCP
metadata, and a plain response from an unchecked host call. A separate
fixture checks the cold handshake, pending-to-connected status, and reuse
with no model calls. Installed Claude Code 2.1.329 waited for a pending
handshake in the same scenario and returned a text content block array.
The fixture also checks
that unknown, disabled, allowlist-denied and ambiguous names send no MCP
request. Staged files, full deferred plugin discovery, remote replay,
complete upstream permission/elicitation semantics, and interactive
rendering remain open.

### File mentions

The `file_suggestions` control returns the current working directory and up
to 15 relative paths. Empty input offers top-level entries. Non-empty input
matches nested paths and directories, including fuzzy matches, filenames
with spaces, and Unicode. Git supplies tracked and non-ignored untracked
paths, including tracked files that also match an ignore pattern. Outside
Git the control walks the working directory. It requires no model turn.

Non-empty queries reuse a name index for up to 500 ms. Changes to the
working-directory entries, its `.gitignore`, or the workspace-root Git
index and excludes invalidate a cached name list before the next lookup.
Nested changes without a top-level signal are picked up when the cache
expires. Each response checks the current path, symlinks and read policy
before returning a suggestion.

The local Claude Code 2.1.329 probe confirmed the payload, limit, fuzzy
matching, ignore behavior, and working-directory scope. Gokin also filters
credential paths, denied reads, symlinks and Git internals from suggestions.
Exact upstream result ordering, external suggestion hooks, and hosted
workspaces remain open.

### File-defined subagents

`supportedAgents()` reports Markdown agents imported at launch, with the
frontmatter name, description and declared model. The fixture starts Gokin
inside a subdirectory of a temporary Git repository and confirms that the
closest project definition wins over the repository root and the user
definition. It also checks recursive discovery, a separate root and user
entry, an explicit `--add-dir` entry, and discovery disabled in bare mode.
Installed Claude Code 2.1.329 returned the same catalog entries and
precedence on a matching startup probe.

The same Gokin session delegates through `task` using a loopback model
fixture. The child receives the selected Markdown instructions in its
system field and the requested model alias and effort. A child whose
effective tool set is only `Read` uses a read-only workspace copy when
Git has no `HEAD`. The child reads a file in that copy and the parent
receives the delegated result. The fixture puts the temp directory
behind a symlink and verifies that the child uses its canonical path.

The same SDK session then edits a project definition, removes a user
definition and adds a replacement user agent. After the refresh interval,
the next parent request gets the updated Task schema and delegates to the
edited agent. The loopback provider sees its new system prompt and empty
tool schema. Additional-directory definitions keep their startup snapshot.
`supportedAgents()` in SDK 0.3.328 returns its initialization snapshot.
With the same SDK and a loopback provider, installed Claude Code 2.1.329
also passed the edited body to the next child. After a 4.5-second wait,
its parent Agent tool schema still contained the startup description.

### Launch-defined subagents

The local CLI accepts a JSON object for `--agents` and a JSON file in
headless mode. The local SDK accepts the equivalent `options.agents`
object on `initialize`, before the first prompt. Definitions are scoped
to the launch and appear in `supportedAgents()` and the stream init
event. Installed Claude Code 2.1.329 confirmed the launch-over-project
precedence and that an SDK definition wins a collision with a CLI
definition while unrelated CLI definitions remain available.

The official SDK process fixtures delegate through each entry point.
They verify the selected prompt, model alias, effort, effective tool
ceiling and a real file read using a loopback model. A second process
without launch definitions sees the original project catalog. An
unsupported definition rejects the entire batch without any model
traffic. Native tests verify managed sideload restrictions and reject
changed initialization payloads after the launch catalog is fixed.

### Main-session agent selection

`--agent <name>` and SDK `options.agent` select a launch profile for the
main conversation. The local SDK starts the profile after validating its
initialization definitions and before admitting a prompt. The profile's
tool ceiling intersects with the invocation's permission and tool limits.
The selected name is also available in Gokin's main stream init frame.

Loopback tests cover a direct CLI launch, SDK inline profiles, model and
system prompt overrides, and a separate `initialPrompt` provider round
before the user's first prompt. Installed Claude Code 2.1.329 confirmed
the main-session tool list, the separate starter round and precedence
for the explicit model and SDK system prompt.

Resume loads the saved name and keeps the previous tool floor even after
the definition expands. An unavailable saved profile warns and uses
Gokin's default model and prompt while keeping the saved tool floor.
The saved system instruction remains canonical and the startup prompt
runs once on a fresh launch.

The `agent` setting chooses a launch default from local managed, trusted
project-local, trusted project, or user settings. An explicit agent or
the agent saved in the resumed session takes precedence. The workspace
trust requirement also prevents an untrusted project agent from
shadowing an automatically selected user profile.

A loopback probe of installed Claude Code 2.1.329 distinguished the
user, project, local and flag selections by their tool lists. That SDK
process applied the profile's tool list in settings-only cases with no
profile text in the system field. Gokin applies the profile's system
prompt and starter turn through the same path as explicit selection.

Main-session `Agent(...)` and `Task(...)` rules filter the model-facing
agent catalog and control which types can be spawned or resumed. The
official SDK fixture sends a hidden type directly, runs an allowed child,
then resumes the session after relaxing and removing the source profile.
Installed Claude Code 2.1.331 exposes only the allowed names to the model,
rejects a direct call for a hidden type and retains the full host-facing
`supportedAgents()` catalog. [Claude Code subagent allowlists](https://code.claude.com/docs/en/sub-agents#restrict-which-subagents-can-be-spawned)

SDK `settingSources` accepts omitted, empty and explicit subsets through
`--setting-sources`. It filters supported settings fields and hooks,
Claude instructions and global rules, plugins, and file-defined skills,
commands and agents. Project catalogs include startup `--add-dir`
directories. Native Gokin instructions, managed policy and explicit SDK
agents remain available. Invalid sources yield an SDK startup error
before a model request.

Claude Code 2.1.331 loopback probes confirmed omitted, empty and
individual instruction sources and order-independent precedence.
Full filesystem settings-field parity remains open.
[Agent SDK settings sources](https://code.claude.com/docs/en/agent-sdk/typescript#settingsource)

For eligible Unix checkouts, the local settings path resolves to the root
of the main checkout even from a Git subdirectory or linked worktree.
Where both files exist, the legacy starting-directory local settings are
applied first. Project settings remain anchored to the starting directory.
The SDK fixture compares agent selection and prompt-hook context with
Claude Code 2.1.331 and checks local-source exclusion, legacy fallback,
and the Gokin workspace trust gate. Native tests cover reciprocal worktree
registration, home and symlink exceptions, and scoped plugin writes.
Persistent Claude permission approvals and interactive `/cd` settings
adoption remain open.
[Claude Code local settings in Git](https://code.claude.com/docs/en/settings#where-claude-code-keeps-the-local-file-in-a-git-repository)

Rules with `paths` in user and project `.claude/rules` directories load
after a matching authorized Read, Write, Edit or supported literal Bash
read. Matching uses the project rule's base directory or the session
workspace for user rules. The process fixture checks delayed delivery,
glob matching, repeated reads, missing and denied files, and source
exclusion. The subagent fixture also checks delivery inside an isolated
workspace. Claude Code 2.1.331 produced the same rule activation sequence
in a controlled transcript. Bash forms beyond the supported literal reads
and external rule imports remain open.
[Claude Code path-specific rules](https://code.claude.com/docs/en/memory#path-specific-rules)

`AGENTS.md` and `.claude/AGENTS.md` now load from the workspace and
ancestors in fallback and combined modes. A successful Read discovers
eligible subdirectory instructions. The process fixtures cover all four
documented modes, the startup fallback veto, source and glob exclusions,
and deduplication of an explicit `@AGENTS.md` import. User and file-based
managed settings can select the mode. The `--settings` source, desktop
configuration UI and external import approval remain open.
[Claude Code AGENTS.md modes](https://code.claude.com/docs/en/memory#choose-which-instruction-files-load)

Terminal acceptance and live-model acceptance remain open.
