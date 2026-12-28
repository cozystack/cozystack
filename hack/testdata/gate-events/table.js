// Runs the guards and scripts of pull-requests.yaml and e2e-fork.yaml, as
// written, against tables of events. Called by hack/gate-events.bats.
const fs = require('fs');
const path = require('path');
const { execFileSync } = require('child_process');

const [table, dir] = process.argv.slice(2);
const workflow = (name) => JSON.parse(fs.readFileSync(path.join(dir, name), 'utf8'));
const AsyncFunction = Object.getPrototypeOf(async () => {}).constructor;

// GitHub's expression syntax is JavaScript but for `labels.*.name` and names
// with a dash.
const evaluate = (expr, ctx) => {
  const js = expr.replace(/\.\*\.name/g, '.map(x => x.name)').replace(/\.([a-z_]\w*(?:-\w+)+)/g, '["$1"]');
  const scope = {
    contains: (list, item) => (list || []).includes(item), fromJSON: JSON.parse,
    cancelled: () => false, always: () => true, format: (f, x) => f.replace('{0}', x), github: {}, needs: {}, steps: {}, runner: {}, ...ctx,
  };
  return new Function(...Object.keys(scope), `return (${js})`)(...Object.values(scope));
};
const interpolate = (text, ctx) => String(text).replace(/\$\{\{([\s\S]*?)\}\}/g, (_, e) => evaluate(e, ctx) ?? '');
const holds = (cond, ctx) => (cond === undefined ? true : Boolean(evaluate(String(cond).replace(/^\s*\$\{\{|\}\}\s*$/g, ''), ctx)));
// A job sees only the dependencies it declares, and without a status function
// in its `if` it needs all of them to succeed.
const inJob = (wf, name, ctx) => ({ ...ctx, needs: Object.fromEntries([].concat(wf.jobs[name].needs || []).map((n) => [n, ctx.needs[n]])) });
const starts = (wf, name, ctx) => {
  const { if: cond } = wf.jobs[name], own = inJob(wf, name, ctx);
  return (/\b(always|cancelled|failure|success)\(\)/.test(cond || '') || Object.values(own.needs).every((n) => n.result === 'success'))
    && holds(cond, own);
};

const runScript = async (step, ctx, rest, extra = {}) => {
  const outputs = {}, posted = [];
  const env = { RUNNER_TEMP: process.env.RUNNER_TEMP };
  for (const [k, v] of Object.entries(step.env || {})) env[k] = interpolate(v, ctx);
  const github = { rest: { ...rest, repos: { ...rest.repos,
    createCommitStatus: async (s) => {
      if (s.description.length > 140) throw new Error(`description over 140 characters: ${s.description}`);
      posted.push({ context: s.context, state: s.state, description: s.description, created_at: T(40) });
    } } },
    paginate: async (call, args) => (await call(args)).data };
  const core = { info() {}, warning() {}, setFailed() {}, setOutput: (k, v) => { outputs[k] = String(v); } };
  const exec = { exec: async (cmd, args, o) => o.listeners.stdout(execFileSync(cmd, args)) };
  const args = { github, core, exec, require, process: { env }, console: { log() {} },
    context: { repo: { owner: 'cozystack', repo: 'cozystack' }, runId: 1, serverUrl: 'https://github.com', ...extra } };
  await new AsyncFunction(...Object.keys(args), step.with.script)(...Object.values(args));
  return { outputs, posted };
};

const HEAD = 'a'.repeat(40), OLD = 'b'.repeat(40);
const T = (minute, second = 0) => new Date(Date.UTC(2026, 0, 1, 12, minute, second)).toISOString().replace('.000Z', 'Z');
const PERMISSION = { maintainer: 'write', admin: 'admin', triager: 'read', member: 'read', author: 'read' };
const permissionOf = async ({ username }) => {
  if (!PERMISSION[username]) throw new Error('404');
  return { data: { permission: PERMISSION[username] } };
};
const fails = async () => { throw new Error('502'); };
const labels = (names) => names.map((name) => ({ name }));
const e2eStatus = (posted, prior) => posted.filter((s) => s.context === 'E2E Tests').pop() || prior;

// ---- pull-requests.yaml ----------------------------------------------------

const sameRepo = async (o) => {
  const wf = workflow('pull-requests.json');
  const e = { event: 'pull_request', action: 'synchronize', labels: [], base: 'main', number: 42, state: 'open',
    code: true, build: 'success', suite: 'success', candidate: 'success', prior: null, ...o };
  const payload = {
    action: e.action, label: { name: e.label }, review: {},
    pull_request: { number: e.number, state: e.state, labels: labels(e.labels), user: { login: e.fork ? 'author' : 'cozystack-ci[bot]' },
      base: { ref: e.base }, head: { sha: HEAD, ref: 'release-1.9.0', repo: { fork: Boolean(e.fork) } } },
  };
  if (e.review) {
    const [state, login, association = 'MEMBER', commit = HEAD] = e.review;
    Object.assign(payload, { action: 'submitted', review: { state, commit_id: commit, user: { login }, author_association: association } });
    e.event = 'pull_request_review';
  }
  if (!wf.on[e.event].types.includes(payload.action)) return { got: 'no run', status: e.prior };
  const ctx = { github: { event_name: e.event, workflow: 'w', event: payload }, needs: {}, steps: {} };
  for (const job of Object.keys(wf.jobs)) ctx.needs[job] = { result: 'skipped', outputs: {} };

  // Every run that publishes shares one group, whatever event it came from.
  const noop = interpolate(wf.concurrency.group, ctx) !== `pr-w-${e.number}`;
  const plan = holds(wf.jobs.plan.if, ctx);
  if (noop === plan) return { got: `noop=${noop} but plan runs=${plan}` };
  if (!plan) {
    const stray = Object.keys(wf.jobs).filter((n) => starts(wf, n, ctx));
    return { got: stray.length ? `plan skipped, still runs ${stray}` : 'ignored', status: e.prior };
  }

  const posted = [];
  const rest = { repos: { getCollaboratorPermissionLevel: permissionOf,
    getCombinedStatusForRef: e.broken ? fails : async () => ({ data: { statuses: [e2eStatus(posted, e.prior)].filter(Boolean) } }) } };
  const extra = { eventName: e.event, payload };
  const [decide, open] = ['heavy', undefined].map((id) => wf.jobs.plan.steps.find((s) => s.with && s.with.script && s.id === id));
  // A re-run of one job keeps the outputs of the `plan` it does not repeat.
  const planOutputs = { ...e.plan };
  if (!e.plan) {
    ctx.steps = { heavy: await runScript(decide, ctx, rest, extra),
      p: { outputs: { code: String(e.code), worker_upgrade: 'required' } } };
    if (!e.openerFails && holds(open.if, ctx)) posted.push(...(await runScript(open, ctx, rest, extra)).posted);
    for (const [k, v] of Object.entries(wf.jobs.plan.outputs)) planOutputs[k] = interpolate(v, ctx);
  }
  ctx.needs.plan = { result: 'success', outputs: planOutputs };

  const release = e.labels.includes('release');
  if (e.code && !release) ctx.needs.finalize.result = e.build;
  for (const job of ['verify-release-candidate', 'resolve_assets']) if (starts(wf, job, ctx)) ctx.needs[job].result = e.candidate;
  const sandboxes = Object.keys(wf.jobs).filter((n) => wf.jobs[n]['runs-on'] === wf.jobs.e2e['runs-on'] && starts(wf, n, ctx));
  const candidates = wf.jobs.finalize.steps.find((s) => s.id === 'worker_upgrade_candidates');
  if (ctx.needs.finalize.result === 'success' && holds(candidates.if, inJob(wf, 'finalize', ctx)) !== sandboxes.includes('e2e-worker-upgrade')) {
    return { got: 'worker upgrade candidates and the job that installs them disagree' };
  }
  if (sandboxes.includes('e2e')) ctx.needs.e2e.result = e.suite;
  if (!e.cancelled && starts(wf, 'e2e-report', ctx)) {
    posted.push(...(await runScript(wf.jobs['e2e-report'].steps[0], inJob(wf, 'e2e-report', ctx), rest, extra)).posted);
  }
  const status = e2eStatus(posted, e.prior);
  const kept = status === e.prior ? 'unchanged' : status.state;
  const selects = holds(wf.jobs.e2e.steps.find((s) => s.name === 'Select E2E tests').if, ctx);
  const full = interpolate(wf.jobs.e2e.steps.find((s) => s.env && s.env.FULL_E2E).env.FULL_E2E, ctx) === 'true';
  if (selects === full) return { got: `selects suites=${selects} but full=${full}` };
  return { got: `${sandboxes.map((n) => n.replace('e2e-worker-upgrade', 'upgrade')).join('+') || 'no suite'}, ${kept}${sandboxes.length && full ? ', full' : ''}`, status, plan: planOutputs };
};

const approve = { review: ['approved', 'maintainer'] };
const promote = { labels: ['release'] };
const label = (name, also = []) => ({ action: 'labeled', label: name, labels: [name, ...also] });
const LONG = `feat/${'x'.repeat(200)}`;

const sameRepoTable = async () => {
  const after = async (o) => (await sameRepo(o)).status;
  const green = await after(approve);
  const running = await after({ ...approve, cancelled: true });
  const { plan } = await sameRepo({});
  return [
    ['push', {}, 'no suite, pending'],
    ['approval', approve, 'e2e+upgrade, success'],
    ['approval by an admin', { review: ['approved', 'admin'] }, 'e2e+upgrade, success'],
    ['approval, suite fails', { ...approve, suite: 'failure' }, 'e2e+upgrade, failure'],
    ['approval, build fails', { ...approve, build: 'failure' }, 'no suite, failure'],
    ['approval without write access', { review: ['approved', 'triager', 'COLLABORATOR'] }, 'no suite, pending'],
    ['approval by an org member who can only read', { review: ['approved', 'member'] }, 'no suite, pending'],
    ['approval, permission lookup fails', { review: ['approved', 'unknown'] }, 'no suite, pending'],
    ['approval of an older commit', { review: ['approved', 'maintainer', 'MEMBER', OLD] }, 'no suite, pending'],
    ['approval by an outsider', { review: ['approved', 'author', 'CONTRIBUTOR'] }, 'ignored'],
    ['approval of a closed pull request', { ...approve, state: 'closed' }, 'ignored'],
    ['changes requested', { review: ['changes_requested', 'maintainer'] }, 'ignored'],
    ['review comment', { review: ['commented', 'maintainer'] }, 'ignored'],
    ['e2e/run', label('e2e/run'), 'e2e+upgrade, success'],
    ['e2e/full', label('e2e/full'), 'e2e+upgrade, success, full'],
    ['push with e2e/run still on', { labels: ['e2e/run'] }, 'no suite, pending'],
    ['any other label', label('kind/bug'), 'ignored'],

    ['second approval after green', { ...approve, prior: green }, 'no suite, unchanged'],
    ['reopen after green', { action: 'reopened', prior: green }, 'no suite, unchanged'],
    ['second approval, status lookup fails', { ...approve, prior: green, broken: true }, 'e2e+upgrade, success'],
    ['e2e/run after green', { ...label('e2e/run'), prior: green }, 'e2e+upgrade, success'],
    ['approval after red', { ...approve, prior: await after({ ...approve, suite: 'failure' }) }, 'e2e+upgrade, success'],
    ['approval after a base change', { ...approve, prior: await after({ ...approve, base: 'feat/parent' }) }, 'e2e+upgrade, success'],
    ['approval over the green of another pull request', { ...approve, prior: await after({ ...approve, number: 7 }) }, 'e2e+upgrade, success'],
    ['one job of the push re-run after green', { plan, prior: green }, 'no suite, unchanged'],
    ['one job of the push re-run while the suite runs', { plan, prior: running }, 'no suite, pending'],
    ['push over a foreign green, opener fails', { openerFails: true, prior: await after({ ...approve, number: 7 }) }, 'no suite, pending'],
    ['push over the green of another pull request', { prior: await after({ ...approve, number: 142 }) }, 'no suite, pending'],
    ['second approval, long base name', { ...approve, base: LONG, prior: await after({ ...approve, base: LONG }) }, 'no suite, unchanged'],
    ['approval after a change between long base names', { ...approve, base: `${LONG}y`, prior: await after({ ...approve, base: LONG }) }, 'e2e+upgrade, success'],

    // A run cancels the live one of the same pull request before it can decide.
    ['approval without write access while the suite runs', { review: ['approved', 'member'], prior: running }, 'e2e+upgrade, success'],
    ['push run repeated while the suite runs', { prior: running }, 'e2e+upgrade, success'],
    ['push while the suite of another pull request runs', { prior: await after({ ...approve, number: 7, cancelled: true }) }, 'no suite, pending'],

    ['docs-only push', { code: false }, 'no suite, success'],
    ['docs-only approval', { ...approve, code: false }, 'no suite, success'],
    ['approval once a docs-only diff has code', { ...approve, prior: await after({ code: false }) }, 'e2e+upgrade, success'],

    ['promotion', { action: 'labeled', label: 'release', ...promote }, 'no suite, success'],
    ['promotion, candidate does not verify', { action: 'labeled', label: 'release', ...promote, candidate: 'failure' }, 'no suite, failure'],
    ['promotion, approval', { ...approve, ...promote }, 'no suite, success'],
    ['promotion, review comment', { review: ['commented', 'maintainer'], ...promote }, 'ignored'],
    ['promotion, e2e/run', label('e2e/run', ['release']), 'e2e, success'],
    ['promotion, e2e/full and the suite fails', { ...label('e2e/full', ['release']), suite: 'failure' }, 'e2e, failure, full'],
    ['promotion, push with e2e/full on', { labels: ['release', 'e2e/full'] }, 'no suite, pending'],

    // The fork's own run builds only; e2e-fork.yaml does the rest.
    ['fork push', { fork: true }, 'no suite, unchanged'],
    ['fork approval', { ...approve, fork: true }, 'no suite, unchanged'],
    ['release label on a fork', { ...label('release'), fork: true }, 'ignored'],
  ].map(([name, o, want]) => [name, () => sameRepo(o), want]);
};

// ---- e2e-fork.yaml ---------------------------------------------------------

const PR_WORKFLOW = fs.readFileSync('.github/workflows/pull-requests.yaml', 'utf8');
const RELEASE_WORKFLOW = PR_WORKFLOW.replace(/^ {2}pull_request_review:$/m, '  other:');

const fork = async (o) => {
  const wf = workflow('e2e-fork.json');
  const e = { event: 'pull_request', actor: 'author', at: T(30), conclusion: 'success', base: 'main', number: 77,
    from: 'someone/cozystack', others: [], moved: false, labels: [], reviews: [], labelled: [], seen: [T(0), T(30)], files: ['packages/apps/x/values.yaml'],
    artifacts: ['pr-patch'], planned: 'success', suite: 'success', publish: 'success', prior: null, baseWorkflow: PR_WORKFLOW, ...o };
  // A review run names the base repository as its head repository.
  const runFrom = e.event === 'pull_request_review' ? 'cozystack/cozystack' : e.from;
  const run = { id: 5, event: e.event, conclusion: e.conclusion, actor: { login: e.actor }, created_at: e.at, workflow_id: 9,
    head_sha: HEAD, head_branch: 'fix', head_repository: { full_name: runFrom }, repository: { full_name: 'cozystack/cozystack' } };
  const ctx = { github: { event: { workflow_run: run } }, needs: {}, steps: {} };
  if (!holds(wf.jobs.resolve.if, ctx)) return { got: 'ignored', status: e.prior };

  const pr = { number: e.number, labels: labels(e.labels), base: { ref: e.base },
    head: { sha: HEAD, ref: 'fix', repo: { full_name: e.from } } };
  const list = (data) => async () => ({ data });
  const rest = {
    pulls: { list: e.broken === 'pulls' ? fails : list([pr, { ...pr, number: 1, head: { ...pr.head, sha: OLD } },
      ...e.others.map((full_name, i) => ({ ...pr, number: 500 + i, head: { ...pr.head, repo: { full_name } } }))]),
      get: async () => ({ data: { ...pr, head: { ...pr.head, sha: e.moved ? OLD : HEAD } } }),
      listReviews: list(e.reviews.map(([login, state, at, commit = HEAD], id) => ({ id, user: { login }, state, submitted_at: at, commit_id: commit }))),
      listFiles: e.broken === 'files' ? fails : list(e.files.map((filename) => ({ filename }))) },
    issues: { listEvents: list(e.labelled.map(([name, login, at]) => ({ event: 'labeled', label: { name }, actor: { login }, created_at: at }))) },
    actions: { listJobsForWorkflowRun: list([{ name: 'Plan build', conclusion: e.planned }]),
      listWorkflowRunArtifacts: list(e.artifacts.map((name) => ({ name }))),
      listWorkflowRuns: list(e.seen.map((at, i) => ({ created_at: at, head_repository: { full_name: i ? e.from : e.firstFrom || e.from }, head_branch: 'fix' }))) },
    repos: { listCommitStatusesForRef: e.broken === 'statuses' ? fails : list(e.prior ? [e.prior] : []),
      getCollaboratorPermissionLevel: permissionOf,
      getContent: e.broken === 'content' ? fails : async ({ ref }) => { if (ref !== `refs/heads/${e.base}`) throw new Error(`read ${ref}`); return { data: e.baseWorkflow }; } },
  };
  const resolved = await runScript(wf.jobs.resolve.steps.find((s) => s.id === 'r'), ctx, rest);
  const posted = resolved.posted;
  const outputs = {};
  ctx.steps = { r: resolved };
  for (const [k, v] of Object.entries(wf.jobs.resolve.outputs)) outputs[k] = interpolate(v, ctx);
  ctx.needs = { resolve: { result: 'success', outputs }, publish: { result: 'skipped' }, e2e: { result: 'skipped' } };
  const suite = [];
  for (const [job, result] of [['publish', e.publish], ['e2e', e.suite]]) {
    if (starts(wf, job, ctx)) { suite.push(job); ctx.needs[job].result = result; }
  }
  if (!e.cancelled && starts(wf, 'report', ctx)) posted.push(...(await runScript(wf.jobs.report.steps[0], inJob(wf, 'report', ctx), rest)).posted);
  const selects = holds(wf.jobs.e2e.steps.find((s) => s.id === 'select').if, inJob(wf, 'e2e', ctx));
  if (selects === (outputs.full_e2e === 'true')) return { got: `selects suites=${selects} but full=${outputs.full_e2e}` };
  // A run that built nothing must not cancel the live run on the same head.
  const apart = interpolate(wf.concurrency.group, ctx) !== `e2e-fork-${HEAD}`;
  if (apart !== !['success', 'failure'].includes(e.conclusion)) return { got: `own concurrency group=${apart}` };
  const status = e2eStatus(posted, e.prior);
  const kept = status === e.prior ? 'unchanged' : status.state;
  return { got: `${suite.join('+') || 'no suite'}, ${kept}${outputs.full_e2e === 'true' ? ', full' : ''}`, status };
};

const review = (actor, reviews, o) => ({ event: 'pull_request_review', actor, reviews, ...o });
const approval = review('maintainer', [['maintainer', 'APPROVED', T(30)]]);
const pressed = (name, at = T(29, 58), o = {}) => ({ actor: 'maintainer', labels: [name], labelled: [[name, 'maintainer', at]], ...o });
const release = { base: 'release-1.8', baseWorkflow: RELEASE_WORKFLOW };

const forkTable = async () => {
  const after = async (o) => (await fork(o)).status;
  const green = await after(approval);
  const red = await after({ ...approval, suite: 'failure' });
  const running = await after({ ...pressed('e2e/run'), cancelled: true });
  const RUN = 'publish+e2e, success', WAIT = 'no suite, pending';
  return [
    ['push', {}, WAIT],
    ['approval', approval, RUN],
    ['approval, suite fails', { ...approval, suite: 'failure' }, 'publish+e2e, failure'],
    ['approval, publish fails', { ...approval, publish: 'failure' }, 'publish, failure'],
    ['approval, build fails', { ...approval, conclusion: 'failure' }, 'no suite, failure'],
    ['approval, build left no artifact', { ...approval, artifacts: [] }, 'no suite, failure'],
    ['approved head, build re-run after a failure', { reviews: [['maintainer', 'APPROVED', T(20)]], prior: await after({ ...approval, conclusion: 'failure' }) }, RUN],
    ['push, build fails', { conclusion: 'failure' }, WAIT],
    ['approval without write access', review('triager', [['triager', 'APPROVED', T(30)]]), WAIT],
    ['approval of an older commit', review('maintainer', [['maintainer', 'APPROVED', T(30), OLD]]), WAIT],
    ['push run that finishes after the approval', { reviews: [['maintainer', 'APPROVED', T(31)]] }, RUN],
    ['approval taken back', review('maintainer', [['maintainer', 'APPROVED', T(20)], ['maintainer', 'CHANGES_REQUESTED', T(30)]]), WAIT],
    ["approval followed by the reviewer's comment", review('maintainer', [['maintainer', 'APPROVED', T(29)], ['maintainer', 'COMMENTED', T(30)]]), RUN],
    ["author's comment after red", { ...review('author', [['maintainer', 'APPROVED', T(20)], ['author', 'COMMENTED', T(30)]]), prior: red }, 'no suite, unchanged'],
    ['push run repeated after red', { reviews: [['maintainer', 'APPROVED', T(20)]], prior: red }, 'no suite, unchanged'],
    ['approval after red', { ...approval, prior: red }, RUN],
    ['push run repeated after red and a newer approval', { reviews: [['maintainer', 'APPROVED', T(50)]], prior: red }, RUN],
    ['push run repeated while the suite runs', { prior: running }, RUN],
    ['push run while the suite of another pull request runs', { number: 7, prior: running }, WAIT],
    ['approval with another fork pull request on this head', { ...approval, others: ['other/cozystack'], prior: green }, 'no suite, failure'],
    ['approval with a same-repo pull request on this head', { ...approval, others: ['cozystack/cozystack'], prior: green }, 'no suite, unchanged'],
    ['review of a same-repo pull request', { ...approval, from: 'cozystack/cozystack' }, 'no suite, unchanged'],
    ['push to a same-repo pull request', { from: 'cozystack/cozystack' }, 'ignored'],

    ['e2e/run', pressed('e2e/run'), RUN],
    ['e2e/full', pressed('e2e/full'), `${RUN}, full`],
    ['full-e2e on main', pressed('full-e2e'), WAIT],
    ['approval with full-e2e on, main', { ...approval, labels: ['full-e2e'] }, RUN],
    ['push right after somebody else pressed e2e/run', { labelled: [['e2e/run', 'maintainer', T(29, 58)]] }, WAIT],
    ['e2e/run pressed long before the run', pressed('e2e/run', T(20)), WAIT],
    ['e2e/run pressed on the head before this one', pressed('e2e/run', T(29), { seen: [T(30)] }), WAIT],
    ['e2e/run pressed when only another fork had this head', pressed('e2e/run', T(29), { firstFrom: 'other/cozystack' }), WAIT],
    ['discarded label', { conclusion: 'success', planned: 'skipped' }, 'no suite, unchanged'],
    ['cancelled run', { ...approval, conclusion: 'cancelled' }, 'no suite, unchanged'],
    ['run waiting for workflow approval', { ...approval, conclusion: 'action_required' }, 'no suite, unchanged'],

    ['second approval after green', { ...approval, prior: green }, 'no suite, unchanged'],
    ['push run repeated after green', { prior: green }, 'no suite, unchanged'],
    ['approval after a base change', { ...approval, prior: await after({ ...approval, base: 'feat/parent' }) }, RUN],
    ['approval over the green of another pull request', { ...approval, prior: await after({ ...approval, number: 7 }) }, RUN],
    ['second approval, long base name', { ...approval, base: LONG, prior: await after({ ...approval, base: LONG }) }, 'no suite, unchanged'],
    ['approval after a change between long base names', { ...approval, base: `${LONG}y`, prior: await after({ ...approval, base: LONG }) }, RUN],
    ['lookup fails over the green of another pull request', { broken: 'statuses', prior: await after({ ...approval, number: 7 }) }, WAIT],
    ['e2e/full after green, lookup fails', { ...pressed('e2e/full'), broken: 'content', prior: green }, WAIT],
    ['push run repeated after green, lookup fails', { broken: 'files', prior: green }, 'no suite, unchanged'],
    ['review run, pull request lookup fails', { ...approval, broken: 'pulls', prior: green }, 'no suite, unchanged'],

    ['docs-only push', { files: ['docs/a.md'] }, 'no suite, success'],
    ['docs-only head pushed during the lookup', { files: ['docs/a.md'], moved: true }, WAIT],
    ['approval once a docs-only diff has code', { ...approval, prior: await after({ files: ['docs/a.md'] }) }, RUN],

    // A release line whose workflow has no review trigger.
    ['release line, push', release, RUN],
    ['release line, push with full-e2e on', { ...release, labels: ['full-e2e'] }, `${RUN}, full`],
    ["release line, author's comment", { ...review('author', [['author', 'COMMENTED', T(30)]]), ...release }, WAIT],
  ].map(([name, o, want]) => [name, () => fork(o), want]);
};

(async () => {
  let failed = 0;
  for (const [name, run, want] of await (table === 'fork' ? forkTable : sameRepoTable)()) {
    let got;
    try { ({ got } = await run()); } catch (err) { got = `threw ${err.message}`; }
    if (got !== want) { failed += 1; console.log(`FAIL: ${name}: want "${want}", got "${got}"`); }
  }
  process.exitCode = failed ? 1 : 0;
})();
