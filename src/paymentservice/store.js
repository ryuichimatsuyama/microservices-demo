const { createClient } = require('redis');
const { DynamoDBClient, GetItemCommand, UpdateItemCommand, ConditionalCheckFailedException } = require('@aws-sdk/client-dynamodb');

const grpc = require('@grpc/grpc-js');

const logger = require('./logger');

const DAY_SECONDS = 24 * 60 * 60;
// checkoutserviceが取消を再試行する期間と同じ長さにする
const REFUND_TTL_SECONDS = 7 * DAY_SECONDS;
// 1件の決済にかかる時間より長くする
const LOCK_SECONDS = 30;

const releaseLockScript = `
  if redis.call("GET", KEYS[1]) == ARGV[1] then
    return redis.call("DEL", KEYS[1])
  else
    return 0
  end
`;

/**
 * 決済と返金の記録。同じキーの決済と返金を、1回だけにする。
 *   find(key)                 決済の結果。なければnull
 *   lock(key, token)          他の試行が処理中ならnull。取れたら { charge }。chargeは取れた時点の決済の結果
 *   unlock(key, token)        自分のロックだけを外す
 *   save(key, token, charge)  決済の結果を残し、ロックを外す。先に残った結果があれば、それを返す
 *   refund(key, refundId)     返金を残す。先の返金があれば、その番号を返す
 */
class RedisStore {
  constructor(client) { this.client = client; }

  async connect() {
    this.client.on('error', (err) => logger.error(`Redis error: ${err}`));
    await this.client.connect();
  }

  async find(key) {
    const found = await this.client.get(`payment:idempotency:${key}`);
    return found ? JSON.parse(found) : null;
  }

  async lock(key, token) {
    const acquired = await this.client.set(`payment:idempotency:lock:${key}`, token, { NX: true, EX: LOCK_SECONDS });
    return acquired ? { charge: await this.find(key) } : null;
  }

  async unlock(key, token) {
    await this.client.eval(releaseLockScript, { keys: [`payment:idempotency:lock:${key}`], arguments: [token] });
  }

  async save(key, token, charge) {
    // checkoutserviceの結果と同じ長さにする
    await this.client.set(`payment:idempotency:${key}`, JSON.stringify(charge), { EX: DAY_SECONDS });
    await this.unlock(key, token);
    return charge;
  }

  async refund(key, refundId) {
    const refundKey = `payment:refund:${key}`;
    if (await this.client.set(refundKey, refundId, { NX: true, EX: REFUND_TTL_SECONDS })) { return refundId; }
    return this.client.get(refundKey);
  }
}

// 1つのキーの決済・ロック・返金を、1つの項目に入れる。項目の更新は、途中で分かれない
class DynamoStore {
  constructor(client, table) {
    this.client = client;
    this.table = table;
  }

  // 権限や表の名前の誤りを、決済を受ける前に見つける
  async connect() { await this.item('startup-check'); }

  async item(key) {
    const { Item } = await this.client.send(new GetItemCommand({
      TableName: this.table, Key: { pk: { S: `payment#${key}` } }, ConsistentRead: true
    }));
    return Item ?? {};
  }

  // 条件に合わなければnull、合えば変更後の項目
  async update(key, change, condition, values) {
    try {
      const { Attributes } = await this.client.send(new UpdateItemCommand({
        TableName: this.table,
        Key: { pk: { S: `payment#${key}` } },
        UpdateExpression: change,
        ConditionExpression: condition,
        ExpressionAttributeValues: values,
        ReturnValues: 'ALL_NEW'
      }));
      return Attributes ?? {};
    } catch (err) {
      if (err instanceof ConditionalCheckFailedException) { return null; }
      throw err;
    }
  }

  chargeOf(item) { return item.charge_result ? JSON.parse(item.charge_result.S) : null; }

  // 未完了の注文が残る間 (7日) は、決済したことを忘れない
  expiry() { return { N: String(Math.floor(Date.now() / 1000) + REFUND_TTL_SECONDS) }; }

  async find(key) {
    return this.chargeOf(await this.item(key));
  }

  async lock(key, token) {
    const now = Date.now();
    const item = await this.update(key,
      'SET lock_token = :token, lock_until = :until, expires_at = if_not_exists(expires_at, :expires)',
      // 応答だけが失われてSDKが送り直したときに、自分のロックで失敗しないようにする
      'attribute_not_exists(lock_until) OR lock_until < :now OR lock_token = :token',
      { ':token': { S: token }, ':now': { N: String(now) }, ':until': { N: String(now + LOCK_SECONDS * 1000) }, ':expires': this.expiry() });
    return item && { charge: this.chargeOf(item) };
  }

  async unlock(key, token) {
    await this.update(key, 'REMOVE lock_token, lock_until', 'lock_token = :token', { ':token': { S: token } });
  }

  async save(key, token, charge) {
    const saved = await this.update(key, 'SET charge_result = :charge, expires_at = :expires REMOVE lock_token, lock_until',
      'attribute_not_exists(charge_result) AND lock_token = :token',
      { ':token': { S: token }, ':charge': { S: JSON.stringify(charge) }, ':expires': this.expiry() });
    if (saved) { return charge; }
    const first = await this.find(key);
    // ロックを失った間に別の試行が決済している。結果は、その試行が残す
    if (!first) { throw Object.assign(new Error('another attempt has taken over the payment'), { code: grpc.status.UNAVAILABLE }); }
    return first;
  }

  async refund(key, refundId) {
    const first = await this.update(key, 'SET refund_id = :refund, expires_at = :expires', 'attribute_not_exists(refund_id)',
      { ':refund': { S: refundId }, ':expires': this.expiry() });
    return first ? refundId : (await this.item(key)).refund_id?.S;
  }
}

function createStore(env = process.env) {
  if (env.ORDERS_TABLE) {
    return new DynamoStore(new DynamoDBClient({ requestHandler: { connectionTimeout: 1000, requestTimeout: 2000 } }), env.ORDERS_TABLE);
  }
  return new RedisStore(createClient({ url: env.REDIS_ADDR || 'redis://redis-payment:6379' }));
}

module.exports = { createStore, RedisStore, DynamoStore };
