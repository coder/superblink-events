import { setTimeout as sleep } from 'node:timers/promises';
import { counts, deliverDue, endpoint, eventRequests, expectSigned, paramsFor, withSendingFaucet, type Endpoint } from './delivery';
import { recordedSamples } from './payloads';
import { describe, expect, newDeliveryId, newRepoId, test, type Faucet } from './support';
import { subscribed } from './subscriptions';

const pushed = recordedSamples['pull_request.synchronize']!;

// pushToPR posts GitHub's recorded synchronize of a pull request of the repository, the event that "Update branch" sends,
// and needs faucet to store it.
async function pushToPR(started: Faucet, repoId: number): Promise<void> {
  const reply = await started.deliver({ event: pushed.event, delivery: newDeliveryId(), body: JSON.stringify(pushed.payload(repoId)) });
  expect(reply.status, reply.body).toBe(200);
  expect(reply.body).toBe('stored\n');
}

async function subscribedToPRs(started: Faucet, repoId: number, at: Endpoint): Promise<string> {
  const subscription = await subscribed(started, paramsFor(repoId, at, {}, 'pr.activity'));
  return subscription.id;
}

describe('webhook delivery at ingest', () => {
  test('an event reaches its subscriber by the time faucet answers GitHub, with no /cron/deliver, and /cron/deliver then has nothing to send', async ({ faucet, receiver }) => {
    await withSendingFaucet(faucet, async (started) => {
      const repoId = newRepoId();
      const at = await endpoint(receiver, 'ok');
      const subscription = await subscribedToPRs(started, repoId, at);

      await pushToPR(started, repoId);

      const requests = await eventRequests(receiver, at);
      expect(requests, 'the endpoint had the event when the webhook request returned').toHaveLength(1);
      const body = expectSigned(requests[0]!, subscription);
      expect(body.name).toBe('pr.activity');
      expect(body.data.action).toBe('synchronize');
      expect(await started.deliveries(), 'nothing stays queued').toEqual([]);
      expect(await deliverDue(started)).toEqual(counts());
      expect(await eventRequests(receiver, at)).toHaveLength(1);
    });
  });

  test('a delivery that failed at ingest is retried by /cron/deliver with the same webhook-id', async ({ faucet, receiver }) => {
    await withSendingFaucet(faucet, async (started) => {
      const repoId = newRepoId();
      const at = await endpoint(receiver, 'fail-once');
      const subscription = await subscribedToPRs(started, repoId, at);

      await pushToPR(started, repoId);

      const attempts = await eventRequests(receiver, at);
      expect(attempts, 'the webhook request made one attempt').toHaveLength(1);
      const failed = attempts[0];
      const rows = await started.deliveries();
      expect(rows, 'the failed attempt left the delivery queued for its retry').toHaveLength(1);
      const queued = rows[0];
      expect(queued!.attempts).toBe(1);
      expect(queued!.lease_until, 'the failed attempt gave up its claim').toBeNull();
      expect(queued!.message_id).toBe(failed!.headers['webhook-id']);
      expect(await deliverDue(started), 'the retry waits out its backoff').toEqual(counts());

      // webhook-timestamp counts whole seconds, so the retry must come in another second than the first attempt.
      await sleep(1100);
      expect(await started.makeDeliveriesDue()).toBe(1);
      expect(await deliverDue(started)).toEqual(counts({ claimed: 1, sent: 1, delivered: 1 }));
      const requests = await eventRequests(receiver, at);
      expect(requests).toHaveLength(2);
      expectSigned(requests[1]!, subscription);
      expect(requests[1]!.headers['webhook-id']).toBe(failed!.headers['webhook-id']);
      expect(requests[1]!.body, 'the retry carries the same event').toBe(failed!.body);
      expect(await started.deliveries()).toEqual([]);
    });
  });
});
