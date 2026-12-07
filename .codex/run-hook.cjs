'use strict';

const { spawnSync } = require('node:child_process');
const { readFileSync } = require('node:fs');
const os = require('node:os');
const path = require('node:path');
const { expandHomePath } = require('../.claude/hooks/lib/agent-data-home');
const settings = require('../.claude/settings.json');

const root = path.dirname(__dirname);
const shared = path.join(root, '.claude');
const codexHome = expandHomePath(process.env.CODEX_HOME) || path.join(os.homedir(), '.codex');
const agentDataHome = expandHomePath(process.env.ECC_AGENT_DATA_HOME) || path.join(codexHome, 'ecc');
const env = {
  ...process.env,
  ...settings.env,
  CLAUDE_PROJECT_DIR: root,
  CLAUDE_PLUGIN_ROOT: shared,
  CLAUDE_SESSION_ID: '',
  CLV2_HOMUNCULUS_DIR: path.join(agentDataHome, 'homunculus'),
  ECC_AGENT_DATA_HOME: agentDataHome,
  ECC_SESSION_RETENTION_DAYS: 'off',
};

function run(command, args, input) {
  const result = spawnSync(command, args, { env, input, encoding: 'utf8' });
  if (result.error) throw result.error;
  if (result.signal) throw new Error(`Shared hook ended with ${result.signal}`);
  process.stderr.write(result.stderr);
  if (result.status !== 0) process.exitCode = result.status;
  return result.stdout !== input ? result.stdout : '';
}

function runNode(id, script, profiles, input) {
  return run(process.execPath, [
    path.join(shared, 'hooks/node/run-with-flags.js'), id, `hooks/node/${script}.js`, profiles,
  ], input);
}

function runBash(script, input) {
  return run('bash', [path.join(shared, `hooks/${script}.sh`)], input);
}

function patchFiles(event) {
  const patch = event.tool_input?.command;
  if (typeof patch !== 'string') return [];
  const files = patch.matchAll(/^\*\*\* (?:(?:Add|Update|Delete) File|Move to): (.+)$/gm);
  return [...new Set(Array.from(files, match => path.resolve(event.cwd || process.cwd(), match[1])))];
}

function beforePatch(event) {
  const edits = patchFiles(event).map(file_path => ({ file_path }));
  if (edits.length === 0) return '';
  const input = JSON.stringify({ ...event, tool_name: 'MultiEdit', tool_input: { edits } });
  return runNode('pre:edit-write:gateguard-fact-force', 'gateguard-fact-force', 'standard,strict', input);
}

function afterPatch(event) {
  const messages = new Set();
  for (const file_path of patchFiles(event)) {
    const input = JSON.stringify({ ...event, tool_name: 'Edit', tool_input: { file_path } });
    for (const script of ['check-py', 'check-iac', 'check-docs']) {
      const result = runBash(script, input);
      if (result) messages.add(JSON.parse(result).hookSpecificOutput.additionalContext);
    }
  }
  if (messages.size === 0) return '';
  return JSON.stringify({
    hookSpecificOutput: { hookEventName: 'PostToolUse', additionalContext: [...messages].join('\n\n') },
  });
}

function guardBash(input) {
  const result = runBash('guard-bash', input);
  if (!result) return '';
  const response = JSON.parse(result);
  const output = response.hookSpecificOutput;
  if (output.permissionDecision === 'ask') {
    // Codex PreToolUse cannot open an approval prompt.
    output.permissionDecision = 'deny';
    output.permissionDecisionReason += ' Owner confirmation is required outside this hook.';
  }
  return JSON.stringify(response);
}

const input = readFileSync(0, 'utf8');
const mode = process.argv[2];
switch (mode) {
  case 'before-patch':
    process.stdout.write(beforePatch(JSON.parse(input)));
    break;
  case 'guard-bash':
    process.stdout.write(guardBash(input));
    break;
  case 'before-bash':
    process.stdout.write(runNode('pre:bash:gateguard-fact-force', 'gateguard-fact-force', 'standard,strict', input));
    break;
  case 'after-patch':
    process.stdout.write(afterPatch(JSON.parse(input)));
    break;
  case 'before-compaction':
    process.stdout.write(runNode('pre:compact', 'pre-compact', 'standard,strict', input));
    break;
  case 'session-start':
    process.stdout.write(runNode('session:start', 'session-start', 'minimal,standard,strict', input));
    break;
  default:
    throw new Error(`Unknown Codex hook mode: ${mode}`);
}
