'use strict';

const assert = require('node:assert/strict');
const childProcess = require('node:child_process');
const test = require('node:test');
const {verify} = require('./coderabbit-review.cjs');

// Sanitized fields from a completed review on go-mink#351.
const base = '8790372331138478389017c5e319b060dd3ddd16';
const head = 'c49e66ef6dac53a476cc62752e8d033dba4cfb59';
const other = 'a'.repeat(40);
const pr = {number: 351, base: {sha: base, repo: {id: 1, full_name: 'owner/repo'}}, head: {sha: head, repo: {id: 1}}};
const run = {
  id: 2, app: {id: 347564}, name: 'CodeRabbit', head_sha: head,
  status: 'completed', conclusion: 'success',
};
const review = {
  user: {id: 136622811, type: 'Bot'}, commit_id: head, state: 'COMMENTED',
  body: 'Reviewing files that changed from the base of the PR and between ' +
    '8790372331138478389017c5e319b060dd3ddd16 and c49e66ef6dac53a476cc62752e8d033dba4cfb59.',
};

function check({runs = [run], reviews = [review], mergeBase = base, comments, pages, event = pr, livePR} = {}) {
  function api(path, ...flags) {
    if (path.startsWith('/commits/' + head + '/check-runs?')) {
      return JSON.stringify({check_runs: typeof runs === 'function' ? runs() : runs});
    }
    if (path === '/pulls/351') return JSON.stringify(livePR);
    if (path === '/pulls/351/reviews?per_page=100') {
      assert.deepEqual(flags, ['--paginate', '--slurp']);
      return JSON.stringify([[], reviews]);
    }
    if (path === '/issues/351/comments?per_page=100') {
      assert.deepEqual(flags, ['--paginate', '--slurp']);
      return JSON.stringify([[], comments]);
    }
    if (path === 'graphql') {
      assert.match(flags[1], /userContentEdits/);
      assert.deepEqual(flags.slice(2), ['-f', 'id=walkthrough', '--paginate', '--slurp']);
      return JSON.stringify(pages);
    }
    assert.equal(path, '/compare/' + base + '...' + head);
    assert.deepEqual(flags, ['--jq', '.merge_base_commit.sha']);
    return mergeBase;
  }
  return verify(event, api, async () => {});
}

test('uses the packaged GitHub CLI for both API calls', async t => {
  const exec = t.mock.method(childProcess, 'execFileSync', (file, [command, endpoint, ...flags]) => {
    assert.equal(file, '/usr/bin/gh');
    assert.equal(command, 'api');
    if (endpoint.includes('/commits/' + head + '/check-runs?')) {
      assert.deepEqual(flags, []);
      return JSON.stringify({check_runs: [run]});
    }
    assert.ok(endpoint.endsWith('/pulls/351/reviews?per_page=100'));
    assert.deepEqual(flags, ['--paginate', '--slurp']);
    return JSON.stringify([[review]]);
  });
  await verify(pr);
  assert.equal(exec.mock.callCount(), 2);
});

test('accepts a full review on a later page', () => check());
for (const state of ['APPROVED', 'CHANGES_REQUESTED']) {
  test('counts a completed ' + state + ' review independently of approval policy', () =>
    check({reviews: [{...review, state}]}));
}
test('waits for a delayed check and then for review completion', async () => {
  const polls = [[], [{...run, status: 'in_progress', conclusion: null}], [run]];
  await check({runs: () => polls.shift()});
  assert.equal(polls.length, 0);
});
test('accepts a successful retry after a quota reset', () =>
  check({runs: [{...run, id: 1, conclusion: 'neutral'}, run]}));
test('rejects a successful check without any review evidence', () =>
  assert.rejects(check({reviews: []}), /No full review range/));
test('accepts the PR merge base if the base branch advanced', () =>
  check({mergeBase: other, reviews: [{...review, body: review.body.replace(base, other)}]}));

for (const conclusion of ['neutral', 'skipped', 'failure', 'cancelled']) {
  test('rejects ' + conclusion + ' even after earlier success', () =>
    assert.rejects(check({runs: [run, {...run, id: 3, conclusion}]}), /result was/));
}

// CodeRabbit removes the review info block from the walkthrough on completion.
const bot = {id: 'bot-node'};
const completed = {
  ...run, started_at: '2026-12-30T01:57:35Z', completed_at: '2026-12-30T02:02:20Z',
  pull_requests: [pr], output: {summary: 'Result: Success - Review completed\n' +
    'CodeRabbit Review: [Open CodeRabbit Review](https://app.coderabbit.ai/change-stack/owner/repo/pull/351?scope=test)'},
};
const stamp = '<!-- coderabbit-ai-generated:v1 -->\n';
const reviewID = 'a6af4142-7ead-4a39-b9de-56c0b7ac7315';
const progress = {
  id: 'initial', editor: bot, editedAt: '2026-12-30T01:57:45Z',
  diff: stamp + '<!-- This is an auto-generated comment: review in progress by coderabbit.ai -->\n' +
    '- **Run ID**: `' + reviewID + '`\n' +
    review.body + '\n<!-- end of auto-generated comment: review in progress by coderabbit.ai -->',
};
const final = {
  id: 'final', editor: bot, editedAt: '2026-12-30T02:02:15Z',
  diff: stamp + '<!-- final_review_risk_coverage:{"sourceCommitId":"' + head +
    '","coveredCommitId":"' + head + '","kind":"reviewed"} -->\n' +
    '<!-- final_review_risk_target https://app.coderabbit.ai/change-stack/owner/repo/pull/351/commits/' +
    head + '/runs/' + reviewID + '/overview?scope=test&cs_focus=risk -->',
};
const walkthrough = {
  node_id: 'walkthrough', user: {...review.user, node_id: bot.id},
  performed_via_github_app: run.app, body: final.diff,
};

function historyPage(nodes, {totalCount = nodes.length, hasNextPage = false, ...current} = {}) {
  const pageInfo = {hasNextPage, endCursor: 'cursor'};
  const userContentEdits = {nodes, totalCount, pageInfo};
  return {data: {node: {body: final.diff, editor: bot, userContentEdits, ...current}}};
}

test('uses repository REST paths and the global GraphQL endpoint for a clean review', async t => {
  const repo = 'repos/' + process.env.GITHUB_REPOSITORY;
  const exec = t.mock.method(childProcess, 'execFileSync', (file, [command, endpoint, ...flags]) => {
    assert.equal(file, '/usr/bin/gh');
    assert.equal(command, 'api');
    if (endpoint.startsWith(repo + '/commits/' + head + '/check-runs?')) {
      assert.deepEqual(flags, []);
      return JSON.stringify({check_runs: [completed]});
    }
    if (endpoint === repo + '/pulls/351/reviews?per_page=100') {
      assert.deepEqual(flags, ['--paginate', '--slurp']);
      return '[[]]';
    }
    if (endpoint === repo + '/issues/351/comments?per_page=100') {
      assert.deepEqual(flags, ['--paginate', '--slurp']);
      return JSON.stringify([[], [walkthrough]]);
    }
    assert.equal(endpoint, 'graphql');
    assert.deepEqual(flags, ['-f', flags[1], '-f', 'id=walkthrough', '--paginate', '--slurp']);
    assert.match(flags[1], /^query=query\(\$id: ID!, \$endCursor: String\)/);
    assert.match(flags[1], /node\(id: \$id\)/);
    assert.match(flags[1], /userContentEdits\(first: 100, after: \$endCursor\)/);
    assert.match(flags[1], /pageInfo \{ hasNextPage endCursor \}/);
    return JSON.stringify([historyPage([final, progress])]);
  });
  await verify(pr);
  assert.equal(exec.mock.callCount(), 4);
});

function clean({runs = [completed], reviews = [], comment = {}, current = {}, event, livePR, pages,
  edits = [final, progress], mergeBase} = {}) {
  return check({runs, reviews, mergeBase, event, livePR, comments: [{...walkthrough, ...comment}],
    pages: pages ?? [historyPage(edits, {body: comment.body ?? final.diff, ...current})]});
}
test('checks the exact in-progress range and subsequent completion of a clean review', () => clean());
const refresh = {...progress, id: 'refresh', editedAt: '2026-12-30T01:59:00Z', diff: progress.diff + '\nStatus updated'};
const firstPage = historyPage([final], {totalCount: 2, hasNextPage: true});
test('finds the authenticated range on a later page of edits', () =>
  clean({pages: [firstPage, historyPage([progress], {totalCount: 2})]}));
test('accepts bot status refreshes with identical ranges regardless of edit order', () =>
  clean({edits: [refresh, final, progress]}));
test('allows a refresh in the same second as a distinct completion after the original scope', () =>
  clean({edits: [{...refresh, editedAt: final.editedAt}, final, progress]}));
test('links the scope by review ID when the check starts after the progress edit', () =>
  clean({edits: [final, {...progress, editedAt: '2026-12-30T01:57:33Z'}]}));
test('checks the merge base for a clean review when the base advanced', () =>
  clean({mergeBase: other, edits: [final, {...progress, diff: progress.diff.replace(base, other)}]}));

const forkPR = {...pr, head: {sha: head, repo: {id: 2}}};
const forkRun = {runs: [{...completed, pull_requests: []}], event: forkPR, livePR: forkPR};
test('confirms an unassociated fork check against the live PR', () => clean(forkRun));
for (const [name, params] of [
  ['empty history', {pages: []}],
  ['truncated history', {current: {hasNextPage: true}}],
  ['inconsistent count', {current: {totalCount: 3}}],
  ['overlapping pages', {pages: [historyPage([final, progress], {totalCount: 3, hasNextPage: true}),
    historyPage([progress], {totalCount: 3})]}],
  ['later page with conflicting scope', {pages: [historyPage([final, progress], {totalCount: 3, hasNextPage: true}),
    historyPage([{...refresh, diff: refresh.diff.replace(base, other)}], {totalCount: 3})]}],
  ['partial GraphQL result', {pages: [{...historyPage([final, progress]), errors: [{message: 'incomplete'}]}]}],
  ['editor changed between pages', {pages: [firstPage, historyPage([progress], {totalCount: 2, editor: null})]}],
  ['different fork', {...forkRun, livePR: pr}],
  ['updated fork', {...forkRun, livePR: {...forkPR, head: {...forkPR.head, sha: other}}}],
  ['unassociated same-repo check', {...forkRun, event: pr}],
  ['absent PR metadata', {runs: [{...completed, pull_requests: null}]}],
  ['missing output', {runs: [{...completed, output: null}]}],
  ['incomplete result', {runs: [{...completed, output: {
    summary: completed.output.summary.replace('Review completed', 'Review in progress'),
  }}]}],
  ['different PR', {runs: [{...completed, pull_requests: [{...pr, number: 350}]}]}],
  ['different PR base', {runs: [{...completed, pull_requests: [{...pr, base: {...pr.base, sha: other}}]}]}],
  ['different PR head', {runs: [{...completed, pull_requests: [{...pr, head: {...pr.head, sha: other}}]}]}],
  ['different PR link', {runs: [{...completed, output: {summary: completed.output.summary.replace('351', '3510')}}]}],
  ['different app', {comment: {performed_via_github_app: {id: 1}}}],
  ['different author', {comment: {user: {...walkthrough.user, id: 1}}}],
  ['non-bot author', {comment: {user: {...walkthrough.user, type: 'User'}}}],
  ['missing bot identity', {comment: {user: review.user}}],
  ['missing generated prefix', {comment: {body: final.diff.slice(stamp.length)}}],
  ['missing reviewed marker', {comment: {body: final.diff.replace('"reviewed"', '"pending"')}}],
  ['different editor', {current: {editor: {id: 'someone'}}}],
  ['changed comment', {current: {body: 'updated'}}],
  ['different scope editor', {edits: [final, {...progress, editor: null}]}],
  ['untrusted completion', {edits: [{...final, editor: null}, progress]}],
  ['deleted progress edit', {edits: [final, {...progress, diff: null}]}],
  ['unreadable revision alongside valid evidence', {edits: [final, progress, {...refresh, diff: null}]}],
  ['empty revision alongside valid evidence', {edits: [final, progress, {...refresh, diff: ' '}]}],
  ['missing revision identity', {edits: [final, progress, {...refresh, id: null}]}],
  ['different coverage', {comment: {body: final.diff.replace(head, other)}}],
  ['different run', {edits: [final, {...progress, diff: progress.diff.replace(reviewID, 'other')}]}],
  ['different completion scope', {edits: [{...final, diff: final.diff.replace('scope=test', 'scope=other')}, progress]}],
  ['different scope key', {runs: [{...completed, output: {summary: completed.output.summary.replace('test', 'other')}}]}],
  ['missing target', {comment: {body: final.diff.split('<!-- final_review_risk_target')[0]}}],
  ['stale completion', {runs: [{...completed, started_at: '2026-12-30T02:02:18Z'}]}],
  ['late completion', {edits: [{...final, editedAt: '2026-12-30T02:03:00Z'}, progress]}],
  ['conflicting refresh', {edits: [final, progress, {...refresh, diff: refresh.diff.replace(base, other)}]}],
  ['untrusted refresh', {edits: [final, progress, {...refresh, editor: null}]}],
  ['late refresh', {edits: [final, progress, {...refresh, editedAt: '2026-12-30T02:02:19Z'}]}],
  ['no earlier scope', {edits: [final, {...progress, editedAt: final.editedAt}]}],
  ['progress carrying completion markers', {edits: [progress, {...final, diff: refresh.diff + '\n' + final.diff}]}],
  ['ambiguous markers', {edits: [final, {...progress, diff: progress.diff.repeat(2)}]}],
  ['missing scope', {edits: [final]}],
  ['missing proof of completion', {edits: [progress]}],
  ['range in summary only', {edits: [final, {...progress, diff: progress.diff.replace(review.body, '') + '\n' + review.body}]}],
  ['incremental', {edits: [final, {...progress, diff: progress.diff.replace(base, other)}]}],
  ['wrong end', {edits: [final, {...progress, diff: progress.diff.replace(head, other)}]}],
  ['dismissed review', {reviews: [{...review, state: 'DISMISSED'}]}],
  ['incremental submission', {reviews: [{...review, body: review.body.replace(base, other)}]}],
]) {
  test('rejects walkthrough - ' + name, () => assert.rejects(clean(params), /No full review range/));
}

for (const [name, runs] of [
  ['absent', []],
  ['another app', [{...run, app: {id: 1}}]],
  ['another commit', [{...run, head_sha: other}]],
  ['security only', [{...run, name: 'CodeRabbit Security'}]],
]) {
  test('missing review check - ' + name, () =>
    assert.rejects(check({runs}), /No CodeRabbit check/));
}
test('stops waiting for an unfinished review', () =>
  assert.rejects(check({runs: [{...run, status: 'in_progress'}]}), /Timed out/));

for (const [name, changes] of [
  ['missing range', {body: ''}],
  ['conflicting ranges', {body: review.body + '\n' + review.body.replace(base, other)}],
  ['unknown format', {body: review.body.replace('Reviewing files', 'Reviewed files')}],
  ['incremental', {body: review.body.replace(base, other)}],
  ['wrong end', {body: review.body.replace(head, other)}],
  ['stale commit', {commit_id: other}],
  ['dismissed', {state: 'DISMISSED'}],
  ['another bot', {user: {id: 1, type: 'Bot'}}],
]) {
  test('rejects review - ' + name, () =>
    assert.rejects(check({reviews: [{...review, ...changes}]}), /No full review range/));
}
