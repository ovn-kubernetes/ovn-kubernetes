const assert = require('node:assert/strict');
const fs = require('node:fs');
const { test } = require('node:test');
const areaMerge = require('./area-merge');

const botLogin = process.env.BOT_LOGIN || 'ovn-kubernetes-merge-bot[bot]';
const waitingComment = sha => ({ user: { login: botLogin, type: 'Bot' }, body: `<!-- area-merge-sha:${sha} -->` });

/** A successful check run of a GitHub Actions job. */
const actionsCheck = name =>
  ({ name, app: { slug: 'github-actions' }, status: 'completed', conclusion: 'success' });

/**
 * Mock GitHub for an open fork PR whose head commit "approved-sha" passed CI
 * and that an area maintainer approves with /area-maintainer-approved. Tests
 * change the returned state to describe a scenario, then deliver an event
 * with run().
 */
function fixture(t) {
  t.mock.method(fs, 'readFileSync', () =>
    '# Test area (Area Maintainer: @maintainer)\n/test/e2e/ @maintainer\n');
  const headRepository = { id: 1234, owner: { login: 'author' } };
  const pr = {
    number: 6981, state: 'open', user: { login: 'author' },
    base: { ref: 'master' }, changed_files: 1,
    head: { sha: 'approved-sha', ref: 'test-branch', repo: headRepository },
  };
  const command = {
    user: { login: 'maintainer', type: 'User' }, body: '/area-maintainer-approved',
    created_at: '2026-10-27T12:00:00Z',
  };
  const comments = [command];
  const checks = [actionsCheck('e2e')];
  // GitHub returns state "pending" with total_count 0 when a commit has no commit statuses.
  const status = { state: 'pending', total_count: 0, statuses: [] };
  // The ovn-ci run that tested the head. Runs for fork PRs list no pull requests.
  const workflowRun = {
    head_sha: pr.head.sha, pull_requests: [], head_repository: headRepository, head_branch: pr.head.ref,
  };
  const repository = {
    mergeQueue: null,
    pullRequest: {
      id: 'pr-id', headRefOid: pr.head.sha, baseRefName: pr.base.ref,
      mergeQueueEntry: null, timelineItems: { nodes: [] },
    },
  };
  const enqueue = t.mock.fn(async () => {
    repository.pullRequest.mergeQueueEntry = { id: 'entry-id' };
    return { enqueuePullRequest: { mergeQueueEntry: repository.pullRequest.mergeQueueEntry } };
  });
  const github = {
    graphql: t.mock.fn(async (query, variables) =>
      query.includes('mutation') ? enqueue(variables) : { repository }),
    rest: {
      repos: { getCombinedStatusForRef: async () => ({ data: status }) },
      pulls: {
        list() {},
        get: async () => ({ data: pr }),
        listFiles: async () => ({ data: [{ filename: 'test/e2e/kubevirt.go' }] }),
        merge: t.mock.fn(async () => ({ data: { merged: true } })),
      },
      issues: {
        listComments: async () => ({ data: comments }),
        createComment: t.mock.fn(async ({ body }) => {
          const comment = { user: { login: botLogin, type: 'Bot' }, body };
          comments.push(comment);
          return { data: comment };
        }),
      },
      checks: {
        listForRef: async () => ({ data: { check_runs: checks, total_count: checks.length } }),
      },
    },
    // Like GitHub, only return the open PRs of the queried source branch.
    paginate: async (endpoint, query) =>
      query.head === `${pr.head.repo.owner.login}:${pr.head.ref}` ? [pr] : [],
  };
  const core = { info() {}, setFailed: message => assert.fail(message) };
  const run = eventName => areaMerge({
    github, core,
    context: {
      eventName,
      repo: { owner: 'ovn-kubernetes', repo: 'ovn-kubernetes' },
      payload: eventName === 'issue_comment'
        ? { comment: command, issue: { number: pr.number } }
        : { [eventName]: workflowRun },
    },
  });
  return {
    pr, comments, checks, status, workflowRun, github, core, repository,
    enqueue, merge: github.rest.pulls.merge, run,
  };
}

/** Start with a queue-enabled target and both required summaries passing. */
function queueFixture(t) {
  const f = fixture(t);
  f.repository.mergeQueue = { id: 'queue-id' };
  f.checks.push(actionsCheck('CI Summary'), actionsCheck('DPU CI Summary'));
  return f;
}

/** Report one commit status in the given state, as a non-Actions CI system would. */
function setCommitStatus(f, state) {
  Object.assign(f.status, { state, total_count: 1, statuses: [{ context: 'external-ci', state }] });
}

// What an approval does with the CI results reported for the approved head:
// how many merges it attempts and what the bot replies on the PR.
for (const [outcome, setup, merges, reply] of [
  ['merges when check runs passed and there are no commit statuses',
    () => {}, 1, /^PR merged by area maintainer @maintainer/],
  ['waits when CI has not reported anything yet',
    f => { f.checks.length = 0; }, 0, /^<!-- area-merge-sha:approved-sha -->.*- `\(no CI results reported yet\)`$/s],
  ['waits when only helper jobs and other Apps have reported', f => {
    f.checks.splice(0, 1, actionsCheck('labeler'), { ...actionsCheck('CodeRabbit'), app: { slug: 'coderabbitai' } });
  }, 0, /^<!-- area-merge-sha:approved-sha -->.*- `\(no CI results reported yet\)`$/s],
  ['waits for a pending commit status',
    f => setCommitStatus(f, 'pending'), 0, /^<!-- area-merge-sha:approved-sha -->.*- `external-ci`$/s],
  ['is blocked by a failed commit status',
    f => setCommitStatus(f, 'failure'), 0, /CI checks have failed:\n- `external-ci`\n/],
  ['is blocked by a failed check run',
    f => { f.checks[0].conclusion = 'failure'; }, 0, /CI checks have failed:\n- `e2e`\n/],
]) {
  test(`approval ${outcome}`, async t => {
    const f = fixture(t);
    setup(f);
    await f.run('issue_comment');
    assert.equal(f.merge.mock.callCount(), merges);
    assert.match(f.comments.at(-1).body, reply);
  });
}

test('fork approval waits for CI, then the ovn-ci completion finds the PR and merges it', async t => {
  const f = fixture(t);
  f.checks[0].status = 'in_progress';
  await f.run('issue_comment');
  assert.equal(f.merge.mock.callCount(), 0);
  assert.match(f.comments.at(-1).body, /^<!-- area-merge-sha:approved-sha -->/);

  f.checks[0].status = 'completed';
  await f.run('workflow_run');
  assert.equal(f.merge.mock.callCount(), 1);
  assert.equal(f.merge.mock.calls[0].arguments[0].sha, 'approved-sha');
});

// A completion only finishes an approval that the bot recorded for the PR's current head.
for (const [reason, setup] of [
  ['there is no waiting comment', () => {}],
  ['the waiting comment is for an older head', f => { f.comments.push(waitingComment('old-sha')); }],
  ['a human posted the waiting comment',
    f => { f.comments.push({ ...waitingComment('approved-sha'), user: { login: 'author', type: 'User' } }); }],
  ['the completed run tested an older head',
    f => { f.comments.push(waitingComment('approved-sha')); f.workflowRun.head_sha = 'old-sha'; }],
]) {
  test(`ovn-ci completion does not merge when ${reason}`, async t => {
    const f = fixture(t);
    setup(f);
    const posted = f.comments.length;
    await f.run('workflow_run');
    assert.equal(f.merge.mock.callCount(), 0);
    assert.equal(f.comments.length, posted);
  });
}

test('approval merges when CI completes just before the waiting comment is published', async t => {
  const f = fixture(t);
  f.checks[0].status = 'in_progress';
  const createComment = f.github.rest.issues.createComment;
  t.mock.method(f.github.rest.issues, 'createComment', async params => {
    // The completion is handled first, finds no waiting comment and leaves the PR alone.
    if (params.body.startsWith('<!-- area-merge-sha:')) {
      f.checks[0].status = 'completed';
      await f.run('workflow_run');
      assert.equal(f.merge.mock.callCount(), 0);
    }
    return createComment(params);
  });

  await f.run('issue_comment');
  assert.equal(f.merge.mock.callCount(), 1);
  assert.match(f.comments.at(-1).body, /^PR merged by area maintainer @maintainer/);
});

test('enqueues the approved head once when the target branch has a queue', async t => {
  const f = queueFixture(t);
  await f.run('issue_comment');
  assert.equal(f.github.graphql.mock.calls[0].arguments[1].branch, 'master');
  assert.match(f.github.graphql.mock.calls[1].arguments[0], /expectedHeadOid: \$sha/);
  assert.deepEqual(f.enqueue.mock.calls[0].arguments[0], { id: 'pr-id', sha: 'approved-sha' });
  assert.match(f.comments.at(-1).body, /^PR queued/);
  await f.run('issue_comment');
  assert.equal(f.enqueue.mock.callCount(), 1);
  assert.equal(f.merge.mock.callCount(), 0);
});

for (const [reason, setup, message] of [
  ['file list is incomplete', f => { f.pr.changed_files = 2; }, /Cannot verify all changed files/],
  ['queue lookup fails', f => {
    f.github.graphql.mock.mockImplementation(async () => { throw new Error('permission denied'); });
  }, /permission denied/],
  ['head changes', f => { f.repository.pullRequest.headRefOid = 'new-sha'; }, /head or target branch changed/],
  ['target changes', f => { f.repository.pullRequest.baseRefName = 'release'; }, /head or target branch changed/],
  ['enqueue fails', f => {
    f.enqueue.mock.mockImplementation(async () => { throw new Error('missing reviews'); });
  }, /missing reviews/],
  ['enqueue returns no entry', f => {
    f.enqueue.mock.mockImplementation(async () => ({ enqueuePullRequest: { mergeQueueEntry: null } }));
  }, /did not return a merge queue entry/],
]) {
  test(`no direct merge or success report if ${reason}`, async t => {
    const f = queueFixture(t);
    setup(f);
    t.mock.method(f.core, 'setFailed', () => {});
    await f.run('issue_comment');
    assert.match(f.core.setFailed.mock.calls[0].arguments[0], message);
    assert.equal(f.merge.mock.callCount(), 0);
    assert.doesNotMatch(f.comments.at(-1).body, /^PR queued/);
  });
}

for (const [reason, setup, reply] of [
  ['self-approval', f => { f.comments[0].user.login = 'author'; }, /your own PR/],
  ['files outside the area', f => {
    f.github.rest.pulls.listFiles = async () => ({ data: [{ filename: 'CODEOWNERS' }] });
  }, /not listed as an Area Maintainer/],
  ['a rename into the area', f => {
    f.github.rest.pulls.listFiles = async () => ({
      data: [{ filename: 'test/e2e/kubevirt.go', previous_filename: 'outside.go' }],
    });
  }, /outside\.go/],
  ['a failed job', f => { f.checks[0].conclusion = 'failure'; }, /CI checks have failed/],
  ['a failed status', f => setCommitStatus(f, 'failure'), /external-ci/],
]) {
  test(`queue rejects ${reason}`, async t => {
    const f = queueFixture(t);
    setup(f);
    await f.run('issue_comment');
    assert.equal(f.enqueue.mock.callCount() + f.merge.mock.callCount(), 0);
    assert.match(f.comments.at(-1).body, reply);
  });
}

for (const name of ['CI Summary', 'DPU CI Summary']) {
  for (const status of ['in_progress', 'completed']) {
    test(`direct merge ignores staged ${name} when ${status}`, async t => {
      const f = fixture(t);
      f.checks.push({ ...actionsCheck(name), status, conclusion: 'failure' });
      await f.run('issue_comment');
      assert.equal(f.merge.mock.callCount(), 1);
    });
  }

  for (const conclusion of ['failure', 'skipped', 'neutral']) {
    test(`queue rejects ${name} with conclusion ${conclusion}`, async t => {
      const f = queueFixture(t);
      f.checks.find(c => c.name === name).conclusion = conclusion;
      await f.run('issue_comment');
      assert.match(f.comments.at(-1).body, /CI checks have failed/);
      assert.ok(f.comments.at(-1).body.includes(name));
      assert.equal(f.enqueue.mock.callCount() + f.merge.mock.callCount(), 0);
    });
  }

  test(`a fork PR waits for a missing ${name} and enqueues when its workflow completes`, async t => {
    const f = queueFixture(t);
    const [summary] = f.checks.splice(f.checks.findIndex(c => c.name === name), 1);
    await f.run('issue_comment');
    assert.match(f.comments.at(-1).body, /will enqueue/);
    assert.ok(f.comments.at(-1).body.includes(name));
    assert.equal(f.enqueue.mock.callCount(), 0);
    summary.status = 'in_progress';
    f.checks.push(summary);
    await f.run('workflow_run');
    assert.equal(f.enqueue.mock.callCount(), 0);
    summary.status = 'completed';
    await f.run('workflow_run');
    assert.equal(f.enqueue.mock.callCount(), 1);
    assert.equal(f.merge.mock.callCount(), 0);
  });
}

test('staged summaries alone do not count as CI for direct merges', async t => {
  const f = fixture(t);
  f.checks.splice(0, 1, actionsCheck('CI Summary'), actionsCheck('DPU CI Summary'));
  await f.run('issue_comment');
  assert.equal(f.merge.mock.callCount(), 0);
  assert.match(f.comments.at(-1).body, /no CI results reported/);
});

for (const event of ['workflow_run', 'check_suite']) {
  test(`${event} after queue removal requires a new command`, async t => {
    const f = queueFixture(t);
    if (event === 'check_suite') f.workflowRun.pull_requests = [{ number: f.pr.number }];
    f.checks[0].status = 'in_progress';
    await f.run('issue_comment');
    f.checks[0].status = 'completed';
    await f.run(event);
    assert.equal(f.enqueue.mock.callCount(), 1);

    f.repository.pullRequest.mergeQueueEntry = null;
    f.repository.pullRequest.timelineItems.nodes = [{ createdAt: '2026-10-27T12:02:00Z' }];
    await f.run(event);
    assert.equal(f.enqueue.mock.callCount(), 1);
    f.comments[0].created_at = '2026-10-27T12:03:00Z';
    await f.run('issue_comment');
    assert.equal(f.enqueue.mock.callCount(), 2);
    assert.equal(f.merge.mock.callCount(), 0);
  });
}

test('a failed confirmation comment does not report an enqueue failure', async t => {
  const f = queueFixture(t);
  t.mock.method(f.github.rest.issues, 'createComment', async () => { throw new Error('comment failed'); });
  await assert.rejects(f.run('issue_comment'), /comment failed/);
  assert.equal(f.enqueue.mock.callCount(), 1);
  assert.equal(f.github.rest.issues.createComment.mock.callCount(), 1);
});

test('queue check suites do not resume PR approvals', async t => {
  const f = queueFixture(t);
  f.comments.push(waitingComment(f.pr.head.sha));
  f.workflowRun.pull_requests = [{ number: f.pr.number }];
  f.workflowRun.head_branch = 'gh-readonly-queue/master/pr-6981-sha';
  await f.run('check_suite');
  assert.equal(f.github.graphql.mock.callCount(), 0);
});

test('a push while posting the waiting comment invalidates the immediate recheck', async t => {
  const f = queueFixture(t);
  f.checks[0].status = 'in_progress';
  const createComment = f.github.rest.issues.createComment;
  t.mock.method(f.github.rest.issues, 'createComment', async params => {
    f.pr.head.sha = f.repository.pullRequest.headRefOid = 'new-sha';
    f.checks[0].status = 'completed';
    return createComment(params);
  });

  await f.run('issue_comment');
  assert.match(f.comments.at(-1).body, /^<!-- area-merge-sha:approved-sha -->/);
  assert.equal(f.enqueue.mock.callCount() + f.merge.mock.callCount(), 0);
});
