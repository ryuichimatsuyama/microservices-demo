// Copyright 2018 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

const path = require('path');
const grpc = require('@grpc/grpc-js');
const protoLoader = require('@grpc/proto-loader');

const charge = require('./charge');
const refund = require('./refund');

const logger = require('./logger')
const { createStore } = require('./store');
const crypto = require('crypto');

const store = createStore();

const sleep = (ms) => new Promise((resolve) => setTimeout(resolve, ms));

const { metrics, context } = require('@opentelemetry/api');

const meter = metrics.getMeter('paymentservice');

const chargeDuration = meter.createHistogram(
  'paymentservice.charge.duration',
  {
    description: 'Duration of PaymentService Charge requests',
    unit: 's',
  }
);

class HipsterShopServer {
  constructor(protoRoot, port = HipsterShopServer.PORT) {
    this.port = port;

    this.packages = {
      hipsterShop: this.loadProto(path.join(protoRoot, 'demo.proto')),
      health: this.loadProto(path.join(protoRoot, 'grpc/health/v1/health.proto'))
    };

    this.server = new grpc.Server();
    this.loadAllProtos(protoRoot);
  }

  /**
   * Handler for PaymentService.Charge.
   * @param {*} call  { ChargeRequest }
   * @param {*} callback  fn(err, ChargeResponse)
   */
  static async ChargeServiceHandler(call, callback) {
    const startTime = process.hrtime.bigint();
    const requestContext = context.active();

    const idempotencyKey = call.request.idempotency_key;

    if (!idempotencyKey) {
      const err = new Error('idempotency_key is required');
      err.code = grpc.status.INVALID_ARGUMENT;
      callback(err);
      return;
    }

    // このリクエストだけが知っているlock owner ID
    const lockToken = crypto.randomUUID();
    let locked = null;

    try {
      logger.info(
        `PaymentService#Charge invoked with idempotency_key=${idempotencyKey}`
      );

      // 1. lock取得
      locked = await store.lock(idempotencyKey, lockToken);

      // 2. 別Podが処理中
      if (!locked) {
        logger.info(
          `Payment already processing: ${idempotencyKey}`
        );

        // 最大5秒ほど結果を待つ
        for (let i = 0; i < 50; i++) {
          await sleep(100);

          const result = await store.find(idempotencyKey);

          if (result) {
            logger.info(
              `Payment result became available: ${idempotencyKey}`
            );

            callback(null, result);
            return;
          }
        }

        const err = new Error('payment is still being processed');
        err.code = grpc.status.UNAVAILABLE;
        callback(err);
        return;
      }

      // 3. すでに決済済みなら、前回の結果を返す。lockの前に調べるだけだと、調べてから
      // lockを取るまでの間に別の試行が決済を終えたとき、もう一度決済してしまう
      if (locked.charge) {
        logger.info(
          `Duplicate payment detected. Returning cached response: ${idempotencyKey}`
        );
        callback(null, locked.charge);
        return;
      }

      // 4. lock取得成功したPodだけ実際の決済処理
      logger.info(
        `Payment lock acquired: ${idempotencyKey}`
      );

      // 5. 結果保存。lockも外れる
      const response = await store.save(idempotencyKey, lockToken, charge(call.request));
      locked = null;

      logger.info(
        `Payment processed and recorded: ${idempotencyKey}`
      );

      callback(null, response);

    } catch (err) {
      console.warn(err);
      callback(err);

    } finally {
      // lockを持っている本人だけ削除する
      const durationSeconds =
        Number(process.hrtime.bigint() - startTime) / 1e9;

      chargeDuration.record(
        durationSeconds,
        {},
        requestContext
      );

      // 取っていないか、もう外れたlockは、そのままにする
      if (!locked) { return; }
      try {
        await store.unlock(idempotencyKey, lockToken);
      } catch (err) {
        logger.error(
          `Failed to release payment lock: ${err}`
        );
      }
    }
  }

  static async RefundServiceHandler(call, callback) {
    try {
      callback(null, await refund(store, call.request));
    } catch (err) {
      logger.warn(`PaymentService#Refund failed: ${err}`);
      callback(err);
    }
  }

  static CheckHandler(call, callback) {
    callback(null, { status: 'SERVING' });
  }

  async listen() {
    await store.connect();
    logger.info(`Connected to the payment store: ${store.constructor.name}`);
    const server = this.server;
    const port = this.port;
    server.bindAsync(
      `[::]:${port}`,
      grpc.ServerCredentials.createInsecure(),
      function () {
        logger.info(`PaymentService gRPC server started on port ${port}`);
        server.start();
      }
    );
  }

  loadProto(path) {
    const packageDefinition = protoLoader.loadSync(
      path,
      {
        keepCase: true,
        longs: String,
        enums: String,
        defaults: true,
        oneofs: true
      }
    );
    return grpc.loadPackageDefinition(packageDefinition);
  }

  loadAllProtos(protoRoot) {
    const hipsterShopPackage = this.packages.hipsterShop.hipstershop;
    const healthPackage = this.packages.health.grpc.health.v1;

    this.server.addService(
      hipsterShopPackage.PaymentService.service,
      {
        charge: HipsterShopServer.ChargeServiceHandler.bind(this),
        refund: HipsterShopServer.RefundServiceHandler.bind(this)
      }
    );

    this.server.addService(
      healthPackage.Health.service,
      {
        check: HipsterShopServer.CheckHandler.bind(this)
      }
    );
  }
}

HipsterShopServer.PORT = process.env.PORT;

module.exports = HipsterShopServer;
