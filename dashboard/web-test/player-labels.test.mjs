import test from 'node:test';
import assert from 'node:assert/strict';
import { playback, watchPlayback } from '../web/playback.mjs';
import { snapshot, watchNetwork } from '../web/live-network.mjs';

const session = { source: 'torrent', confirmed: true, player_label: 'Living room TV' };
const core = {
  open_sessions: 1, sessions_visible: true, sessions: [session],
  memory: { used_bytes: 64, active_bytes: 12, budget_bytes: 128, entries: 4 },
};

test('both views accept only safe player labels on visible, confirmed torrent sessions', () => {
  for (const player_label of ['L’été (2)', 'é'.repeat(32), 'Living room TV']) {
    const data = { ...core, sessions: [{ ...session, player_label }] };
    assert.equal(playback(data).rows[0].player_label, player_label);
    assert.deepEqual(snapshot(data).players, [player_label]);
  }
  for (const player_label of [undefined, null, false, 1, {}, ['TV'], '', ' ', 'TV\n', 'é'.repeat(32) + 'x',
    'https://example.invalid', 'host.local', '/private/path', '192 0 2 1', '127.0.0.1', '2001:db8::1',
    'prefixdeadbeefsuffix', 'Bearer value', 'API-key', 'tt1234567', '123456789', 'x'.repeat(24),
    'TV [1]', 'TV\u202e', 'secret', 'password', 'paſſword', 'tracker', 'magnet']) {
    const data = { ...core, sessions: [{ ...session, player_label }] };
    assert.equal('player_label' in playback(data).rows[0], false);
    assert.deepEqual(snapshot(data).players, []);
  }
  for (const patch of [{ confirmed: false }, { confirmed: 'yes' }, { source: 'usenet' }, { source: 'unknown' }]) {
    const data = { ...core, sessions: [{ ...session, ...patch }] };
    assert.ok(!playback(data).rows[0]?.player_label);
    assert.deepEqual(snapshot(data).players, []);
  }
  for (const patch of [{ sessions_visible: false }, { sessions_visible: 'true' }, { open_sessions: 0 },
    { open_sessions: 65, sessions: Array(65).fill(session) }, { sessions: null }]) {
    const data = { ...core, ...patch };
    assert.equal(playback(data).rows.length, 0);
    assert.deepEqual(snapshot(data).players, []);
  }
});

test('Readers lists distinct labels without changing the open session count', () => {
  const result = snapshot({ ...core, open_sessions: 4, sessions: [
    session, session, { ...session, player_label: 'Kitchen' },
    { ...session, confirmed: false, player_label: 'Unconfirmed' },
  ] });
  assert.deepEqual(result.players, ['Living room TV', 'Kitchen']);
  assert.equal(result.sessions, 4);
});

for (const watch of [watchPlayback, watchNetwork]) {
  test(watch.name + ' replaces player labels on each sample, failure and hide without extra requests', async t => {
    t.mock.timers.enable({ apis: ['setInterval', 'setTimeout'] });
    const visibility = new EventTarget();
    const controller = new AbortController();
    t.after(() => controller.abort());
    const unlabeled = { ...session, player_label: undefined };
    const samples = [Response.json(core), Response.json({ ...core, sessions: [unlabeled] }),
      Response.json(core), new Response(null, { status: 502 }), Response.json(core)];
    let latest, calls = 0;
    await watch(controller.signal, data => { latest = data; }, visibility, async () => samples[calls++]);
    const labeled = () => JSON.stringify(latest).includes(session.player_label);
    assert.ok(labeled());
    for (const expected of [false, true, false, true]) {
      t.mock.timers.tick(15000);
      await new Promise(resolve => setImmediate(resolve));
      assert.equal(labeled(), expected);
    }
    visibility.hidden = true;
    visibility.dispatchEvent(new Event('visibilitychange'));
    assert.equal(labeled(), false);
    controller.abort();
    t.mock.timers.tick(30000);
    assert.equal(calls, 5);
  });
}
