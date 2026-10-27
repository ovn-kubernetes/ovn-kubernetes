/**
 * Return failures for the summary job's direct dependencies. GitHub reports
 * one aggregate result per matrix. Only docs-only PRs and explicitly listed
 * scheduled jobs may skip tests.
 */
module.exports = function ciSummary({ needs, eventName, skippedOnSchedule = [] }) {
  const changes = needs.changes;
  if (!changes || changes.result !== 'success' ||
      !['true', 'false'].includes(changes.outputs.run_ci)) {
    return ['Changed-file check did not complete successfully'];
  }

  const docsOnly = eventName === 'pull_request' && changes.outputs.run_ci === 'false';
  if (!docsOnly && changes.outputs.run_ci !== 'true') {
    return ['Full CI is required for this event'];
  }

  const failures = [];
  for (const [name, job] of Object.entries(needs)) {
    if (name === 'changes' || job.result === 'success') continue;
    const skipAllowed = docsOnly ||
      (eventName === 'schedule' && skippedOnSchedule.includes(name));
    if (job.result === 'skipped' && skipAllowed) continue;
    failures.push(`${name}: ${job.result}`);
  }
  return failures;
};
