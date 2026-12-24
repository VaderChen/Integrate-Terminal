const test = require('node:test');
const assert = require('node:assert/strict');
const { sourceLoader, deferred } = require('./load-source.cjs');
const { createTerminalInput } = sourceLoader()('src/components/terminalInput.ts');

const settle = () => new Promise(resolve => setImmediate(resolve));

test('first key is sent immediately and later keys keep their order', async () => {
  const sent = []; const calls = [];
  const input = createTerminalInput(data => { const call = deferred(); sent.push(data); calls.push(call); return call.promise; });
  input('l');
  assert.deepEqual(sent, ['l']);
  input('s'); input(' '); input('-a\r');
  assert.deepEqual(sent, ['l'], 'must not overlap an unfinished write');
  calls[0].resolve(); await settle();
  assert.deepEqual(sent, ['l', 's -a\r']);
  calls[1].resolve(); await settle();
  input('x');
  assert.deepEqual(sent, ['l', 's -a\r', 'x']);
});

test('failed or unavailable backend does not block or replay input', async () => {
  const sent = [];
  let mode = 'reject';
  const input = createTerminalInput(data => {
    sent.push(data);
    return mode === 'reject' ? Promise.reject(new Error('closed')) : undefined;
  });
  input('a'); input('b'); await settle();
  mode = 'unavailable';
  input('c'); await settle(); input('d'); await settle();
  assert.deepEqual(sent, ['a', 'b', 'c', 'd']);
});
