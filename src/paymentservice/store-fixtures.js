// テストで使う保存先。DynamoDB LocalのURLがDYNAMODB_TEST_ENDPOINTにあれば、それも試す
const crypto = require('crypto');
const { DynamoDBClient, CreateTableCommand } = require('@aws-sdk/client-dynamodb');

const { RedisStore, DynamoStore } = require('./store');

function fakeRedis () {
  const data = new Map();
  return {
    get: async (key) => data.get(key) ?? null,
    set: async (key, value, { NX }) => {
      if (NX && data.has(key)) { return null; }
      data.set(key, value);
      return 'OK';
    },
    eval: async (_script, { keys: [key], arguments: [token] }) => {
      if (data.get(key) === token) { data.delete(key); }
    }
  };
}

const stores = [['Redis', async () => new RedisStore(fakeRedis())]];

if (process.env.DYNAMODB_TEST_ENDPOINT) {
  const client = new DynamoDBClient({
    endpoint: process.env.DYNAMODB_TEST_ENDPOINT,
    region: 'ap-northeast-1',
    credentials: { accessKeyId: 'test', secretAccessKey: 'test' }
  });
  stores.push(['DynamoDB', async () => {
    const TableName = `payments-${crypto.randomUUID()}`;
    await client.send(new CreateTableCommand({
      TableName,
      BillingMode: 'PAY_PER_REQUEST',
      AttributeDefinitions: [{ AttributeName: 'pk', AttributeType: 'S' }],
      KeySchema: [{ AttributeName: 'pk', KeyType: 'HASH' }]
    }));
    return new DynamoStore(client, TableName);
  }]);
}

module.exports = stores;
