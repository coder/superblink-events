import { randomBytes } from 'node:crypto';
import { Webhook } from 'standardwebhooks';
import { describe, expect, type Faucet, newDeliveryId, type Reply, test } from './support';

const newSecret = (): string => `whsec_${randomBytes(32).toString('base64')}`;
const newName = (): string => `notes-${randomBytes(6).toString('hex')}`;

interface SourceRow {
  delivery_id: string;
  source: string;
  type: string;
  repo_id: number;
  data: unknown;
}

// send posts payload as a sender does that signs with the official library.
async function send(faucet: Faucet, name: string, secret: string, id: string, payload: object, sentAt = new Date()): Promise<Reply> {
  const body = JSON.stringify(payload);
  return faucet.request(`/webhook/${name}`, {
    method: 'POST',
    headers: {
      'Content-Type': 'application/json',
      'webhook-id': id,
      'webhook-timestamp': String(Math.floor(sentAt.getTime() / 1000)),
      'webhook-signature': new Webhook(secret).sign(id, sentAt, body),
    },
    body,
  });
}

// add adds a source as an operator does and returns its ID.
async function add(faucet: Faucet, name: string, secret: string): Promise<number> {
  const added = await faucet.sources(['add', name], secret);
  expect(added.code, added.stderr).toBe(0);
  expect(added.stdout).toContain(`url: ${faucet.baseUrl}/webhook/${name}\n`);
  expect(added.stdout + added.stderr).not.toContain(secret);
  const id = /^source_id: (\d+)$/m.exec(added.stdout)?.[1];
  expect(id).toBeDefined();
  return Number(id);
}

async function rows(faucet: Faucet, sourceId: number): Promise<SourceRow[]> {
  const found = await faucet.sql(
    `select coalesce(json_agg(json_build_object('delivery_id', delivery_id, 'source', source, 'type', type, 'repo_id', repo_id, 'data', data) order by id), '[]') from faucet_events where source_id = ${sourceId}`,
  );
  return JSON.parse(found) as SourceRow[];
}

describe('webhook sources', () => {
  test('a webhook that the official library signed is stored once, as it was sent', async ({ faucet }) => {
    const [name, secret, id] = [newName(), newSecret(), newDeliveryId()];
    const sourceId = await add(faucet, name, secret);
    const payload = { event_type: 'note.created', data: { id: 'n1', title: 'héllo ✓', tags: ['a', null], n: 1.5 } };

    const stored = await send(faucet, name, secret, id, payload);
    const again = await send(faucet, name, secret, id, payload);

    expect([stored.status, stored.body]).toEqual([200, 'stored\n']);
    expect([again.status, again.body]).toEqual([200, 'duplicate\n']);
    expect(await rows(faucet, sourceId)).toEqual([
      { delivery_id: `source:${sourceId}:${id}`, source: name, type: name, repo_id: 0, data: payload },
    ]);
    const encoded = secret.slice('whsec_'.length);
    const readable = `position(convert_to('${encoded}', 'UTF8') in sealed) > 0 or position(decode('${encoded}', 'base64') in sealed) > 0`;
    expect(await faucet.sql(`select count(*), count(*) filter (where ${readable}) from faucet_source_secrets where source_id = ${sourceId}`)).toBe('1|0');
  });

  test('a rotated secret keeps the old one working, and -now ends it', async ({ faucet }) => {
    const [name, first, second, third] = [newName(), newSecret(), newSecret(), newSecret()];
    const sourceId = await add(faucet, name, first);
    const status = async (secret: string): Promise<number> => (await send(faucet, name, secret, newDeliveryId(), {})).status;

    expect((await faucet.sources(['rotate', name], second)).code).toBe(0);
    expect([await status(first), await status(second)]).toEqual([200, 200]);
    expect((await faucet.sources(['rotate', name, '-now'], third)).code).toBe(0);
    expect([await status(first), await status(second), await status(third)]).toEqual([401, 401, 200]);
    expect(await rows(faucet, sourceId)).toHaveLength(3);
  });

  test('no answer tells which sources there are', async ({ faucet }) => {
    const [name, bare] = [newName(), newName()];
    const sourceId = await add(faucet, name, newSecret());
    expect((await faucet.sources(['add', bare])).code).toBe(0);

    for (const target of [name, bare, newName()]) {
      const reply = await send(faucet, target, newSecret(), newDeliveryId(), {});
      expect([reply.status, reply.body], target).toEqual([401, 'invalid signature\n']);
    }
    expect(await rows(faucet, sourceId)).toHaveLength(0);
  });

  test('an old webhook is refused, and a removed source keeps nothing', async ({ faucet }) => {
    const [name, secret] = [newName(), newSecret()];
    const sourceId = await add(faucet, name, secret);
    const old = await send(faucet, name, secret, newDeliveryId(), {}, new Date(Date.now() - 6 * 60_000));
    expect(old.status).toBe(400);
    expect((await send(faucet, name, secret, newDeliveryId(), {})).status).toBe(200);

    const removed = await faucet.sources(['remove', name]);
    expect(removed.stdout).toContain('is removed with 1 events');
    expect(await rows(faucet, sourceId)).toHaveLength(0);
    expect((await send(faucet, name, secret, newDeliveryId(), {})).status).toBe(401);
  });

  test('a server without a webhook key answers 503 for every name', async ({ faucet }) => {
    await faucet.withFaucet({}, async (started) => {
      const added = await started.sources(['add', 'notes'], newSecret());
      expect(added.code).toBe(1);
      expect(added.stderr).toContain('FAUCET_WEBHOOK_KEY');
      expect((await send(started, 'notes', newSecret(), newDeliveryId(), {})).status).toBe(503);
    });
  });
});
