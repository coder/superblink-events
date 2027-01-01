import { randomBytes } from 'node:crypto';
import { Client } from '@modelcontextprotocol/sdk/client/index.js';
import { ClientCredentialsProvider } from '@modelcontextprotocol/sdk/client/auth-extensions.js';
import { StreamableHTTPClientTransport } from '@modelcontextprotocol/sdk/client/streamableHttp.js';
import { Webhook } from 'standardwebhooks';
import { deliverDue, endpoint, eventRequests, expectSigned, withDeliveryFaucet } from './delivery';
import { createClient } from './services';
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

interface WaitResult {
  isError?: boolean;
  content?: { text: string }[];
  structuredContent?: { events: { type: string; data: unknown }[]; cursor: string };
}

const WAIT = { name: 'wait_for_events', arguments: { cursor: 'v2.0', timeout_s: 1 } };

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
  expect(added.stdout).toContain(`\nurl: ${faucet.baseUrl}/webhook/${name}\nmcp_url: ${faucet.baseUrl}/${name}/mcp\n`);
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

  // The TypeScript SDK finds the login server from the 401 of the endpoint, as a service's client does.
  test('a service client of a source waits for its webhooks, and reads no other source', async ({ faucet }) => {
    const [name, other, secret] = [newName(), newName(), newSecret()];
    await add(faucet, name, secret);
    await add(faucet, other, newSecret());
    const id = `digest-${name}`;
    const clientSecret = await createClient(faucet, id, `/${name}/mcp`, [`source:${name}`]);
    const payload = { event_type: 'note.created', data: { id: 'n1' } };
    expect((await send(faucet, name, secret, newDeliveryId(), payload)).status).toBe(200);

    const connect = async (path: string): Promise<Client> => {
      const authProvider = new ClientCredentialsProvider({ clientId: id, clientSecret, expectedIssuer: faucet.baseUrl });
      const client = new Client({ name: 'ts-source-agent', version: '0' });
      await client.connect(new StreamableHTTPClientTransport(new URL(`${faucet.baseUrl}${path}`), { authProvider }));
      return client;
    };
    const client = await connect(`/${name}/mcp`);
    try {
      expect((await client.listTools()).tools.map((t) => t.name)).toEqual(['wait_for_events']);
      const waited = (await client.callTool(WAIT)) as WaitResult;
      expect(waited.isError, JSON.stringify(waited)).not.toBe(true);
      expect(waited.structuredContent?.events).toEqual([expect.objectContaining({ type: name, data: payload })]);
    } finally {
      await client.close();
    }
    const refused = await connect(`/${other}/mcp`).then(() => '', String);
    expect(refused, 'the client is for one endpoint').toContain(`the tokens of this client are for ${faucet.baseUrl}/${name}/mcp`);
  });

  test('a service client of two sources waits for each at the shared endpoint, and is told of no other', async ({ faucet }) => {
    const [first, second, other] = [newName(), newName(), newName()].sort() as [string, string, string];
    const secrets = new Map<string, string>();
    for (const name of [first, second, other]) {
      secrets.set(name, newSecret());
      await add(faucet, name, secrets.get(name)!);
    }
    const id = `digest-${first}`;
    const clientSecret = await createClient(faucet, id, '/webhooks/mcp', [`source:${first}`, `source:${second}`]);
    for (const name of [first, second, other]) expect((await send(faucet, name, secrets.get(name)!, newDeliveryId(), { of: name })).status).toBe(200);

    const authProvider = new ClientCredentialsProvider({ clientId: id, clientSecret, expectedIssuer: faucet.baseUrl });
    const client = new Client({ name: 'ts-sources-agent', version: '0' });
    await client.connect(new StreamableHTTPClientTransport(new URL(`${faucet.baseUrl}/webhooks/mcp`), { authProvider }));
    try {
      expect((await client.callTool({ name: 'list_sources', arguments: {} })).structuredContent).toEqual({ sources: [{ name: first }, { name: second }] });
      const waitFor = async (source: string): Promise<WaitResult> =>
        (await client.callTool({ name: 'wait_for_events', arguments: { ...WAIT.arguments, source } })) as WaitResult;
      const waits = await Promise.all([waitFor(first), waitFor(second)]);
      expect(waits.map((w) => w.structuredContent?.events)).toEqual([first, second].map((name) => [expect.objectContaining({ type: name, data: { of: name } })]));
      const refused = await waitFor(other);
      expect(refused.isError).toBe(true);
      expect(refused.content?.[0]?.text).toBe('webhook source not found or not accessible');
    } finally {
      await client.close();
    }
  });

  test('an operator lets a person read a source, who waits, polls and subscribes, until the operator takes it away', async ({ faucet, receiver }) => {
    await withDeliveryFaucet(faucet, async (started) => {
      const [name, secret] = [newName(), newSecret()];
      await add(started, name, secret);
      const person = started.as('person');
      const path = `/${name}/mcp` as const;
      const wait = async (): Promise<WaitResult> => (await person.mcp<WaitResult>('tools/call', WAIT, { path })).result ?? {};

      const early = await wait();
      expect(early.isError, 'nobody reads a new source').toBe(true);
      expect(early.content?.[0]?.text).toContain(`faucet sources allow ${name} -user verify-person`);
      const allowed = await started.sources(['allow', name, '-user', 'verify-person']);
      expect(allowed.stdout, allowed.stderr).toBe(`verify-person#4242 can read ${name} at ${started.baseUrl}${path}.\n`);

      const listed = async (): Promise<unknown> =>
        (await person.mcp<{ structuredContent: unknown }>('tools/call', { name: 'list_sources', arguments: {} }, { path: '/webhooks/mcp' })).result?.structuredContent;
      expect(await listed(), 'a login for every source').toEqual({ sources: [{ name }] });

      const at = await endpoint(receiver, 'ok');
      const subscribed = await person.mcp<{ id: string }>('events/subscribe', { name, delivery: { url: at.url, secret: at.secret } }, { path });
      expect(subscribed.error, subscribed.body).toBeNull();
      const id = newDeliveryId();
      expect((await send(started, name, secret, id, { n: 1 })).status).toBe(200);
      expect((await wait()).structuredContent?.events).toEqual([expect.objectContaining({ type: name, data: { n: 1 } })]);
      const polled = await person.mcp<{ events: object[] }>('events/poll', { name, cursor: 'v2.0' }, { path });
      expect(polled.result?.events).toEqual([expect.objectContaining({ eventId: id, name, data: { n: 1 } })]);
      expect((await deliverDue(started)).delivered).toBe(1);
      const requests = await eventRequests(receiver, at);
      expect(requests).toHaveLength(1);
      expect(expectSigned(requests[0]!, subscribed.result!.id)).toMatchObject({ name, data: { n: 1 } });

      const denied = await started.sources(['deny', name, '-user', 'verify-person']);
      expect(denied.stdout, denied.stderr).toContain('1 subscriptions ended');
      expect((await wait()).isError, 'the same token reads nothing now').toBe(true);
      expect(await listed()).toEqual({ sources: [] });
    }, { browserLogin: true });
  });

  test('no MCP answer tells which sources there are', async ({ faucet }) => {
    const [name, unknown] = [newName(), newName()];
    await add(faucet, name, newSecret());
    const answers = async (source: string): Promise<unknown[]> => {
      const reply = await faucet.mcp('events/list', {}, { path: `/${source}/mcp`, token: null });
      const metadata = await faucet.request(`/.well-known/oauth-protected-resource/${source}/mcp`);
      return [reply.status, reply.body, reply.headers.get('www-authenticate'), metadata.status, metadata.body].map((v) => String(v).replaceAll(source, '<name>'));
    };
    const known = await answers(name);
    expect(known[0]).toBe('401');
    expect(known[3]).toBe('200');
    expect(await answers(unknown)).toEqual(known);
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
