const fs = require('fs');

/**
 * Handle /area-maintainer-approved and resume pending approvals after CI.
 * Verify file ownership and checks for the approved head before merging
 * directly or submitting it to the target branch's merge queue.
 */
module.exports = async ({ github, context, core }) => {
  // Comments created by this workflow are posted under the GitHub App
  // identity (e.g. "ovn-kubernetes-merge-bot[bot]"), NOT "github-actions[bot]".
  // Unlike the default GITHUB_TOKEN, comments created with an App token DO
  // trigger new issue_comment workflow runs, so the bot must be able to
  // recognize its own comments to avoid reacting to them in a loop.
  const botLogin = process.env.BOT_LOGIN || 'ovn-kubernetes-merge-bot[bot]';

  // --- Determine which PRs to process and who triggered ---
  let pullNumbers = [];
  let commenter = null;

  if (context.eventName === 'issue_comment') {
    // Defense in depth (the workflow `if` also enforces this): only accept
    // the command at the start of a comment authored by a human. Bot
    // status/error messages merely mentioning the command must never be
    // treated as a merge request.
    const comment = context.payload.comment;
    if (comment.user.type === 'Bot' ||
        !comment.body.trim().startsWith('/area-maintainer-approved')) {
      core.info('Ignoring comment: authored by a bot or not a /area-maintainer-approved command');
      return;
    }
    pullNumbers.push(context.payload.issue.number);
    commenter = comment.user.login.toLowerCase();
  } else if (context.eventName === 'check_suite' || context.eventName === 'workflow_run') {
    const source = context.payload[context.eventName];
    // Queue checks validate the combined candidate. Only PR checks can resume an approval.
    if (source.head_branch?.startsWith('gh-readonly-queue/')) return;
    for (const pr of (source.pull_requests || [])) {
      pullNumbers.push(pr.number);
    }
    // A workflow run for a fork PR lists no pull requests. Find the open PR
    // from the run's source branch and require it to still be at the SHA
    // that was tested.
    if (pullNumbers.length === 0 && context.eventName === 'workflow_run' &&
        source.head_repository?.owner?.login && source.head_branch) {
      const candidates = await github.paginate(github.rest.pulls.list, {
        owner: context.repo.owner,
        repo: context.repo.repo,
        state: 'open',
        head: `${source.head_repository.owner.login}:${source.head_branch}`,
        per_page: 100,
      });
      // The head query is owner:branch, so also verify the repository identity.
      pullNumbers = candidates.filter(pr =>
        pr.head.repo?.id === source.head_repository.id &&
        pr.head.ref === source.head_branch && pr.head.sha === source.head_sha
      ).map(pr => pr.number);
    }
  }

  if (pullNumbers.length === 0) {
    core.info('No pull requests to process');
    return;
  }

  // --- Parse CODEOWNERS ---
  // Extracts two things:
  //   1. Pattern rules: which users are listed on each file pattern line (for review assignment)
  //   2. Area maintainers: parsed from section header comments matching
  //      "Area Maintainer: @user1 @user2" — only these users can trigger merges
  const codeownersContent = fs.readFileSync('CODEOWNERS', 'utf8');
  const rules = [];
  let currentAreaMaintainers = [];

  for (const line of codeownersContent.split('\n')) {
    const trimmed = line.trim();

    // Parse area maintainer(s) from section header comments
    // Format: # ... (Area Maintainer: @user1 @user2)
    const maintainerMatch = trimmed.match(/Area Maintainer[s]?:\s*((?:@[\w-]+[\s,]*)+)/i);
    if (maintainerMatch) {
      currentAreaMaintainers = maintainerMatch[1]
        .match(/@[\w-]+/g)
        .map(u => u.replace('@', '').toLowerCase());
      continue;
    }

    if (!trimmed || trimmed.startsWith('#')) continue;
    const parts = trimmed.split(/\s+/);
    if (parts.length < 2) continue;
    const pattern = parts[0];
    if (pattern === '*') continue;
    const owners = parts.slice(1).map(o => o.replace('@', '').toLowerCase());
    rules.push({ pattern, owners, areaMaintainers: [...currentAreaMaintainers] });
  }

  function matchPattern(pattern, filePath) {
    const normalizedFile = '/' + filePath;
    if (pattern.endsWith('/')) {
      return normalizedFile.startsWith(pattern) ||
             normalizedFile === pattern.slice(0, -1);
    }
    return normalizedFile === pattern;
  }

  // Last matching rule wins, mirroring CODEOWNERS precedence.
  function findAreaMaintainers(filePath) {
    let maintainers = null;
    for (const rule of rules) {
      if (matchPattern(rule.pattern, filePath)) {
        maintainers = rule.areaMaintainers;
      }
    }
    return maintainers;
  }

  async function fetchAllComments(prNumber) {
    const allComments = [];
    let page = 1;
    while (true) {
      const { data: comments } = await github.rest.issues.listComments({
        owner: context.repo.owner,
        repo: context.repo.repo,
        issue_number: prNumber,
        per_page: 100,
        page: page,
      });
      if (comments.length === 0) break;
      allComments.push(...comments);
      if (comments.length < 100) break;
      page++;
    }
    return allComments;
  }

  // --- Process each PR ---
  let recheckSHA;
  for (const prNumber of pullNumbers) {
    core.info(`Processing PR #${prNumber}`);

    const { data: pr } = await github.rest.pulls.get({
      owner: context.repo.owner,
      repo: context.repo.repo,
      pull_number: prNumber,
    });

    if (pr.state !== 'open') {
      core.info(`PR #${prNumber} is ${pr.state}, skipping`);
      continue;
    }

    // A push while the bot posts its waiting comment must not transfer
    // the approval to the new head during the immediate recheck.
    if (recheckSHA && pr.head.sha !== recheckSHA) {
      core.info(`PR #${prNumber} changed while waiting for CI, skipping`);
      continue;
    }

    // Prevent PR authors from merging their own PRs
    const prAuthor = pr.user.login.toLowerCase();
    if (commenter && commenter === prAuthor) {
      core.info(`PR #${prNumber} author ${prAuthor} cannot approve their own PR`);
      await github.rest.issues.createComment({
        owner: context.repo.owner,
        repo: context.repo.repo,
        issue_number: prNumber,
        body: `@${commenter} you cannot use \`/area-maintainer-approved\` on your own PR. ` +
          `Another area maintainer or a repo maintainer must approve and merge it.`,
      });
      continue;
    }

    // For CI completion retries, find who previously ran /area-maintainer-approved
    let requestComment = context.payload.comment;
    let allComments = null;
    if (!commenter) {
      allComments = await fetchAllComments(prNumber);
      requestComment = [...allComments]
        .reverse()
        .find(c => c.body.trim().startsWith('/area-maintainer-approved') &&
                   c.user.type !== 'Bot' &&
                   c.user.login.toLowerCase() !== prAuthor);
    }

    if (!requestComment) {
      core.info(`No /area-maintainer-approved request found for PR #${prNumber}, skipping`);
      continue;
    }

    // For CI completion retries, verify the bot posted a "waiting" comment for the current head SHA.
    // If new commits were pushed after approval, the SHA won't match and we skip
    // to prevent merging code the area maintainer never reviewed.
    if (context.eventName !== 'issue_comment') {
      if (!allComments) allComments = await fetchAllComments(prNumber);
      const waitingMarker = `<!-- area-merge-sha:${pr.head.sha} -->`;
      const isWaiting = allComments.some(c =>
        c.user.login === botLogin &&
        c.body.includes(waitingMarker)
      );
      if (!isWaiting) {
        core.info(`PR #${prNumber} has no waiting marker for current SHA ${pr.head.sha}, skipping`);
        continue;
      }
    }

    const requester = requestComment.user.login.toLowerCase();
    core.info(`/area-maintainer-approved requested by: ${requester}`);

    // Get changed files (paginate for large PRs)
    const changedFiles = [];
    let page = 1;
    while (true) {
      const { data: files } = await github.rest.pulls.listFiles({
        owner: context.repo.owner,
        repo: context.repo.repo,
        pull_number: prNumber,
        per_page: 100,
        page: page,
      });
      if (files.length === 0) break;
      changedFiles.push(...files);
      if (files.length < 100) break;
      page++;
    }

    // GitHub caps the file list at 3,000 entries. Only authorize a PR
    // when we can verify the full diff, including both paths of a rename.
    if (changedFiles.length !== pr.changed_files) {
      core.setFailed(`Cannot verify all changed files for PR #${prNumber}`);
      continue;
    }
    const paths = changedFiles.flatMap(f =>
      f.previous_filename ? [f.previous_filename, f.filename] : [f.filename]);
    core.info(`Changed paths (${paths.length}): ${paths.join(', ')}`);

    // Check authorization: requester must be an area maintainer for ALL changed files
    const unauthorizedFiles = [];
    for (const file of paths) {
      const maintainers = findAreaMaintainers(file);
      if (!maintainers || !maintainers.includes(requester)) {
        unauthorizedFiles.push(file);
      }
    }

    if (unauthorizedFiles.length > 0) {
      core.info(`Unauthorized files: ${unauthorizedFiles.join(', ')}`);
      await github.rest.issues.createComment({
        owner: context.repo.owner,
        repo: context.repo.repo,
        issue_number: prNumber,
        body: `@${requester} cannot merge this PR via \`/area-maintainer-approved\`.\n\n` +
          `You are not listed as an Area Maintainer for the following files in \`CODEOWNERS\`:\n` +
          unauthorizedFiles.map(f => `- \`${f}\``).join('\n') +
          `\n\nOnly area maintainers (listed in the \`Area Maintainer:\` section header in CODEOWNERS) can trigger merges. ` +
          `A repo maintainer from \`ovn-kubernetes-committers\` is required to merge this PR.`,
      });
      continue;
    }

    // A failed lookup must never select the direct-merge path.
    let queueEnabled;
    let queuePR;
    try {
      const { repository } = await github.graphql(`
        query($owner: String!, $repo: String!, $branch: String!, $number: Int!) {
          repository(owner: $owner, name: $repo) {
            mergeQueue(branch: $branch) { id }
            pullRequest(number: $number) {
              id
              headRefOid
              baseRefName
              mergeQueueEntry { id }
              timelineItems(last: 1, itemTypes: [ADDED_TO_MERGE_QUEUE_EVENT, REMOVED_FROM_MERGE_QUEUE_EVENT]) {
                nodes {
                  ... on AddedToMergeQueueEvent { createdAt }
                  ... on RemovedFromMergeQueueEvent { createdAt }
                }
              }
            }
          }
        }
      `, { ...context.repo, branch: pr.base.ref, number: prNumber });
      queueEnabled = repository.mergeQueue !== null;
      queuePR = repository.pullRequest;
      if (queuePR.headRefOid !== pr.head.sha || queuePR.baseRefName !== pr.base.ref) {
        throw new Error('PR head or target branch changed; run /area-maintainer-approved again');
      }
    } catch (e) {
      core.setFailed(`Cannot determine merge queue state for PR #${prNumber}: ${e.message}`);
      continue;
    }

    if (queuePR.mergeQueueEntry) {
      core.info(`PR #${prNumber} is already queued`);
      continue;
    }
    // A waiting comment authorizes the initial enqueue only. A later CI event
    // must not requeue a PR that failed validation or was deliberately removed.
    const lastQueueEvent = queuePR.timelineItems.nodes[0];
    if (lastQueueEvent && new Date(lastQueueEvent.createdAt) >= new Date(requestComment.created_at)) {
      core.info(`PR #${prNumber} needs a new /area-maintainer-approved request after leaving the queue`);
      continue;
    }

    // Check CI status
    const ref = pr.head.sha;

    const allCheckRuns = [];
    let checkPage = 1;
    while (true) {
      const { data } = await github.rest.checks.listForRef({
        owner: context.repo.owner,
        repo: context.repo.repo,
        ref: ref,
        per_page: 100,
        page: checkPage,
      });
      allCheckRuns.push(...data.check_runs);
      if (allCheckRuns.length >= data.total_count) break;
      checkPage++;
    }

    // Deduplicate check runs by name, keeping only the most recent per name.
    // GitHub returns all runs for a SHA including stale ones from earlier
    // workflow invocations (e.g. cancelled runs before a close/reopen retry).
    const summaries = ['CI Summary', 'DPU CI Summary'];
    const latestByName = new Map();
    for (const run of allCheckRuns) {
      // Staged summaries must not count as evidence that CI has started.
      if (!queueEnabled && summaries.includes(run.name)) continue;
      const existing = latestByName.get(run.name);
      const runTime = new Date(run.started_at || run.created_at || 0).getTime();
      const existingTime = existing ? new Date(existing.started_at || existing.created_at || 0).getTime() : 0;
      if (!existing || runTime > existingTime) {
        latestByName.set(run.name, run);
      }
    }
    const checkRuns = Array.from(latestByName.values());

    const { data: combinedStatus } = await github.rest.repos.getCombinedStatusForRef({
      owner: context.repo.owner,
      repo: context.repo.repo,
      ref: ref,
    });

    const pendingChecks = [];
    const failedChecks = [];

    // A summary can be absent until its dependencies finish. Even docs-only
    // PRs must report both summaries before entering the queue.
    if (queueEnabled) {
      for (const name of summaries) {
        const run = latestByName.get(name);
        if (run?.app?.slug !== 'github-actions' || run.status !== 'completed') {
          pendingChecks.push(name);
        } else if (run.conclusion !== 'success') {
          failedChecks.push(name);
        }
      }
    }

    for (const run of checkRuns) {
      if (run.name === 'area-merge' || summaries.includes(run.name)) continue;
      if (run.status !== 'completed') {
        pendingChecks.push(run.name);
      } else if (run.conclusion !== 'success' && run.conclusion !== 'neutral' && run.conclusion !== 'skipped') {
        failedChecks.push(run.name);
      }
    }

    // Gate on the aggregate state first — it covers ALL commit statuses
    // regardless of pagination, so we never miss a failure or pending status.
    // Then iterate the (possibly partial) statuses array for detailed names.
    // GitHub reports state "pending" with total_count 0 for a commit that has
    // no commit statuses at all, only check runs: nothing is pending then.
    if (combinedStatus.state === 'failure') {
      for (const status of combinedStatus.statuses) {
        if (status.state === 'failure' || status.state === 'error') {
          failedChecks.push(status.context);
        }
      }
      if (failedChecks.length === 0) {
        failedChecks.push('(commit status failure — details may be on a later page)');
      }
    } else if (combinedStatus.state === 'pending' && combinedStatus.total_count > 0) {
      for (const status of combinedStatus.statuses) {
        if (status.state === 'pending') {
          pendingChecks.push(status.context);
        } else if (status.state === 'failure' || status.state === 'error') {
          failedChecks.push(status.context);
        }
      }
      if (pendingChecks.length === 0 && failedChecks.length === 0) {
        pendingChecks.push('(commit status pending — details may be on a later page)');
      }
    }

    // With no commit statuses, wait until CI has reported a check run (e.g.
    // right after a push) rather than merge untested code. The bot's own
    // check, the label and review helper jobs, and checks of other Apps such
    // as CodeRabbit or DCO can all exist before CI has started.
    const helperChecks = new Set(['area-merge', 'labeler', 'approval-labeler', 'review']);
    const ciReported = checkRuns.some(run =>
      run.app?.slug === 'github-actions' && !helperChecks.has(run.name));
    if (combinedStatus.total_count === 0 && !ciReported) {
      pendingChecks.push('(no CI results reported yet)');
    }

    if (failedChecks.length > 0) {
      core.info(`Failed checks: ${failedChecks.join(', ')}`);
      await github.rest.issues.createComment({
        owner: context.repo.owner,
        repo: context.repo.repo,
        issue_number: prNumber,
        body: `Cannot merge via \`/area-maintainer-approved\`: the following CI checks have failed:\n` +
          failedChecks.map(c => `- \`${c}\``).join('\n') +
          `\n\nPlease fix the failures and run \`/area-maintainer-approved\` again.`,
      });
      continue;
    }

    if (pendingChecks.length > 0) {
      core.info(`Pending checks: ${pendingChecks.join(', ')}`);

      const shaMarker = `<!-- area-merge-sha:${ref} -->`;
      if (!allComments) allComments = await fetchAllComments(prNumber);
      const alreadyWaiting = allComments.some(c =>
        c.user.login === botLogin &&
        c.body.includes(shaMarker)
      );
      if (!alreadyWaiting) {
        await github.rest.issues.createComment({
          owner: context.repo.owner,
          repo: context.repo.repo,
          issue_number: prNumber,
          body: `${shaMarker}\nArea maintainer @${requester} has approved this PR via \`/area-maintainer-approved\`. ` +
            `Waiting on CI checks to complete — will ${queueEnabled ? 'enqueue' : 'merge'} automatically when all checks pass.\n\n` +
            `Pending checks:\n` +
            pendingChecks.map(c => `- \`${c}\``).join('\n'),
        });
        // CI may have completed while this comment was not visible yet; the
        // completion retry then skipped the PR and nothing else will merge
        // it. Process the PR once more now that the comment exists.
        if (!recheckSHA) {
          recheckSHA = ref;
          pullNumbers.push(prNumber);
        }
      }
      continue;
    }

    // All checks passed and the requester is authorized. GitHub still enforces
    // branch protections, including native review requirements, at this step.
    const operation = queueEnabled ? 'enqueue' : 'merge';
    core.info(`All checks passed. Will ${operation} PR #${prNumber}`);
    try {
      if (queueEnabled) {
        const { enqueuePullRequest } = await github.graphql(`
          mutation($id: ID!, $sha: GitObjectID!) {
            enqueuePullRequest(input: {pullRequestId: $id, expectedHeadOid: $sha}) {
              mergeQueueEntry { id }
            }
          }
        `, { id: queuePR.id, sha: ref });
        if (!enqueuePullRequest?.mergeQueueEntry) {
          throw new Error('GitHub did not return a merge queue entry');
        }
      } else {
        await github.rest.pulls.merge({
          owner: context.repo.owner,
          repo: context.repo.repo,
          pull_number: prNumber,
          sha: ref,
          merge_method: 'merge',
          commit_title: `Merge pull request #${prNumber} (/area-maintainer-approved by @${requester})`,
        });
      }
    } catch (e) {
      core.setFailed(`Failed to ${operation} PR #${prNumber}: ${e.message}`);
      await github.rest.issues.createComment({
        owner: context.repo.owner,
        repo: context.repo.repo,
        issue_number: prNumber,
        body: `Failed to ${operation} this PR: \`${e.message}\`\n\n` +
          `A repo maintainer may need to investigate.`,
      });
      continue;
    }

    core.info(`Successfully ${queueEnabled ? 'queued' : 'merged'} PR #${prNumber}`);
    await github.rest.issues.createComment({
      owner: context.repo.owner,
      repo: context.repo.repo,
      issue_number: prNumber,
      body: queueEnabled
        ? `PR queued by area maintainer @${requester} via \`/area-maintainer-approved\`. ` +
          `GitHub will merge it after queue validation passes. If it is removed, investigate and run the command again.`
        : `PR merged by area maintainer @${requester} via \`/area-maintainer-approved\`.`,
    });
  }
};
