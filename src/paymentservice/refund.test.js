const test = require('node:test');
const assert = require('node:assert');
const path = require('path');
const grpc = require('@grpc/grpc-js');

const refund = require('./refund');
const HipsterShopServer = require('./server');
const stores = require('./store-fixtures');

const request = { transaction_id: 'tx', idempotency_key: 'k1', amount: { currency_code: 'USD', units: 15, nanos: 0 } };

for (const [name, newStore] of stores) {
  test(`${name}: refunds a charge once, however often it is asked`, async () => {
    const store = await newStore();
    await store.lock('k1', 't');
    await store.save('k1', 't', { transaction_id: 'tx' });
    const refunds = await Promise.all([refund(store, request), refund(store, request), refund(store, request)]);
    assert.ok(refunds[0].refund_id);
    assert.deepStrictEqual(new Set(refunds.map((r) => r.refund_id)).size, 1);
  });

  test(`${name}: refunds even if the charge record has expired`, async () => {
    assert.ok((await refund(await newStore(), request)).refund_id);
  });

  test(`${name}: rejects a refund of another transaction`, async () => {
    const store = await newStore();
    await store.lock('k1', 't');
    await store.save('k1', 't', { transaction_id: 'tx' });
    await assert.rejects(refund(store, { ...request, transaction_id: 'other' }), { code: grpc.status.FAILED_PRECONDITION });
    assert.strictEqual(await store.refund('k1', 'unused'), 'unused');
  });

  test(`${name}: rejects a refund without a transaction`, async () => {
    await assert.rejects(refund(await newStore(), { ...request, transaction_id: '' }), { code: grpc.status.INVALID_ARGUMENT });
  });

  test(`${name}: only one attempt charges, and only its owner releases the lock`, async () => {
    const store = await newStore();
    const locks = await Promise.all(Array.from({ length: 10 }, (_, i) => store.lock('k1', `t${i}`)));
    assert.strictEqual(locks.filter(Boolean).length, 1);
    const owner = `t${locks.findIndex(Boolean)}`;
    await store.unlock('k1', 'someone else');
    assert.strictEqual(await store.lock('k1', 'late'), null);
    assert.strictEqual(await store.find('k1'), null);
    await store.save('k1', owner, { transaction_id: 'tx' });
    assert.deepStrictEqual(await store.find('k1'), { transaction_id: 'tx' });
    // 決済が終わった直後にロックを取った試行は、もう一度決済しない
    assert.deepStrictEqual(await store.lock('k1', 'late'), { charge: { transaction_id: 'tx' } });
  });
}

test('the server registers Refund', () => {
  const server = new HipsterShopServer(path.join(__dirname, 'proto'), 0);
  assert.ok(server.server.handlers.has('/hipstershop.PaymentService/Refund'));
});

if (process.env.DYNAMODB_TEST_ENDPOINT) {
  test('DynamoDB: a late charge does not replace the first one', async () => {
    const store = await stores.find(([name]) => name === 'DynamoDB')[1]();
    await store.lock('k1', 'a');
    await assert.rejects(store.save('k1', 'b', { transaction_id: 'second' }), { code: grpc.status.UNAVAILABLE });
    await store.save('k1', 'a', { transaction_id: 'first' });
    assert.deepStrictEqual(await store.save('k1', 'b', { transaction_id: 'second' }), { transaction_id: 'first' });
    assert.deepStrictEqual(await store.find('k1'), { transaction_id: 'first' });
  });
}
