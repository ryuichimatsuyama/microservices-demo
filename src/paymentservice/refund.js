const crypto = require('crypto');
const grpc = require('@grpc/grpc-js');

const logger = require('./logger');

function grpcError (code, message) {
  return Object.assign(new Error(message), { code });
}

/**
 * (Pretend) refunds a charge. Repeating the request returns the first refund.
 *
 * @param {*} store
 * @param {*} request { RefundRequest }
 * @return refund_id
 */
module.exports = async function refund (store, request) {
  const { transaction_id: transactionId, idempotency_key: key, amount } = request;
  if (!transactionId || !key) {
    throw grpcError(grpc.status.INVALID_ARGUMENT, 'transaction_id and idempotency_key are required');
  }

  // 決済の記録は期限が過ぎると消えるため、記録がないことは誤りとしない
  const charged = await store.find(key);
  if (charged && charged.transaction_id !== transactionId) {
    throw grpcError(grpc.status.FAILED_PRECONDITION, 'transaction_id does not match the charge');
  }

  // 記録を作れた1回だけを返金とする
  const refundId = crypto.randomUUID();
  const earlier = await store.refund(key, refundId);
  if (earlier === refundId) {
    logger.info(`Payment refunded: ${key} transaction_id=${transactionId} refund_id=${refundId} \
Amount: ${amount?.currency_code}${amount?.units}.${amount?.nanos}`);
    return { refund_id: refundId };
  }

  if (!earlier) { throw grpcError(grpc.status.UNAVAILABLE, 'refund state is unknown'); }
  logger.info(`Duplicate refund detected. Returning the first one: ${key}`);
  return { refund_id: earlier };
};
