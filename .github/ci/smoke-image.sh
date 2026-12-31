#!/usr/bin/env bash
# イメージを本番と同じ制限で起動し、ヘルスチェックに応答するかを確かめる。
# ビルドだけでは、実行時の部品の食い違い(Node.jsの版など)に気づけない。
# 使い方: smoke-image.sh <サービス名> <イメージ>
set -euo pipefail

service=$1
image=$2
name="smoke-$service"
redis_image=redis:7-alpine
probe_image=ghcr.io/grpc-ecosystem/grpc-health-probe:v0.4.42@sha256:9ed721530f7adc80521c372e1a65c966ad701bb0230fb398bc8343938adfce6e

cleanup() {
  docker rm -f "$name" "$name-redis" >/dev/null 2>&1 || true
  docker network rm "$name" >/dev/null 2>&1 || true
}
trap cleanup EXIT
cleanup

# helm-chartのsecurityContextと同じ制限
limits=(--user 1000:1000 --read-only --cap-drop ALL --security-opt no-new-privileges)
# 送り先がなくても起動できること
envs=(-e DISABLE_PROFILER=1 -e COLLECTOR_SERVICE_ADDR=localhost:4317 -e OTEL_SERVICE_NAME="$service")
probe_args=()
port=''

case "$service" in
  adservice) port=9555 ;;
  currencyservice) port=7000 ;;
  emailservice) port=8080 ;;
  productcatalogservice) port=3550 ;;
  recommendationservice)
    port=8080
    envs+=(-e PRODUCT_CATALOG_SERVICE_ADDR=localhost:3550) ;;
  paymentservice)
    port=50051
    envs+=(-e REDIS_ADDR=redis://redis:6379) ;;
  shippingservice)
    port=50051
    envs+=(-e SHIPPING_REDIS_ADDR=redis:6379) ;;
  cartservice)
    port=7070
    envs+=(-e REDIS_ADDR=redis:6379)
    probe_args+=(-service=readiness) ;;
  checkoutservice)
    port=5050
    envs+=(-e CHECKOUT_REDIS_ADDR=redis:6379)
    for s in PRODUCT_CATALOG SHIPPING PAYMENT EMAIL CURRENCY CART; do
      envs+=(-e "${s}_SERVICE_ADDR=localhost:1")
    done ;;
  frontend)
    port=8080
    for s in PRODUCT_CATALOG CURRENCY CART RECOMMENDATION SHIPPING CHECKOUT AD SHOPPING_ASSISTANT; do
      envs+=(-e "${s}_SERVICE_ADDR=localhost:1")
    done ;;
  loadgenerator)
    docker run --rm "${limits[@]}" --entrypoint python "$image" -c 'import locustfile'
    echo "OK $service: locustfileを読み込めた"
    exit 0 ;;
  *)
    echo "SKIP $service: 本番で使っていない"
    exit 0 ;;
esac

# 起動だけでは読み込まれない部品もあるため、依存する部品をすべて読み込む
if [[ $service == currencyservice || $service == paymentservice ]]; then
  docker run --rm "${limits[@]}" --entrypoint node "$image" -e '
    for (const d of Object.keys(require("./package.json").dependencies)) require(d);
    process.exit(0)'
fi

docker network create "$name" >/dev/null
docker run -d --name "$name-redis" --network "$name" --network-alias redis "$redis_image" >/dev/null
docker run -d --name "$name" --network "$name" "${limits[@]}" -e "PORT=$port" "${envs[@]}" "$image" >/dev/null

healthy() {
  if [[ $service == frontend ]]; then
    docker run --rm --network "container:$name" --entrypoint wget "$redis_image" -q -O /dev/null \
      --header 'Cookie: shop_session-id=x-smoke' "http://localhost:$port/_healthz"
  else
    docker run --rm --network "container:$name" "$probe_image" "-addr=localhost:$port" -connect-timeout=2s "${probe_args[@]}"
  fi
}

last=''
for _ in $(seq 1 40); do
  if [[ $(docker inspect -f '{{.State.Running}}' "$name") != true ]]; then
    last="コンテナが終了した"
    break
  fi
  if last=$(healthy 2>&1); then
    echo "OK $service: ヘルスチェックに応答した"
    exit 0
  fi
  sleep 1.5
done

echo "NG $service: $last"
docker logs --tail 40 "$name"
exit 1
