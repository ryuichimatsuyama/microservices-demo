const test = require('node:test');
const assert = require('node:assert');
const path = require('path');
const grpc = require('@grpc/grpc-js');

const refund = require('./refund');
const HipsterShopServer = require('./server');

function fakeRedis (entries = {}) {
  const data = new Map(Object.entries(entries));
  return {
    data,
    get: async (key) => data.get(key) ?? null,
    set: async (key, value, { NX }) => {
      if (NX && data.has(key)) { return null; }
      data.set(key, value);
      return 'OK';
    }
  };
}

const request = { transaction_id: 'tx', idempotency_key: 'k1', amount: { currency_code: 'USD', units: 15, nanos: 0 } };
const charged = { 'payment:idempotency:k1': JSON.stringify({ transaction_id: 'tx' }) };

test('refunds a charge once, however often it is asked', async () => {
  const redis = fakeRedis(charged);
  const refunds = await Promise.all([refund(redis, request), refund(redis, request), refund(redis, request)]);
  assert.ok(refunds[0].refund_id);
  assert.deepStrictEqual(new Set(refunds.map((r) => r.refund_id)).size, 1);
});

test('refunds even if the charge record has expired', async () => {
  assert.ok((await refund(fakeRedis(), request)).refund_id);
});

test('rejects a refund of another transaction', async () => {
  const redis = fakeRedis(charged);
  await assert.rejects(refund(redis, { ...request, transaction_id: 'other' }), { code: grpc.status.FAILED_PRECONDITION });
  assert.strictEqual(redis.data.has('payment:refund:k1'), false);
});

test('rejects a refund without a transaction', async () => {
  await assert.rejects(refund(fakeRedis(), { ...request, transaction_id: '' }), { code: grpc.status.INVALID_ARGUMENT });
});

test('the server registers Refund', () => {
  const server = new HipsterShopServer(path.join(__dirname, 'proto'), 0);
  assert.ok(server.server.handlers.has('/hipstershop.PaymentService/Refund'));
});
