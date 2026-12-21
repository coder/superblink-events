import { counts, deliverDue, endpoint, eventRequests, expectSigned, paramsFor, withDeliveryFaucet } from './delivery';
import { recorded } from './payloads';
import { describe, expect, newDeliveryId, newRepoId, test, type Faucet, type McpReply } from './support';
import { newMarker, repoOf, subscribe, subscribed, subscribeParams } from './subscriptions';

// The repository that a head edited to come from a fork is in. newRepoId never gives it.
const FORK = { id: 7, name: 'repo', full_name: 'forker/repo', fork: true };

interface Polled {
  events: { eventId: string; name: string; data: Record<string, unknown> }[];
  cursor: string;
  hasMore: boolean;
}

interface Payload {
  sender: { login: string; id: number };
  workflow_run: Record<string, unknown>;
  pull_request: { base: Record<string, unknown>; head: Record<string, unknown>; user: Record<string, unknown> };
  review: Record<string, unknown>;
  comment: Record<string, unknown>;
}

// The recorded samples run CI on master and open the pull request from changes into master. run and pullRequest edit a
// sample to the branch and the conclusion that a case needs, and leave the rest as GitHub sent it.
function run(repoId: number, branch: string, conclusion: string): Payload {
  const payload = recorded('workflow_run_completed', repoId) as Payload;
  Object.assign(payload.workflow_run, { head_branch: branch, conclusion });
  return payload;
}

function pullRequest(name: string, repoId: number, base: string, head = 'feature'): Payload {
  const payload = recorded(name, repoId) as Payload;
  payload.pull_request.base.ref = base;
  payload.pull_request.head.ref = head;
  return payload;
}

// octokit/webhooks records no payload from a fork, so these edit a recorded one: the head repository becomes another one, or
// null, which GitHub sends for a pull request whose fork was deleted.
function runFromFork(payload: Payload): Payload {
  payload.workflow_run.head_repository = FORK;
  return payload;
}

function pullRequestFrom(payload: Payload, repo: object | null): Payload {
  payload.pull_request.head.repo = repo;
  return payload;
}

// Codertocat opened and sent the recorded pull request. openedBy edits a sample so that login opened it, and Codertocat
// stays its sender.
function openedBy(payload: Payload, login: string): Payload {
  payload.pull_request.user.login = login;
  return payload;
}

function pullRequestBy(name: string, repoId: number, login: string): Payload {
  return openedBy(recorded(name, repoId) as Payload, login);
}

// The recorded review and comment are by the repository's OWNER. review and comment edit a sample so that GitHub
// relates its author to the repository as association. The pull request of the review keeps its OWNER.
function review(name: string, repoId: number, association: string): Payload {
  const payload = recorded(name, repoId) as Payload;
  payload.review.author_association = association;
  return payload;
}

function comment(repoId: number, association: string): Payload {
  const payload = recorded('issue_comment_created_on_pr', repoId) as Payload;
  payload.comment.author_association = association;
  return payload;
}

async function store(faucet: Faucet, event: string, payload: object): Promise<string> {
  const delivery = newDeliveryId();
  const reply = await faucet.deliver({ event, delivery, body: JSON.stringify(payload) });
  expect(reply.body, event).toBe('stored\n');
  return delivery;
}

interface UseCase {
  family: string;
  args: Record<string, string[]>;
  // store stores six events and returns the delivery IDs of the two that match, in order.
  store: (faucet: Faucet, repoId: number) => Promise<string[]>;
  // seen describes an event by the fields that the filters read, and matched says what the two that match read.
  seen: (data: Record<string, unknown>) => string;
  matched: string[];
}

const USE_CASES: Record<string, UseCase> = {
  'CI failed on main': {
    family: 'ci.runs',
    args: { actions: ['completed'], head_branch: ['main'], conclusion: ['failure', 'timed_out'] },
    store: async (faucet, repoId) => {
      const failed = await store(faucet, 'workflow_run', run(repoId, 'main', 'failure'));
      await store(faucet, 'workflow_run', run(repoId, 'main', 'success'));
      await store(faucet, 'workflow_run', run(repoId, 'dev', 'failure'));
      const timedOut = await store(faucet, 'workflow_run', run(repoId, 'main', 'timed_out'));
      await store(faucet, 'workflow_run', runFromFork(run(repoId, 'main', 'failure')));
      await store(faucet, 'pull_request', pullRequest('pull_request_opened', repoId, 'main'));
      return [failed, timedOut];
    },
    seen: (data) => `${String(data.conclusion)} on ${String(data.head_branch)}, from a fork: ${String(data.from_fork)}`,
    matched: ['failure on main, from a fork: false', 'timed_out on main, from a fork: false'],
  },
  'pull requests into main to review': {
    family: 'pr.activity',
    args: { actions: ['opened', 'reopened', 'ready_for_review', 'synchronize'], base_branch: ['main'] },
    store: async (faucet, repoId) => {
      const opened = await store(faucet, 'pull_request', pullRequest('pull_request_opened', repoId, 'main'));
      await store(faucet, 'pull_request', recorded('pull_request_opened', repoId));
      await store(faucet, 'pull_request', pullRequest('pull_request_labeled', repoId, 'main'));
      const pushed = await store(faucet, 'pull_request', pullRequest('pull_request_synchronize', repoId, 'main'));
      await store(faucet, 'pull_request', pullRequest('pull_request_closed', repoId, 'main'));
      await store(faucet, 'workflow_run', run(repoId, 'main', 'failure'));
      return [opened, pushed];
    },
    seen: (data) => `${String(data.action)} into ${String(data.base_branch)}`,
    matched: ['opened into main', 'synchronize into main'],
  },
  'reviews by members': {
    family: 'pr.reviews',
    args: { author_association: ['MEMBER'] },
    store: async (faucet, repoId) => {
      const approved = await store(faucet, 'pull_request_review', review('pull_request_review_submitted', repoId, 'MEMBER'));
      await store(faucet, 'pull_request_review', review('pull_request_review_submitted', repoId, 'NONE'));
      await store(faucet, 'pull_request_review', review('pull_request_review_submitted', repoId, 'CONTRIBUTOR'));
      await store(faucet, 'pull_request_review', recorded('pull_request_review_submitted', repoId));
      const dismissed = await store(faucet, 'pull_request_review', review('pull_request_review_dismissed', repoId, 'MEMBER'));
      await store(faucet, 'issue_comment', comment(repoId, 'MEMBER'));
      return [approved, dismissed];
    },
    seen: (data) => `${String(data.state)} by ${String(data.author_association)}`,
    matched: ['approved by MEMBER', 'dismissed by MEMBER'],
  },
  'pull requests by their authors': {
    family: 'pr.activity',
    args: { author_login: ['codertocat', 'Dependabot[bot]'] },
    store: async (faucet, repoId) => {
      const opened = await store(faucet, 'pull_request', recorded('pull_request_opened', repoId));
      await store(faucet, 'pull_request', pullRequestBy('pull_request_labeled', repoId, 'monalisa'));
      await store(faucet, 'pull_request', pullRequestBy('pull_request_opened', repoId, 'codertocat-fan'));
      const pushed = await store(faucet, 'pull_request', pullRequestBy('pull_request_synchronize', repoId, 'dependabot[bot]'));
      await store(faucet, 'pull_request', pullRequestBy('pull_request_opened', repoId, 'dependabot'));
      await store(faucet, 'workflow_run', run(repoId, 'main', 'failure'));
      return [opened, pushed];
    },
    seen: (data) => `${String(data.action)} of ${String(data.author_login)}, sent by ${String(data.sender_login)}`,
    matched: ['opened of Codertocat, sent by Codertocat', 'synchronize of dependabot[bot], sent by Codertocat'],
  },
};

async function poll(faucet: Faucet, name: string, args: object, extra: object = {}): Promise<McpReply<Polled>> {
  return faucet.mcp<Polled>('events/poll', { name, arguments: args, ...extra });
}

async function polled(faucet: Faucet, name: string, args: object, extra: object = {}): Promise<Polled> {
  const reply = await poll(faucet, name, args, extra);
  if (reply.status !== 200 || reply.result === null) throw new Error(`poll of ${name} failed: ${reply.body}`);
  return reply.result;
}

describe('field filters', () => {
  for (const [name, useCase] of Object.entries(USE_CASES)) {
    test(`a poll for ${name} returns only those events, page by page`, async ({ faucet }) => {
      const repoId = newRepoId();
      const args = { repo: repoOf(repoId), ...useCase.args };
      const { cursor } = await polled(faucet, useCase.family, args);
      const want = await useCase.store(faucet, repoId);

      const all = await polled(faucet, useCase.family, args, { cursor });
      expect(all.events.map((e) => e.eventId)).toEqual(want);
      expect(all.events.map((e) => useCase.seen(e.data))).toEqual(useCase.matched);
      expect(all.hasMore).toBe(false);

      const first = await polled(faucet, useCase.family, args, { cursor, maxEvents: 1 });
      expect(first.events.map((e) => e.eventId)).toEqual(want.slice(0, 1));
      expect(first.hasMore, 'a page of one says that a match is left').toBe(true);
      const second = await polled(faucet, useCase.family, args, { cursor: first.cursor, maxEvents: 1 });
      expect(second.events.map((e) => e.eventId)).toEqual(want.slice(1));
      expect(second.hasMore, 'and none after the second, though events that do not match follow it').toBe(false);
    });

    test(`a subscription for ${name} is delivered only those events`, async ({ faucet, receiver }) => {
      await withDeliveryFaucet(faucet, async (started) => {
        const repoId = newRepoId();
        const at = await endpoint(receiver, 'ok');
        const { id } = await subscribed(started, paramsFor(repoId, at, useCase.args, useCase.family));
        await useCase.store(started, repoId);

        expect(await deliverDue(started)).toEqual(counts({ enqueued: 2, claimed: 2, sent: 2, delivered: 2 }));
        const bodies = (await eventRequests(receiver, at)).map((r) => expectSigned(r, id));
        expect(bodies.map((b) => b.name)).toEqual([useCase.family, useCase.family]);
        expect(bodies.map((b) => useCase.seen(b.data)).sort()).toEqual(useCase.matched);
      });
    });
  }

  test('a head_branch filter never matches a branch of a fork', async ({ faucet }) => {
    const repoId = newRepoId();
    const repo = repoOf(repoId);
    const { cursor } = await polled(faucet, 'ci.runs', { repo });
    const ours = await store(faucet, 'workflow_run', run(repoId, 'main', 'failure'));
    await store(faucet, 'workflow_run', runFromFork(run(repoId, 'main', 'failure')));
    const ourPR = await store(faucet, 'pull_request', pullRequest('pull_request_opened', repoId, 'master', 'main'));
    await store(faucet, 'pull_request', pullRequestFrom(pullRequest('pull_request_opened', repoId, 'master', 'main'), FORK));
    await store(faucet, 'pull_request', pullRequestFrom(pullRequest('pull_request_opened', repoId, 'master', 'main'), null));

    const runs = await polled(faucet, 'ci.runs', { repo, head_branch: ['main'] }, { cursor });
    const prs = await polled(faucet, 'pr.activity', { repo, head_branch: ['main'] }, { cursor });
    expect(runs.events.map((e) => e.eventId)).toEqual([ours]);
    expect(prs.events.map((e) => e.eventId), 'nor a branch of a fork that was deleted').toEqual([ourPR]);
    const all = await polled(faucet, 'pr.activity', { repo }, { cursor });
    expect(all.events.map((e) => [e.data.head_branch, e.data.from_fork])).toEqual([['main', false], ['main', true], ['main', true]]);
  });

  test('a conclusion filter matches no job or check that has not completed', async ({ faucet }) => {
    const repoId = newRepoId();
    const repo = repoOf(repoId);
    const { cursor } = await polled(faucet, 'ci.jobs', { repo });
    await store(faucet, 'workflow_job', recorded('workflow_job_queued', repoId));
    const failedJob = await store(faucet, 'workflow_job', recorded('workflow_job_completed', repoId));
    await store(faucet, 'check_run', recorded('check_run_created', repoId));
    const passedCheck = await store(faucet, 'check_run', recorded('check_run_completed', repoId));

    const jobs = await polled(faucet, 'ci.jobs', { repo, conclusion: ['failure', 'success'] }, { cursor });
    const checks = await polled(faucet, 'ci.checks', { repo, conclusion: ['failure', 'success'] }, { cursor });
    expect(jobs.events.map((e) => [e.eventId, e.data.conclusion])).toEqual([[failedJob, 'failure']]);
    expect(checks.events.map((e) => [e.eventId, e.data.conclusion])).toEqual([[passedCheck, 'success']]);
  });

  test('reordered or repeated filter values address the same subscription', async ({ faucet }) => {
    const repoId = newRepoId();
    const marker = newMarker();
    const params = subscribeParams(repoId, marker, { name: 'ci.runs' });
    const sorted = await subscribed(faucet, { ...params, arguments: { repo: repoOf(repoId), head_branch: ['main', 'release'], conclusion: ['failure', 'timed_out'] } });
    const shuffled = await subscribed(faucet, {
      ...params,
      arguments: { conclusion: ['timed_out', 'failure', 'failure'], head_branch: ['release', 'main'], repo: repoOf(repoId) },
    });

    expect(shuffled.id).toBe(sorted.id);
    expect(await faucet.subscriptions(marker)).toHaveLength(1);
  });

  test('a field filter that the name does not offer is -32602 for a poll and a subscribe, which stores nothing', async ({ faucet }) => {
    const repoId = newRepoId();
    const repo = repoOf(repoId);
    const marker = newMarker();
    for (const [name, args] of [
      ['ci.runs', { branch: ['main'] }],
      ['ci.runs', { base_branch: ['main'] }],
      ['ci.checks', { head_branch: ['main'] }],
      ['ci.jobs', { head_branch: ['main'] }],
      ['ci.suites', { head_branch: ['main'] }],
      ['ci.statuses', { conclusion: ['failure'] }],
      ['pr.activity', { conclusion: ['failure'] }],
      ['ci.run_completed', { head_branch: ['main'] }],
      ['ci.runs', { head_branch: [] }],
      ['ci.runs', { head_branch: 'main' }],
      ['ci.runs', { author_association: ['MEMBER'] }],
      ['ci.runs', { sender_member_of: ['verify'] }],
      ['pr.reviews', { author_association: ['member'] }],
      ['ci.runs', { author_login: ['Codertocat'] }],
      ['pr.reviews', { author_id: ['-1'] }],
      ['ci.run_completed', { sender_id: ['0'] }],
      ['pr.activity', { author_login: ['-bad'] }],
      ['pr.activity', { author_login: ['a b'] }],
      ['pr.activity', { author_login: ['x[bot]y'] }],
      ['pr.activity', { author_login: ['a'.repeat(40)] }],
    ] as const) {
      const label = `${name} ${JSON.stringify(args)}`;
      const polledReply = await poll(faucet, name, { repo, ...args }, { cursor: 'v2.0' });
      expect(polledReply.error?.code, label).toBe(-32602);
      const subscribedReply = await subscribe(faucet, subscribeParams(repoId, marker, { name, arguments: { repo, ...args } }));
      expect(subscribedReply.error?.code, label).toBe(-32602);
    }
    expect(await faucet.subscriptions(marker)).toEqual([]);
  });

  test('repository access alone does not permit private membership filters', async ({ faucet }) => {
    const repoId = newRepoId();
    const marker = newMarker();
    const repo = repoOf(repoId);
    for (const field of ['author_member_of', 'sender_member_of']) {
      const args = { repo, [field]: ['verify'] };
      expect((await poll(faucet, 'pr.activity', args, { cursor: 'v2.0' })).error?.code).toBe(-32024);
      const params = subscribeParams(repoId, marker, { name: 'pr.activity', arguments: args });
      expect((await subscribe(faucet, params)).error?.code).toBe(-32024);
      expect((await faucet.waitForEvents({ ...args, types: ['pr.activity'], timeout_s: 1 })).isError).toBe(true);
    }
    expect(await faucet.subscriptions(marker)).toEqual([]);
  });

  test('the wait tool takes the field filters and narrows only the families in types that offer them', async ({ faucet }) => {
    const repoId = newRepoId();
    const repo = repoOf(repoId);
    const idle = await faucet.waitForEvents({ repo, types: ['ci.runs'], timeout_s: 1 });
    const want = await USE_CASES['CI failed on main']!.store(faucet, repoId);
    const [first, second] = (await faucet.rows(repoId)).filter((r) => want.includes(r.delivery_id));

    const failures = await faucet.waitForEvents({ repo, types: ['ci.runs'], ...USE_CASES['CI failed on main']!.args, cursor: idle.cursor, timeout_s: 5 });
    expect(failures.isError).toBe(false);
    expect(failures.events?.map((e) => e.id)).toEqual([first!.repo_seq, second!.repo_seq]);

    const mixed = await faucet.waitForEvents({ repo, types: ['ci.runs', 'pr.activity'], conclusion: ['failure'], cursor: idle.cursor, timeout_s: 5 });
    expect(mixed.events?.map((e) => `${e.type} ${String(e.data.conclusion)}`), 'pr.activity has no conclusion, so it stays whole').toEqual([
      'ci.run_completed failure',
      'ci.run_completed failure',
      'ci.run_completed failure',
      'pr.opened undefined',
    ]);

    const refused = await faucet.waitForEvents({ repo, types: ['ci.runs'], base_branch: ['main'], cursor: idle.cursor, timeout_s: 1 });
    expect(refused.isError).toBe(true);
    expect(refused.text).toContain('base_branch is a filter of none of the names in types, only of pr.activity');
  });

  test('an author_association filter takes only the values that GitHub sends, and keeps out the other authors', async ({ faucet }) => {
    const repoId = newRepoId();
    const repo = repoOf(repoId);
    const idle = await faucet.waitForEvents({ repo, types: ['pr.reviews'], timeout_s: 1 });
    await store(faucet, 'pull_request_review', review('pull_request_review_submitted', repoId, 'NONE'));
    await store(faucet, 'pull_request_review', review('pull_request_review_submitted', repoId, 'MEMBER'));
    await store(faucet, 'issue_comment', comment(repoId, 'NONE'));

    const members = await faucet.waitForEvents({
      repo, types: ['pr.reviews', 'pr.comments'], author_association: ['MEMBER'], cursor: idle.cursor, timeout_s: 5,
    });
    expect(members.isError).toBe(false);
    expect(members.events?.map((e) => `${e.type} by ${String(e.data.author_association)}`)).toEqual(['pr.review_submitted by MEMBER']);

    const lowercase = await faucet.waitForEvents({ repo, types: ['pr.reviews'], author_association: ['member'], cursor: idle.cursor, timeout_s: 1 });
    expect(lowercase.isError, 'GitHub writes the values in capitals, so member is refused and does not match nothing').toBe(true);
    expect(lowercase.text).toContain('author_association');
  });

  test('an author_login filter matches the login that opened the pull request in any case, and takes only a GitHub login', async ({ faucet }) => {
    const repoId = newRepoId();
    const repo = repoOf(repoId);
    const idle = await faucet.waitForEvents({ repo, types: ['pr.activity'], timeout_s: 1 });
    await store(faucet, 'pull_request', recorded('pull_request_opened', repoId));
    await store(faucet, 'pull_request', pullRequestBy('pull_request_opened', repoId, 'monalisa'));
    await store(faucet, 'pull_request', pullRequestBy('pull_request_opened', repoId, 'dependabot[bot]'));

    const authors = await faucet.waitForEvents({ repo, types: ['pr.activity'], author_login: ['CODERTOCAT', 'Dependabot[bot]'], cursor: idle.cursor, timeout_s: 5 });
    expect(authors.isError).toBe(false);
    expect(authors.events?.map((e) => `${String(e.data.author_login)} sent by ${String(e.data.sender_login)}`)).toEqual([
      'Codertocat sent by Codertocat',
      'dependabot[bot] sent by Codertocat',
    ]);
    const polledMona = await polled(faucet, 'pr.activity', { repo, author_login: ['MonaLisa'] }, { cursor: idle.cursor });
    expect(polledMona.events.map((e) => e.data.author_login), 'Codertocat sent all three, and only the author counts').toEqual(['monalisa']);

    const notALogin = await faucet.waitForEvents({ repo, types: ['pr.activity'], author_login: ['x[bot]y'], cursor: idle.cursor, timeout_s: 1 });
    expect(notALogin.isError).toBe(true);
    expect(notALogin.text).toContain('author_login');
  });

  test('a dismissal names the reviewer as author and the account that dismissed it as sender', async ({ faucet }) => {
    const repoId = newRepoId();
    const repo = repoOf(repoId);
    const start = await polled(faucet, 'pr.reviews', { repo });
    const dismissed = review('pull_request_review_dismissed', repoId, 'MEMBER');
    dismissed.sender = { login: 'MonaLisa', id: 42 };
    await store(faucet, 'pull_request_review', dismissed);
    await store(faucet, 'pull_request_review', review('pull_request_review_dismissed', repoId, 'MEMBER'));
    const result = await faucet.waitForEvents({
      repo, types: ['pr.reviews'], cursor: start.cursor, timeout_s: 5,
      sender_login: ['monalisa'], sender_id: ['42'], author_login: ['codertocat'], author_id: ['21031067'],
    });
    expect(result.isError, result.text).toBe(false);
    expect(result.events?.map((e) => [e.data.user_login, e.data.sender_login])).toEqual([['Codertocat', 'MonaLisa']]);
  });

  test('author logins that differ only in case, order or repeats address the same subscription', async ({ faucet }) => {
    const repoId = newRepoId();
    const marker = newMarker();
    const params = subscribeParams(repoId, marker, { name: 'pr.activity' });
    const first = await subscribed(faucet, { ...params, arguments: { repo: repoOf(repoId), author_login: ['ThomasK33', 'dependabot[bot]'] } });
    const again = await subscribed(faucet, { ...params, arguments: { repo: repoOf(repoId), author_login: ['Dependabot[bot]', 'thomask33', 'THOMASK33'] } });

    expect(again.id).toBe(first.id);
    expect(await faucet.subscriptions(marker)).toHaveLength(1);
  });
});
