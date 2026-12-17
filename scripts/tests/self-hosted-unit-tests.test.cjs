// Run only on a GitHub-hosted runner. Exercise the actual github-script
// bodies with fixtures, without GitHub credentials, Redis or a self-hosted runner.
const { test } = require('node:test');
const assert = require('node:assert/strict');
const { execFileSync } = require('node:child_process');

function jobs(suffix) {
  const path = '.github/workflows/self-hosted-unit-tests' + suffix + '.yml';
  return JSON.parse(execFileSync('ruby', [
    '-ryaml', '-rjson', '-e', "puts JSON.generate(YAML.safe_load_file(ARGV[0])['jobs'])", path,
  ], { encoding: 'utf8' }));
}

const caller = jobs('-pr');
const reusable = jobs('');
const integration = 'integration/813-model-lifecycle';
const sha = 'a'.repeat(40);
const repo = 'HeartWise-AI/pacs-ai-backend';
const pr = {
  state: 'open', draft: false, number: 12,
  head: { sha, repo: { full_name: repo } }, base: { ref: integration },
};
const inputs = { pr_number: '12', expected_head_sha: sha };
const frozen = { MANUAL_HEAD: sha, MANUAL_BASE: integration };

async function run(job, live = pr, env = {}, manual = true, overrides = {}) {
  const context = {
    repo: { owner: 'HeartWise-AI', repo: 'pacs-ai-backend' },
    issue: { number: 12 }, ref: 'refs/heads/master',
    eventName: manual ? 'workflow_dispatch' : 'pull_request',
    payload: manual ? { inputs } : { pull_request: pr }, ...overrides,
  };
  const outputs = {};
  const core = {
    setOutput: (key, value) => { outputs[key] = value; },
    setFailed: msg => { outputs.error = msg; },
    summary: { addHeading() { return this; }, addCodeBlock() { return this; }, async write() {} },
  };
  const github = { rest: {
    pulls: { get: async ({ pull_number }) => {
      assert.equal(pull_number, 12);
      return { data: live };
    } },
    repos: { createCommitStatus: async status => { outputs.status = status; } },
  } };
  const script = job.steps.find(step => step.with?.script).with.script;
  const AsyncFunction = (async () => {}).constructor;
  const execute = new AsyncFunction('context', 'github', 'core', 'process', script);
  outputs.result = await execute(context, github, core, { env: { GITHUB_REPOSITORY: repo, ...env } });
  return outputs;
}

const gate = caller['current-head'];
const resolve = reusable['resolve-manual'];
const suite = reusable['unit-tests'];

test('both allowed bases support automatic and number-only manual runs', async () => {
  for (const ref of ['master', integration]) {
    const live = { ...pr, base: { ref } };
    const event = { payload: { pull_request: live } };
    assert.equal((await run(gate, live, {}, false, event)).result, 'true');
    assert.equal((await run(suite, live, {}, false, event)).head_sha, sha);
    const approved = await run(resolve, live, {}, true, { payload: { inputs: { pr_number: '12' } } });
    assert.equal(approved.head_sha, sha);
    assert.equal(approved.base_ref, ref);
    const result = await run(suite, live, { MANUAL_HEAD: approved.head_sha, MANUAL_BASE: approved.base_ref });
    assert.equal(result.validated, 'true');
    assert.equal(result.head_sha, sha);
  }
});

test('reject ineligible PRs before and after approval, including stale events', async () => {
  for (const change of [
    { state: 'closed' }, { draft: true }, { base: { ref: integration + '-other' } },
    { head: { ...pr.head, repo: null } }, { head: { sha, repo: { full_name: 'fork/repo' } } },
    { head: { ...pr.head, sha: 'b'.repeat(40) } },
  ]) {
    const live = { ...pr, ...change };
    assert.equal((await run(gate, live, {}, false)).result, 'false');
    await assert.rejects(run(resolve, live), /Ineligible/);
    await assert.rejects(run(suite, live, frozen), /no longer/);
    await assert.rejects(run(suite, live, {}, false), /no longer/);
  }
  const moved = { ...pr, base: { ref: 'master' } };
  await assert.rejects(run(suite, moved, frozen), /no longer/);
  await assert.rejects(run(suite, moved, {}, false), /no longer/);
  await assert.rejects(run(resolve, pr, {}, true, { ref: 'refs/heads/other' }), /Dispatch/);
  await assert.rejects(run(resolve, pr, {}, true, { payload: { inputs: { pr_number: '1e2' } } }), /Dispatch/);
});

test('manual status requires both a successful job and a successful test step', async () => {
  for (const [job, step, expected] of [
    ['success', 'success', 'success'], ['success', 'skipped', 'failure'],
    ['failure', 'success', 'failure'], ['cancelled', '', 'failure'],
  ]) {
    const result = await run(caller['report-manual'], pr, {
      APPROVED_SHA: sha, WORKFLOW_RESULT: job, TEST_RESULT: step,
    });
    assert.equal(result.status.sha, sha);
    assert.equal(result.status.state, expected);
    assert.equal(Boolean(result.error), expected === 'failure');
  }
});
