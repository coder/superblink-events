import {
  counts,
  deliverDue,
  endpoint,
  envelopeRequests,
  eventRequests,
  exceptGapSends,
  expectSigned,
  expectSignedEnvelope,
  paramsFor,
  pollFrom,
  runPayload,
  storeRun,
  withDeliveryFaucet,
} from './delivery';
import { samples } from './payloads';
import { describe, expect, newDeliveryId, newRepoId, test, type Faucet } from './support';
import { subscribe, subscribed, occurrences } from './subscriptions';

const run = samples['workflow_run.completed'];
const TERMINATED = { type: 'terminated', error: { code: -32024, message: 'Forbidden', data: { reason: 'Access revoked' } } };

interface PurgeReply {
  deleted: number;
  purged_through: number;
}

// storeOld stores a run that a purge with the default retention of 30 days deletes.
async function storeOld(started: Faucet, repoId: number, runId: number): Promise<void> {
  const delivery = newDeliveryId();
  const reply = await started.deliver({ event: run.event, delivery, body: JSON.stringify(runPayload(repoId, runId)) });
  expect(reply.body, `workflow_run ${runId}`).toBe('stored\n');
  await started.backdate(delivery, 40);
}

async function purge(started: Faucet): Promise<PurgeReply> {
  const reply = await started.cronJob('purge');
  expect(reply.status, reply.body).toBe(200);
  return JSON.parse(reply.body) as PurgeReply;
}

describe('control envelopes', () => {
  test('a purge that outran a subscription sends one signed gap envelope whose cursor resumes at the first surviving event', async ({ faucet, receiver }) => {
    await withDeliveryFaucet(faucet, async (started, output) => {
      const repoId = newRepoId();
      const at = await endpoint(receiver, 'ok');
      const subscription = await subscribed(started, paramsFor(repoId, at));
      await storeOld(started, repoId, 9001);
      await storeOld(started, repoId, 9002);
      const purged = await purge(started);
      expect(purged.deleted, 'the purge deleted both runs').toBe(2);
      const survivor = await storeRun(started, repoId, 9003);

      const reply = await started.cronJob('deliver');
      expect(JSON.parse(reply.body), 'one gap, sent, and the survivor delivered').toEqual(
        counts({ enqueued: 1, gaps: 1, gaps_sent: 1, claimed: 1, sent: 1, delivered: 1 }),
      );
      expect(started.leaksSecret(reply.body)).toBe(false);

      const gaps = await envelopeRequests(receiver, at, 'gap');
      expect(gaps).toHaveLength(1);
      const body = expectSignedEnvelope(gaps[0]!, 'gap', subscription.id);
      expect(Object.keys(body).sort(), 'a gap body has a type and a cursor and nothing else').toEqual(['cursor', 'type']);
      expect(await started.repoMark(repoId), 'the purge deleted the first two events of the repository').toBe(2);
      expect(body.cursor, 'the cursor is the purge mark of the repository\'s line, not the global one that the purge reported').toBe('v2.2');
      const resumed = await pollFrom(started, repoId, body.cursor as string);
      expect(resumed.map((e) => e.eventId), 'resuming from the gap cursor replays the survivor').toEqual([survivor]);

      const events = await eventRequests(receiver, at);
      expect(events).toHaveLength(1);
      expectSigned(events[0]!, subscription.id);

      expect(await deliverDue(started), 'a gap is sent once').toEqual(counts());
      expect(await envelopeRequests(receiver, at, 'gap')).toHaveLength(1);
      expect(output().match(/gap envelope was sent/g)).toHaveLength(1);
      expect(started.leaksSecret(output())).toBe(false);
      expect(output()).not.toContain(at.token);
    });
  });

  test('a delivery that the endpoint refused with 413 sends one signed gap envelope whose cursor gets the lost event back', async ({ faucet, receiver }) => {
    await withDeliveryFaucet(faucet, async (started, output) => {
      const repoId = newRepoId();
      const at = await endpoint(receiver, 'toolarge-once');
      const params = paramsFor(repoId, at);
      const subscription = await subscribed(started, params);
      const lost = await storeRun(started, repoId, 9011);

      expect(exceptGapSends(await deliverDue(started))).toEqual(counts({ enqueued: 1, claimed: 1, sent: 1, gave_up: { endpoint_payload_too_large: 1 } }));
      const [refused] = await eventRequests(receiver, at);
      expect(exceptGapSends(await deliverDue(started))).toEqual(counts());
      const gaps = await envelopeRequests(receiver, at, 'gap');
      expect(gaps, 'the subscriber lost the event, so it is sent one gap').toHaveLength(1);
      const body = expectSignedEnvelope(gaps[0]!, 'gap', subscription.id);
      expect(Object.keys(body).sort(), 'a gap body has a type and a cursor and nothing else').toEqual(['cursor', 'type']);
      const [row] = await started.rows(repoId);
      expect(body.cursor, 'the cursor is the place below the lost event').toBe(`v2.${row!.repo_seq - 1}`);
      expect(output()).toMatch(new RegExp(`gap envelope was sent\\s.*lost_through=${row!.id}\\b`));
      expect(await deliverDue(started), 'a gap is sent once').toEqual(counts());

      const polled = await pollFrom(started, repoId, body.cursor as string);
      expect(polled.map((e) => e.eventId), 'events/poll from the gap cursor returns the lost event').toEqual([lost]);

      expect(await started.expireSubscriptions(at.id)).toBe(1);
      const again = await subscribed(started, { ...params, cursor: body.cursor as string });
      expect(again.id, 'the tuple is the same, so the id is too').toBe(subscription.id);
      expect(await deliverDue(started), 'the subscription made again from the gap cursor gets the lost event').toEqual(counts({ enqueued: 1, claimed: 1, sent: 1, delivered: 1 }));
      const events = await eventRequests(receiver, at);
      expect(events).toHaveLength(2);
      expectSigned(events[1]!, subscription.id);
      expect(events[1]!.headers['webhook-id'], 'with the webhook-id of the attempt that the endpoint refused').toBe(refused!.headers['webhook-id']);
      expect(events[1]!.body, 'and the same body').toBe(refused!.body);
    });
  });

  test('a purge that deleted no event of the subscription\'s repository sends it no gap envelope', async ({ faucet, receiver }) => {
    await withDeliveryFaucet(faucet, async (started) => {
      const repoId = newRepoId();
      const otherRepoId = newRepoId();
      const quiet = await endpoint(receiver, 'ok');
      await subscribed(started, paramsFor(repoId, quiet));
      await storeOld(started, otherRepoId, 9201);
      await storeOld(started, otherRepoId, 9202);
      const purged = await purge(started);
      expect(purged.deleted, 'the purge deleted both runs, which belong to another repository').toBe(2);
      await storeRun(started, otherRepoId, 9203);

      expect(await deliverDue(started), 'nothing was lost, so nothing is reported').toEqual(counts());
      expect(await envelopeRequests(receiver, quiet, 'gap')).toEqual([]);
    });
  });

  test('a gap envelope that the endpoint fails is counted and sent again after its backoff with the same webhook-id, and the events still flow', async ({ faucet, receiver }) => {
    await withDeliveryFaucet(faucet, async (started, output) => {
      const repoId = newRepoId();
      const at = await endpoint(receiver, 'fail500');
      await subscribed(started, paramsFor(repoId, at));
      await storeOld(started, repoId, 9101);
      await purge(started);
      await storeRun(started, repoId, 9102);

      expect(await deliverDue(started), 'the failed gap is counted and the event is queued for its retry').toEqual(
        counts({ enqueued: 1, gaps: 1, gaps_failed: 1, claimed: 1, sent: 1, retried: 1 }),
      );
      await started.makeDeliveriesDue();
      expect(await deliverDue(started), 'the failed gap waits for its backoff').toEqual(counts({ claimed: 1, sent: 1, retried: 1 }));
      const [event] = await eventRequests(receiver, at);
      expect((JSON.parse(event!.body) as { cursor: string }).cursor, 'while the gap is owed, a body\'s cursor stays below the purge mark of the line, 1').toBe('v2.0');

      expect(await started.makeGapsDue(), 'the failed gap is still owed').toBe(1);
      expect(await deliverDue(started), 'after its backoff the gap goes again').toEqual(counts({ gaps_failed: 1 }));
      const gaps = await envelopeRequests(receiver, at, 'gap');
      expect(gaps).toHaveLength(2);
      expect(gaps[1]!.headers['webhook-id'], 'a retry of the gap carries the webhook-id of its first send').toBe(gaps[0]!.headers['webhook-id']);
      expect(output().match(/gap envelope was not delivered.*reason=http_5xx/g)).toHaveLength(2);
      expect(started.leaksSecret(output())).toBe(false);
    });
  });

  // The subscriber renews before each run with the cursor that it received last, as SEP-3415 has a client do, which is the
  // cursor of its subscribe: its endpoint took no body.
  test('a gap that the endpoint never takes goes 5 times, then the subscription lapses, and the next renewal reports the loss', async ({ faucet, receiver }) => {
    await withDeliveryFaucet(faucet, async (started, output) => {
      const repoId = newRepoId();
      const at = await endpoint(receiver, 'fail500');
      const params = paramsFor(repoId, at);
      const subscription = await subscribed(started, params);
      const renew = (): Promise<unknown> => subscribed(started, { ...params, cursor: subscription.cursor });
      await storeOld(started, repoId, 9301);
      await purge(started);
      await storeRun(started, repoId, 9302);

      const lapsed: number[] = [];
      for (let send = 1; send <= 5; send++) {
        if (send > 1) {
          await renew();
          expect(await started.makeGapsDue(), `the gap is still owed after send ${send - 1}`).toBe(1);
        }
        const reply = await deliverDue(started);
        expect(reply.gaps_failed, `send ${send} of the gap fails`).toBe(1);
        lapsed.push(reply.gaps_lapsed);
      }
      const gaps = await envelopeRequests(receiver, at, 'gap');
      expect(gaps).toHaveLength(5);
      expect(new Set(gaps.map((g) => g.headers['webhook-id'])).size, 'one webhook-id for all five').toBe(1);

      // The subscription lapsed, so this renewal makes it again from the cursor, which a purge passed.
      const renewed = await subscribed(started, { ...params, cursor: subscription.cursor });
      await started.makeGapsDue();
      const after = await deliverDue(started);
      expect(after.gaps_sent + after.gaps_failed, 'a renewal keeps no gap going after its fifth send').toBe(0);
      expect(await envelopeRequests(receiver, at, 'gap')).toHaveLength(5);
      expect(lapsed, 'the fifth failed send lapses the subscription, and no send before it does').toEqual([0, 0, 0, 0, 1]);
      expect(output()).toMatch(new RegExp(`\\[warn\\]\\s+.*took none of the 5 sends of a gap.*\\ssubscription=${subscription.id}\\b`));
      expect(renewed.truncated, 'the renewal after the lapse reports the loss').toBe(true);
      expect(started.leaksSecret(output())).toBe(false);
    });
  });

  // GitHub decides what the person reads, so the person loses access to a repository when the stub stops answering for it.
  test('a renewal that lost access sends one signed terminated envelope and ends the subscription, and one that kept access sends none', async ({ faucet, receiver }) => {
    await withDeliveryFaucet(faucet, async (started, output) => {
      const person = started.as('person');
      const repoId = newRepoId();
      const at = await endpoint(receiver, 'ok');
      const params = paramsFor(repoId, at);
      const subscription = await subscribed(person, params);

      await subscribed(person, params);
      expect(await envelopeRequests(receiver, at, 'terminated'), 'a renewal with access sends nothing').toEqual([]);
      expect(await started.subscriptions(at.id)).toHaveLength(1);

      await receiver.revoke(repoId);
      const refused = await subscribe(person, params);
      expect(refused.error?.code, 'the renewal gets the Forbidden of a denied subscribe').toBe(-32024);

      const envelopes = await envelopeRequests(receiver, at, 'terminated');
      expect(envelopes).toHaveLength(1);
      expectSignedEnvelope(envelopes[0]!, 'terminated', subscription.id);
      expect(JSON.parse(envelopes[0]!.body)).toEqual(TERMINATED);
      expect(await started.subscriptions(at.id), 'the subscription is gone').toEqual([]);

      expect((await subscribe(person, params)).error?.code).toBe(-32024);
      expect(await envelopeRequests(receiver, at, 'terminated'), 'a second renewal finds nothing to end').toHaveLength(1);
      expect(await deliverDue(started), 'nothing is left to deliver').toEqual(counts());
      expect(occurrences(output(), 'the terminated envelope was sent')).toBe(1);
      expect(started.leaksSecret(output())).toBe(false);
      expect(output()).not.toContain(at.token);
    }, { browserLogin: true });
  });

  test('a first subscribe to a repository the person cannot read sends nothing, and a terminated envelope that is refused is not retried', async ({ faucet, receiver }) => {
    await withDeliveryFaucet(faucet, async (started, output) => {
      const person = started.as('person');
      const repoId = newRepoId();
      const at = await endpoint(receiver, 'ok');
      await receiver.revoke(repoId);
      expect((await subscribe(person, paramsFor(repoId, at))).error?.code).toBe(-32024);
      expect(await envelopeRequests(receiver, at, 'terminated'), 'there was no subscription to end').toEqual([]);

      const failing = await endpoint(receiver, 'fail500');
      const otherRepoId = newRepoId();
      const params = paramsFor(otherRepoId, failing);
      await subscribed(person, params);
      await receiver.revoke(otherRepoId);
      expect((await subscribe(person, params)).error?.code).toBe(-32024);
      expect((await subscribe(person, params)).error?.code).toBe(-32024);

      expect(await envelopeRequests(receiver, failing, 'terminated'), 'one attempt').toHaveLength(1);
      expect(await started.subscriptions(failing.id), 'the subscription is gone although the envelope was refused').toEqual([]);
      expect(output().match(/terminated envelope was not delivered.*reason=http_5xx/g)).toHaveLength(1);
      expect(started.leaksSecret(output())).toBe(false);
    }, { browserLogin: true });
  });
});
