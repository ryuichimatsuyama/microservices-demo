const crypto = require('crypto');
const grpc = require('@grpc/grpc-js');

const logger = require('./logger');

// checkoutserviceが取消を再試行する期間 (pendingTTL) と同じ長さにする
const REFUND_TTL_SECONDS = 7 * 24 * 60 * 60;

function grpcError (code, message) {
  return Object.assign(new Error(message), { code });
}

/**
 * (Pretend) refunds a charge. Repeating the request returns the first refund.
 *
 * @param {*} redisClient
 * @param {*} request { RefundRequest }
 * @return refund_id
 */
module.exports = async function refund (redisClient, request) {
  const { transaction_id: transactionId, idempotency_key: key, amount } = request;
  if (!transactionId || !key) {
    throw grpcError(grpc.status.INVALID_ARGUMENT, 'transaction_id and idempotency_key are required');
  }

  // 決済の記録は24時間で消えるため、記録がないことは誤りとしない
  const charged = await redisClient.get(`payment:idempotency:${key}`);
  if (charged && JSON.parse(charged).transaction_id !== transactionId) {
    throw grpcError(grpc.status.FAILED_PRECONDITION, 'transaction_id does not match the charge');
  }

  // 記録を作れた1回だけを返金とする
  const refundKey = `payment:refund:${key}`;
  const refundId = crypto.randomUUID();
  if (await redisClient.set(refundKey, refundId, { NX: true, EX: REFUND_TTL_SECONDS })) {
    logger.info(`Payment refunded: ${key} transaction_id=${transactionId} refund_id=${refundId} \
Amount: ${amount?.currency_code}${amount?.units}.${amount?.nanos}`);
    return { refund_id: refundId };
  }

  const earlier = await redisClient.get(refundKey);
  if (!earlier) { throw grpcError(grpc.status.UNAVAILABLE, 'refund state is unknown'); }
  logger.info(`Duplicate refund detected. Returning the first one: ${key}`);
  return { refund_id: earlier };
};
