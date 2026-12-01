// Resolve OpenCodeReview inline threads that the discussion has settled.
//
// GraphQL is used because GitHub's REST API has no resolveReviewThread endpoint.
// The policy is deliberately conservative:
//   - only threads whose opening comment is OCR-authored and carries the OCR
//     marker are considered; a marker quoted in a reply is not ownership;
//   - a thread already resolved is skipped;
//   - an outdated thread is resolved only when there is no human reply, or the
//     latest human reply is affirmative (fixed/resolved/addressed/...);
//   - a non-outdated thread is resolved only when the latest human reply is
//     affirmative AND a commit landed after the OCR comment;
//   - a negative latest human reply always blocks resolution;
//   - an older OCR thread at the same path/line is resolved when a newer OCR
//     thread at that location is already resolved or eligible (duplicate runs).
// A human reply is a comment by anything that is not a bot.
//
// Manual dry run: comment `/resolve-ocr --dry-run` or dispatch the workflow with
// dry_run=true. Dry runs log the decisions and never mutate the threads.

const OCR_MARKER = /<!--\s*ocr-(\d+)-\d+-([0-9a-f]+)\s*-->/i;
const AFFIRMATIVE = /\b(?:fixed|resolved|addressed|done|handled|verified)\b|已(?:修复|解决|处理|修改|验证)|修复了|解决了/i;
// "Not addressed" / "not yet fixed" contain an affirmative word, so a plain
// AFFIRMATIVE match would treat them as confirmation. Reject these negated
// confirmations before looking at the affirmative words.
const NEGATED_CONFIRMATION = /\b(?:not(?:\s+yet)?|isn'?t|wasn'?t|hasn'?t(?:\s+been)?|haven'?t(?:\s+been)?|never)\s+(?:fixed|resolved|addressed|done|handled|verified)\b|未(?:修复|解决|处理)|没(?:有)?(?:修复|解决)|还没(?:修复|解决)|仍未(?:修复|解决)/i;
const NEGATIVE = /\b(?:not fixed|not resolved|unresolved|still (?:fails|broken|reproduces|an issue)|won'?t fix|wontfix|didn'?t fix|doesn'?t fix|failed)\b|未(?:修复|解决)|仍然|还是|没(?:有)?(?:修复|解决)/i;
const OCR_AUTHORS = new Set(['github-actions', 'github-actions[bot]']);
const KNOWN_BOTS = new Set([
  'github-actions[bot]',
  'github-actions',
  'coderabbitai[bot]',
  'mergify[bot]',
  'dependabot[bot]',
  'renovate[bot]',
]);

const THREADS_QUERY = `
  query($owner: String!, $repo: String!, $number: Int!, $cursor: String) {
    repository(owner: $owner, name: $repo) {
      pullRequest(number: $number) {
        commits(last: 1) {
          nodes { commit { committedDate } }
        }
        reviewThreads(first: 100, after: $cursor) {
          pageInfo { hasNextPage endCursor }
          nodes {
            id
            isResolved
            isOutdated
            path
            line
            originalLine
            comments(first: 100) {
              nodes {
                id
                body
                createdAt
                author { login __typename }
              }
            }
          }
        }
      }
    }
  }
`;

const RESOLVE_MUTATION = `
  mutation($threadId: ID!) {
    resolveReviewThread(input: { threadId: $threadId }) {
      thread { id isResolved }
    }
  }
`;

const isOcrOpening = (comment) =>
  OCR_MARKER.test(comment.body || '') &&
  comment.author &&
  OCR_AUTHORS.has(comment.author.login || '');

const isBot = (author) =>
  !author ||
  author.__typename === 'Bot' ||
  KNOWN_BOTS.has(author.login || '') ||
  /\[bot\]$/i.test(author.login || '');

module.exports = async ({ github, context, core }) => {
  const owner = context.repo.owner;
  const repo = context.repo.repo;
  const number = Number(process.env.PR_NUMBER || context.issue.number);
  const dryRun = process.env.DRY_RUN === 'true';

  if (!Number.isInteger(number) || number <= 0) {
    core.setFailed(`No pull request number resolved (got ${number}).`);
    return;
  }

  const threads = [];
  let lastCommitDate = null;
  let cursor = null;

  do {
    const data = await github.graphql(THREADS_QUERY, { owner, repo, number, cursor });
    const pr = data.repository && data.repository.pullRequest;
    if (!pr) {
      core.setFailed(`Pull request #${number} not found.`);
      return;
    }
    lastCommitDate = pr.commits.nodes[0]?.commit?.committedDate || null;
    threads.push(...pr.reviewThreads.nodes);
    cursor = pr.reviewThreads.pageInfo.hasNextPage
      ? pr.reviewThreads.pageInfo.endCursor
      : null;
  } while (cursor);

  const entries = [];
  const resolvedOcrLocations = [];
  let skipped = 0;

  for (const thread of threads) {
    const comments = [...thread.comments.nodes].sort(
      (a, b) => new Date(a.createdAt) - new Date(b.createdAt),
    );
    const ocrComment = comments[0];
    if (!ocrComment || !isOcrOpening(ocrComment)) {
      // Only the opening comment can establish OCR ownership. A CodeRabbit,
      // PR-Agent, or human thread must not become OCR-owned because a reply
      // quotes the OCR marker.
      skipped++;
      continue;
    }
    const marker = OCR_MARKER.exec(ocrComment.body || '');
    const runId = marker ? Number(marker[1]) : 0;
    const line = thread.line || thread.originalLine || 0;
    const location = `${thread.path}:${line || '?'}`;

    if (thread.isResolved) {
      resolvedOcrLocations.push({ path: thread.path, line, runId });
      skipped++;
      continue;
    }

    const humanReplies = comments.slice(1).filter((c) => !isBot(c.author));
    const latestHuman = humanReplies[humanReplies.length - 1];
    const latestIsNegatedConfirmation = latestHuman
      ? NEGATED_CONFIRMATION.test(latestHuman.body || '')
      : false;
    const latestIsNegative = latestHuman
      ? NEGATIVE.test(latestHuman.body || '') || latestIsNegatedConfirmation
      : false;
    const latestIsAffirmative = latestHuman
      ? !latestIsNegatedConfirmation && AFFIRMATIVE.test(latestHuman.body || '')
      : false;
    const commitAfterFinding =
      lastCommitDate && new Date(lastCommitDate) > new Date(ocrComment.createdAt);

    if (latestIsNegative) {
      core.info(`skip ${location}: latest human reply says it is not resolved`);
      skipped++;
      continue;
    }

    let reason = '';
    if (thread.isOutdated) {
      // The line is gone from the diff. Resolve when nobody objected, or when the
      // latest human reply explicitly says it is fixed.
      if (humanReplies.length === 0) {
        reason = 'outdated, no human reply';
      } else if (latestIsAffirmative) {
        reason = 'outdated and latest human reply confirms the fix';
      }
    } else if (latestIsAffirmative && commitAfterFinding) {
      // Same line, but a fix commit landed after OCR raised it and a human
      // explicitly says it is fixed.
      reason = 'human confirms the fix and a later commit exists';
    }

    entries.push({
      thread,
      path: thread.path,
      line,
      runId,
      location,
      reason,
      eligible: Boolean(reason),
    });
  }

  // OCR can post the same finding again in a later run. Treat an older thread at
  // the same location as settled when a newer OCR thread there is resolved or
  // eligible itself.
  const confirmedLocations = [
    ...resolvedOcrLocations,
    ...entries
      .filter((entry) => entry.eligible)
      .map((entry) => ({ path: entry.path, line: entry.line, runId: entry.runId })),
  ];

  for (const entry of entries) {
    if (entry.eligible) continue;
    const superseded = confirmedLocations.some(
      (confirmed) =>
        confirmed.path === entry.path &&
        confirmed.line === entry.line &&
        confirmed.runId > entry.runId,
    );
    if (superseded) {
      entry.eligible = true;
      entry.reason = 'superseded by a newer confirmed OCR thread at the same location';
    }
  }

  let resolved = 0;
  let failed = 0;

  for (const entry of entries) {
    if (!entry.eligible) {
      core.info(`skip ${entry.location}: no outdated line or confirmed fix with a later commit`);
      skipped++;
      continue;
    }

    if (dryRun) {
      core.info(`would resolve ${entry.location}: ${entry.reason}`);
      resolved++;
      continue;
    }

    try {
      await github.graphql(RESOLVE_MUTATION, { threadId: entry.thread.id });
      core.info(`resolved ${entry.location}: ${entry.reason}`);
      resolved++;
    } catch (error) {
      core.warning(`could not resolve ${entry.location}: ${error.message}`);
      failed++;
    }
  }

  core.info(
    `OCR thread resolver: ${dryRun ? 'dry-run ' : ''}resolved=${resolved}, skipped=${skipped}, failed=${failed}`,
  );
};
