'use strict';

const childProcess = require('node:child_process');
const {readFileSync} = require('node:fs');
const {setTimeout: sleep} = require('node:timers/promises');

// GitHub App ID for the check and bot account ID for the submitted review.
const appID = 347564;
const botID = 136622811;

function get(path, ...flags) {
  const endpoint = path === 'graphql' ? path : 'repos/' + process.env.GITHUB_REPOSITORY + path;
  // Use the Ubuntu runner's packaged CLI so PATH cannot redirect the token-bearing call.
  return childProcess.execFileSync('/usr/bin/gh', ['api', endpoint, ...flags], {
    encoding: 'utf8', maxBuffer: 32 * 1024 * 1024,
  }).trim();
}

function latestRun(api, head) {
  const result = JSON.parse(api('/commits/' + head +
    '/check-runs?app_id=' + appID + '&check_name=CodeRabbit&filter=latest'));
  return result.check_runs
    .filter(r => r.app?.id === appID && r.name === 'CodeRabbit' && r.head_sha === head)
    .sort((a, b) => b.id - a.id)[0];
}

function reviewedRange(body) {
  const range = /^Reviewing files that changed from the base of the PR and between ([0-9a-f]{40}) and ([0-9a-f]{40})\.$/gm;
  const matches = [...(body ?? '').matchAll(range)];
  if (matches.length === 1) return matches[0];
}

function coversPR(api, pr, match) {
  if (!match || match[2] !== pr.head.sha) return false;
  const start = match[1];
  if (start === pr.base.sha) return true;
  // The target may have advanced since the PR branched.
  return start === api('/compare/' + pr.base.sha +
    '...' + pr.head.sha, '--jq', '.merge_base_commit.sha');
}

// CodeRabbit replaces the in-progress range with a coverage marker on clean
// reviews. Read the bot's own revisions, never a range quoted in the summary.
const history = `query($id: ID!, $endCursor: String) {
  node(id: $id) {
    ... on IssueComment {
      body
      editor { ... on Bot { id } }
      userContentEdits(first: 100, after: $endCursor) {
        totalCount
        nodes { id editedAt editor { ... on Bot { id } } diff }
        pageInfo { hasNextPage endCursor }
      }
    }
  }
}`;

function walkthroughHistory(api, comment, bot) {
  const pages = JSON.parse(api('graphql', '-f', 'query=' + history, '-f', 'id=' + comment.node_id,
    '--paginate', '--slurp'));
  const revisions = [];
  for (const [index, page] of pages.entries()) {
    const current = page.data?.node;
    if (page.errors?.length || current?.editor?.id !== bot || current.body !== comment.body) return [];
    const edits = current.userContentEdits;
    if (edits.pageInfo?.hasNextPage !== (index < pages.length - 1)) return [];
    revisions.push(...edits.nodes);
  }
  // A deleted revision, truncated response or moving page boundary could
  // hide a conflicting scope even if another revision has the full range.
  if (revisions.some(edit => !edit?.id || typeof edit.diff !== 'string' || !edit.diff.trim())) return [];
  const unique = new Set(revisions.map(edit => edit.id));
  if (unique.size !== revisions.length ||
      pages.some(page => page.data.node.userContentEdits.totalCount !== revisions.length)) return [];
  return revisions;
}

// The check links to the PR with a scope key. The final walkthrough links
// that same key to the reviewed commit and the run ID from the progress edit.
function reviewTarget(pr, run, body) {
  const link = 'https://app.coderabbit.ai/change-stack/' + pr.base.repo?.full_name + '/pull/' + pr.number;
  const prefix = 'CodeRabbit Review: [Open CodeRabbit Review](' + link;
  const line = run.output.summary.split('\n').find(s => s.startsWith(prefix));
  const key = line?.slice(prefix.length).match(/^\?scope=([\w-]+)\)$/);
  if (!key) return;
  const target = '<!-- final_review_risk_target ' + link + '/commits/' + pr.head.sha + '/runs/';
  const targets = body.split('\n').filter(s => s.startsWith(target));
  if (targets.length !== 1) return;
  const match = targets[0].slice(target.length).match(/^([a-f0-9-]{36})\/overview\?scope=([\w-]+)(?:&| -->)/);
  if (match && match[2] === key[1]) return {id: match[1], line: targets[0]};
}

function reviewedWalkthrough(api, pr, run, comment) {
  const bot = comment.user?.node_id;
  if (!bot || comment.user.id !== botID || comment.user.type !== 'Bot' ||
      comment.performed_via_github_app?.id !== appID) return false;
  const head = pr.head.sha;
  const coverage = '<!-- final_review_risk_coverage:{"sourceCommitId":"' + head +
    '","coveredCommitId":"' + head + '","kind":"reviewed"} -->';
  if (!comment.body.startsWith('<!-- coderabbit-ai-generated:v1 -->') ||
      !comment.body.includes(coverage)) return false;

  const target = reviewTarget(pr, run, comment.body);
  if (!target) return false;
  const scope = verifiedScope(run, walkthroughHistory(api, comment, bot), bot, target, coverage);
  return coversPR(api, pr, scope);
}

const progressStart = '<!-- This is an auto-generated comment: review in progress by coderabbit.ai -->';
const progressEnd = '<!-- end of auto-generated comment: review in progress by coderabbit.ai -->';

function progressRange(body, identifier) {
  const sections = body.split(progressStart);
  if (sections.length !== 2) return;
  const block = sections[1].split(progressEnd);
  if (block.length === 2 && block[0].split('\n').includes(identifier)) return reviewedRange(block[0]);
}

function verifiedScope(run, revisions, bot, target, coverage) {
  // The range can be published before GitHub creates the check. Bind it
  // by review ID and require the subsequent completion during this check.
  const identifier = '- **Run ID**: `' + target.id + '`';
  const progress = revisions.filter(edit => edit.diff.includes(progressStart) && edit.diff.includes(identifier));
  console.log('CodeRabbit check ' + run.id + ' has ' + progress.length +
    ' matching progress reports in ' + revisions.length + ' walkthrough revisions');
  if (!progress.length || progress.some(edit => edit.editor?.id !== bot)) return;
  // Status refreshes are safe only if every report has the same exact range.
  const ranges = progress.map(edit => progressRange(edit.diff, identifier));
  const [scope] = ranges;
  if (!scope || ranges.some(range => range?.[0] !== scope[0])) return;
  // A refresh and completion can share a second. Still require an earlier
  // scope declaration and a distinct final revision with no progress block.
  const times = progress.map(edit => Date.parse(edit.editedAt));
  const first = Math.min(...times);
  const last = Math.max(...times);
  const completed = revisions.some(edit => {
    const time = Date.parse(edit.editedAt);
    return edit.editor?.id === bot && time > first && time >= last &&
      time >= Date.parse(run.started_at) && time <= Date.parse(run.completed_at) &&
      edit.diff.includes(coverage) && !edit.diff.includes(progressStart) &&
      edit.diff.split('\n').includes(target.line);
  });
  if (completed) return scope;
}

function matchesPullRequest(api, pr, run) {
  const matches = p => p.number === pr.number && p.head.sha === pr.head.sha && p.base.sha === pr.base.sha;
  if (!Array.isArray(run.pull_requests)) return false;
  if (run.pull_requests.length) return run.pull_requests.some(matches);
  // GitHub omits fork pushes from the check run's pull_requests array.
  const fork = pr.head.repo?.id;
  if (!fork || fork === pr.base.repo.id) return false;
  const current = JSON.parse(api('/pulls/' + pr.number));
  return current.head.repo?.id === fork && matches(current);
}

function hasFullReview(api, pr, run) {
  const reviews = JSON.parse(api('/pulls/' + pr.number + '/reviews?per_page=100',
    '--paginate', '--slurp')).flat().filter(r => r.user?.id === botID &&
      r.user.type === 'Bot' && r.commit_id === pr.head.sha);
  // Never override a submitted, dismissed or incremental review with a walkthrough.
  if (reviews.length) return reviews.some(r =>
    ['COMMENTED', 'APPROVED', 'CHANGES_REQUESTED'].includes(r.state) && coversPR(api, pr, reviewedRange(r.body)));

  if (!run.output?.summary?.startsWith('Result: Success - Review completed\n') ||
      !matchesPullRequest(api, pr, run)) return false;
  const comments = JSON.parse(api('/issues/' + pr.number + '/comments?per_page=100',
    '--paginate', '--slurp')).flat();
  return comments.some(comment => reviewedWalkthrough(api, pr, run, comment));
}

async function verify(pr, api = get, wait = sleep) {
  const head = pr.head.sha;
  for (let attempt = 0; attempt < 72; attempt++) {
    const run = latestRun(api, head);
    if (run?.status === 'completed') {
      if (run.conclusion !== 'success') throw new Error('CodeRabbit result was ' + run.conclusion);
      if (!hasFullReview(api, pr, run)) throw new Error('No full review range for this PR and commit');
      console.log('Verified CodeRabbit full review for ' + head);
      return;
    }
    if (!run && attempt >= 6) throw new Error('No CodeRabbit check for ' + head);
    await wait(15000);
  }
  throw new Error('Timed out waiting for CodeRabbit');
}

if (require.main === module) {
  const {pull_request: pr} = JSON.parse(readFileSync(process.env.GITHUB_EVENT_PATH));
  verify(pr).catch(error => {
    console.error('::error::' + error.message.split('\n')[0]);
    console.error('Request @coderabbitai full review when capacity is available. ' +
      'Re-run this job once the review finishes if needed.');
    process.exitCode = 1;
  });
}

module.exports = {verify};
