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

package main

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"cloud.google.com/go/profiler"
	"github.com/google/uuid"
	"github.com/pkg/errors"
	"github.com/redis/go-redis/v9"
	"github.com/sirupsen/logrus"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	pb "github.com/GoogleCloudPlatform/microservices-demo/src/checkoutservice/genproto"
	money "github.com/GoogleCloudPlatform/microservices-demo/src/checkoutservice/money"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"

	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

const (
	listenPort  = "5050"
	usdCurrency = "USD"
)

var log *logrus.Logger

// 決済から結果の保存までの上限。注文のロック(30秒)より短くする
var orderCompletionTimeout = 10 * time.Second

func init() {
	log = logrus.New()
	log.Level = logrus.DebugLevel
	log.Formatter = &logrus.JSONFormatter{
		FieldMap: logrus.FieldMap{
			logrus.FieldKeyTime:  "timestamp",
			logrus.FieldKeyLevel: "severity",
			logrus.FieldKeyMsg:   "message",
		},
		TimestampFormat: time.RFC3339Nano,
	}
	log.Out = os.Stdout
}

type checkoutService struct {
	pb.UnimplementedCheckoutServiceServer

	productCatalogSvcAddr string
	productCatalogSvcConn *grpc.ClientConn

	cartSvcAddr string
	cartSvcConn *grpc.ClientConn

	currencySvcAddr string
	currencySvcConn *grpc.ClientConn

	shippingSvcAddr string
	shippingSvcConn *grpc.ClientConn

	emailSvcAddr string
	emailSvcConn *grpc.ClientConn

	paymentSvcAddr string
	paymentSvcConn *grpc.ClientConn

	redisClient *redis.Client
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	if os.Getenv("ENABLE_TRACING") == "1" {
		log.Info("Tracing enabled.")
		initTracing()

	} else {
		log.Info("Tracing disabled.")
	}

	if os.Getenv("ENABLE_PROFILER") == "1" {
		log.Info("Profiling enabled.")
		go initProfiling("checkoutservice", "1.0.0")
	} else {
		log.Info("Profiling disabled.")
	}

	port := listenPort
	if os.Getenv("PORT") != "" {
		port = os.Getenv("PORT")
	}

	svc := new(checkoutService)
	redisAddr := os.Getenv("CHECKOUT_REDIS_ADDR")
	if redisAddr == "" {
		log.Fatal("CHECKOUT_REDIS_ADDR is required")
	}

	redisOptions, err := parseRedisAddr(redisAddr)
	if err != nil {
		log.Fatal(err)
	}
	svc.redisClient = redis.NewClient(redisOptions)

	if err := svc.redisClient.Ping(ctx).Err(); err != nil {
		log.Fatalf("failed to connect to checkout redis: %v", err)
	}

	log.Infof("connected to checkout redis: %s", redisOptions.Addr)
	if v := os.Getenv("ORDER_REFUND_AFTER"); v != "" {
		refundAfter, err = time.ParseDuration(v)
		if err != nil || refundAfter <= 0 {
			log.Fatalf("ORDER_REFUND_AFTER must be a positive duration: %q", v)
		}
	}
	mustMapEnv(&svc.shippingSvcAddr, "SHIPPING_SERVICE_ADDR")
	mustMapEnv(&svc.productCatalogSvcAddr, "PRODUCT_CATALOG_SERVICE_ADDR")
	mustMapEnv(&svc.cartSvcAddr, "CART_SERVICE_ADDR")
	mustMapEnv(&svc.currencySvcAddr, "CURRENCY_SERVICE_ADDR")
	mustMapEnv(&svc.emailSvcAddr, "EMAIL_SERVICE_ADDR")
	mustMapEnv(&svc.paymentSvcAddr, "PAYMENT_SERVICE_ADDR")

	mustConnGRPC(ctx, &svc.shippingSvcConn, svc.shippingSvcAddr)
	mustConnGRPC(ctx, &svc.productCatalogSvcConn, svc.productCatalogSvcAddr)
	mustConnGRPC(ctx, &svc.cartSvcConn, svc.cartSvcAddr)
	mustConnGRPC(ctx, &svc.currencySvcConn, svc.currencySvcAddr)
	mustConnGRPC(ctx, &svc.emailSvcConn, svc.emailSvcAddr)
	mustConnGRPC(ctx, &svc.paymentSvcConn, svc.paymentSvcAddr)

	log.Infof("service config: %+v", svc)

	lis, err := net.Listen("tcp", fmt.Sprintf(":%s", port))
	if err != nil {
		log.Fatal(err)
	}

	var srv *grpc.Server

	// Propagate trace context always
	otel.SetTextMapPropagator(
		propagation.NewCompositeTextMapPropagator(
			propagation.TraceContext{}, propagation.Baggage{}))
	srv = grpc.NewServer(
		grpc.StatsHandler(otelgrpc.NewServerHandler()),
	)

	pb.RegisterCheckoutServiceServer(srv, svc)
	healthcheck := health.NewServer()
	healthpb.RegisterHealthServer(srv, healthcheck)
	go svc.recoverLoop(ctx)
	log.Infof("starting to listen on tcp: %q", lis.Addr().String())
	if err := serveUntilStopped(ctx, srv, lis, drainDelay, drainTimeout); err != nil {
		log.Fatal(err)
	}
	log.Info("stopped")
}

// parseRedisAddr accepts "host:port", or a URL such as "rediss://:password@host:port"
// for TLS and authentication.
func parseRedisAddr(addr string) (*redis.Options, error) {
	if !strings.Contains(addr, "://") {
		return &redis.Options{Addr: addr}, nil
	}
	opts, err := redis.ParseURL(addr)
	if err != nil {
		// 元のエラーは、パスワードを含むURLを表示することがある
		return nil, errors.New("CHECKOUT_REDIS_ADDR is not a valid Redis URL")
	}
	return opts, nil
}

func initStats() {
	//TODO(arbrown) Implement OpenTelemetry stats
}

func initTracing() {
	var (
		collectorAddr string
		collectorConn *grpc.ClientConn
	)

	ctx := context.Background()
	ctx, cancel := context.WithTimeout(ctx, time.Second*3)
	defer cancel()

	mustMapEnv(&collectorAddr, "COLLECTOR_SERVICE_ADDR")
	mustConnGRPC(ctx, &collectorConn, collectorAddr)

	exporter, err := otlptracegrpc.New(
		ctx,
		otlptracegrpc.WithGRPCConn(collectorConn))
	if err != nil {
		log.Warnf("warn: Failed to create trace exporter: %v", err)
	}
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithBatcher(exporter),
		sdktrace.WithSampler(sdktrace.AlwaysSample()))
	otel.SetTracerProvider(tp)

}

func initProfiling(service, version string) {
	// TODO(ahmetb) this method is duplicated in other microservices using Go
	// since they are not sharing packages.
	for i := 1; i <= 3; i++ {
		if err := profiler.Start(profiler.Config{
			Service:        service,
			ServiceVersion: version,
			// ProjectID must be set if not running on GCP.
			// ProjectID: "my-project",
		}); err != nil {
			log.Warnf("failed to start profiler: %+v", err)
		} else {
			log.Info("started Stackdriver profiler")
			return
		}
		d := time.Second * 10 * time.Duration(i)
		log.Infof("sleeping %v to retry initializing Stackdriver profiler", d)
		time.Sleep(d)
	}
	log.Warn("could not initialize Stackdriver profiler after retrying, giving up")
}

func mustMapEnv(target *string, envKey string) {
	v := os.Getenv(envKey)
	if v == "" {
		panic(fmt.Sprintf("environment variable %q not set", envKey))
	}
	*target = v
}

func mustConnGRPC(ctx context.Context, conn **grpc.ClientConn, addr string) {
	var err error
	_, cancel := context.WithTimeout(ctx, time.Second*3)
	defer cancel()
	*conn, err = grpc.NewClient(addr,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithStatsHandler(otelgrpc.NewClientHandler()))
	if err != nil {
		panic(errors.Wrapf(err, "grpc: failed to connect %s", addr))
	}
}

func (cs *checkoutService) Check(ctx context.Context, req *healthpb.HealthCheckRequest) (*healthpb.HealthCheckResponse, error) {
	return &healthpb.HealthCheckResponse{Status: healthpb.HealthCheckResponse_SERVING}, nil
}

func (cs *checkoutService) Watch(req *healthpb.HealthCheckRequest, ws healthpb.Health_WatchServer) error {
	return status.Errorf(codes.Unimplemented, "health check via Watch not implemented")
}

func (cs *checkoutService) PlaceOrder(ctx context.Context, req *pb.PlaceOrderRequest) (*pb.PlaceOrderResponse, error) {
	idempotencyKey := req.GetIdempotencyKey()

	log.Infof("[PlaceOrder] user_id=%q user_currency=%q idempotency_key=%q", req.UserId, req.UserCurrency, idempotencyKey)

	// idempotency key は必須
	if idempotencyKey == "" {
		return nil, status.Error(
			codes.InvalidArgument,
			"idempotency_key is required",
		)
	}

	idempotencyKey, err := cs.keyToProcess(ctx, idempotencyKey, req.UserId)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to look up unfinished order: %v", err)
	}
	resultKey := resultKeyOf(idempotencyKey)

	// ① すでに処理済みなら保存済みresponseを返す
	cached, err := cs.redisClient.Get(ctx, resultKey).Result()
	if err == nil {
		var response pb.PlaceOrderResponse

		if err := protojson.Unmarshal([]byte(cached), &response); err != nil {
			return nil, status.Errorf(
				codes.Internal,
				"failed to decode cached order response: %v",
				err,
			)
		}

		log.Infof(
			"[PlaceOrder] duplicate request, returning cached response idempotency_key=%q",
			idempotencyKey,
		)

		return &response, nil
	}

	if err != redis.Nil {
		return nil, status.Errorf(
			codes.Internal,
			"failed to read idempotency state: %v",
			err,
		)
	}

	// ② このリクエストの処理権をSET NXで取得
	lock, err := cs.lockOrder(ctx, idempotencyKey)
	if err != nil {
		return nil, status.Errorf(
			codes.Internal,
			"failed to acquire idempotency lock: %v",
			err,
		)
	}

	if lock == nil {
		log.Infof(
			"[PlaceOrder] duplicate request is already processing idempotency_key=%q",
			idempotencyKey,
		)

		const (
			maxAttempts  = 50
			waitInterval = 100 * time.Millisecond
		)

		for i := 0; i < maxAttempts && lock == nil; i++ {
			select {
			case <-ctx.Done():
				return nil, status.Error(
					codes.Canceled,
					"request canceled while waiting for existing order result",
				)
			case <-time.After(waitInterval):
			}

			cached, err := cs.redisClient.Get(ctx, resultKey).Result()

			if err == nil {
				var response pb.PlaceOrderResponse

				if err := protojson.Unmarshal(
					[]byte(cached),
					&response,
				); err != nil {
					return nil, status.Errorf(
						codes.Internal,
						"failed to decode cached order response: %v",
						err,
					)
				}

				log.Infof(
					"[PlaceOrder] existing result became available idempotency_key=%q",
					idempotencyKey,
				)

				return &response, nil
			}

			if err != redis.Nil {
				return nil, status.Errorf(
					codes.Internal,
					"failed waiting for existing order result: %v",
					err,
				)
			}

			// 先の試行が結果を残さずに終わるか、そのPodが止まっていれば、
			// 来ない結果を待ち続けず、この試行が引き継ぐ
			lock, err = cs.lockOrder(ctx, idempotencyKey)
			if err != nil {
				return nil, status.Errorf(
					codes.Internal,
					"failed to acquire idempotency lock: %v",
					err,
				)
			}
		}

		if lock == nil {
			return nil, status.Error(
				codes.Unavailable,
				"order is still being processed",
			)
		}
	}

	defer lock.release()

	log.Infof(
		"[PlaceOrder] idempotency lock acquired idempotency_key=%q",
		idempotencyKey,
	)

	log.Infof(
		"[PlaceOrder] executing order idempotency_key=%q",
		idempotencyKey,
	)

	// ロックを取るまでの間に、別の試行が完了していることがある
	if done, err := loadProto(ctx, cs.redisClient, resultKey, &pb.PlaceOrderResponse{}); err != nil {
		return nil, status.Errorf(codes.Internal, "failed to read idempotency state: %v", err)
	} else if done != nil {
		return done, nil
	}

	// 取り消した注文は、同じキーでは再開しない。カート画面を開き直せば新しい注文になる
	if canceled, err := cs.isCanceled(ctx, idempotencyKey); err != nil {
		return nil, status.Errorf(codes.Internal, "failed to read idempotency state: %v", err)
	} else if canceled {
		return nil, orderCanceledError()
	}

	// 前回の試行が決済以降で止まっていれば、同じ内容で続きから処理する。
	// カートは空になっている可能性があるため、読み直さない
	order, err := loadProto(ctx, cs.redisClient, draftKeyOf(idempotencyKey), &pb.OrderResult{})
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to read order draft: %v", err)
	}
	if order == nil {
		order, err = cs.newOrder(ctx, req)
		if err != nil {
			return nil, err
		}
	} else {
		log.Infof("[PlaceOrder] resuming order_id=%q idempotency_key=%q", order.GetOrderId(), idempotencyKey)
	}
	if err := cs.savePending(ctx, lock, idempotencyKey, order, req.UserId, req.Email); err == errLockLost {
		return nil, err
	} else if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to save order draft: %v", err)
	}

	// 決済だけ済んだ状態で止まらないよう、ここからは呼び出し元が切断しても続ける
	workCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), orderCompletionTimeout)
	defer cancel()

	if _, err := cs.chargeOnce(workCtx, idempotencyKey, order, req.CreditCard); err != nil {
		// カードの拒否は入力の誤りなので、サービスの障害(Internal)と区別して返す
		if status.Code(err) == codes.InvalidArgument {
			// 決済されていないので、入力を直した次の試行では注文を作り直す
			if err := discardUnpaid(workCtx, lock, idempotencyKey); err != nil {
				log.Warnf("[PlaceOrder] failed to delete order draft idempotency_key=%q: %v", idempotencyKey, err)
			}
			return nil, status.Errorf(codes.InvalidArgument, "failed to charge card: %v", err)
		}
		return nil, status.Errorf(codes.Internal, "failed to charge card: %+v", err)
	}
	// 注文は成立したので、カートやメールの処理より先に結果を保存する
	response, err := cs.shipAndSave(workCtx, idempotencyKey, order)
	if err != nil {
		return nil, err
	}

	if err := cs.emptyUserCart(workCtx, req.UserId); err != nil {
		log.Warnf("[PlaceOrder] order_id=%q: %v", order.GetOrderId(), err)
	}

	cs.sendConfirmationAsync(ctx, idempotencyKey, req.Email, order)

	return response, nil
}

// sendConfirmationAsync does not make the caller wait for a slow email service.
// If it fails, recoverMails sends the email later.
func (cs *checkoutService) sendConfirmationAsync(ctx context.Context, key, email string, order *pb.OrderResult) {
	go func() {
		mailCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), orderCompletionTimeout)
		defer cancel()
		if err := cs.sendMail(mailCtx, key, email, order); err != nil {
			log.Warnf("failed to send order confirmation order_id=%q, will try again: %+v", order.GetOrderId(), err)
		}
	}()
}

// prepareErrorCode tells the caller whether the order may be sent again.
// 決済の前なので、相手につながらなかっただけなら、同じキーで送り直しても二重決済にならない
func prepareErrorCode(err error) codes.Code {
	switch status.Code(err) {
	case codes.Unavailable, codes.DeadlineExceeded:
		return codes.Unavailable
	}
	return codes.Internal
}

// newOrder prices the user's cart. Nothing has been charged or shipped yet.
func (cs *checkoutService) newOrder(ctx context.Context, req *pb.PlaceOrderRequest) (*pb.OrderResult, error) {
	orderID, err := uuid.NewUUID()
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to generate order uuid")
	}

	prep, err := cs.prepareOrderItemsAndShippingQuoteFromCart(ctx, req.UserId, req.UserCurrency, req.Address)
	if err != nil {
		return nil, status.Error(prepareErrorCode(err), err.Error())
	}
	// 商品のない注文で送料だけを決済しない
	if len(prep.orderItems) == 0 {
		return nil, status.Error(codes.InvalidArgument, "cart is empty")
	}

	return &pb.OrderResult{
		OrderId:         orderID.String(),
		ShippingCost:    prep.shippingCostLocalized,
		ShippingAddress: req.Address,
		Items:           prep.orderItems,
	}, nil
}

func orderTotal(order *pb.OrderResult) *pb.Money {
	total := *order.GetShippingCost()
	for _, it := range order.GetItems() {
		multPrice := money.MultiplySlow(*it.GetCost(), uint32(it.GetItem().GetQuantity()))
		total = money.Must(money.Sum(total, multPrice))
	}
	return &total
}

func cartItemsOf(order *pb.OrderResult) []*pb.CartItem {
	items := make([]*pb.CartItem, len(order.GetItems()))
	for i, it := range order.GetItems() {
		items[i] = it.GetItem()
	}
	return items
}

// loadProto decodes the value at key into msg. It returns nil if there is none.
func loadProto[T proto.Message](ctx context.Context, rdb *redis.Client, key string, msg T) (T, error) {
	var none T
	encoded, err := rdb.Get(ctx, key).Bytes()
	if err == redis.Nil {
		return none, nil
	}
	if err != nil {
		return none, err
	}
	if err := protojson.Unmarshal(encoded, msg); err != nil {
		return none, err
	}
	return msg, nil
}

func encodeProto(msg proto.Message) (string, error) {
	encoded, err := protojson.Marshal(msg)
	return string(encoded), err
}

type orderPrep struct {
	orderItems            []*pb.OrderItem
	shippingCostLocalized *pb.Money
}

func (cs *checkoutService) prepareOrderItemsAndShippingQuoteFromCart(ctx context.Context, userID, userCurrency string, address *pb.Address) (orderPrep, error) {
	var out orderPrep
	cartItems, err := cs.getUserCart(ctx, userID)
	if err != nil {
		return out, fmt.Errorf("cart failure: %w", err)
	}
	orderItems, err := cs.prepOrderItems(ctx, cartItems, userCurrency)
	if err != nil {
		return out, fmt.Errorf("failed to prepare order: %w", err)
	}
	shippingUSD, err := cs.quoteShipping(ctx, address, cartItems)
	if err != nil {
		return out, fmt.Errorf("shipping quote failure: %w", err)
	}
	shippingPrice, err := cs.convertCurrency(ctx, shippingUSD, userCurrency)
	if err != nil {
		return out, fmt.Errorf("failed to convert shipping cost to currency: %w", err)
	}

	out.shippingCostLocalized = shippingPrice
	out.orderItems = orderItems
	return out, nil
}

func (cs *checkoutService) quoteShipping(ctx context.Context, address *pb.Address, items []*pb.CartItem) (*pb.Money, error) {
	shippingQuote, err := pb.NewShippingServiceClient(cs.shippingSvcConn).
		GetQuote(ctx, &pb.GetQuoteRequest{
			Address: address,
			Items:   items})
	if err != nil {
		return nil, fmt.Errorf("failed to get shipping quote: %w", err)
	}
	return shippingQuote.GetCostUsd(), nil
}

func (cs *checkoutService) getUserCart(ctx context.Context, userID string) ([]*pb.CartItem, error) {
	cart, err := pb.NewCartServiceClient(cs.cartSvcConn).GetCart(ctx, &pb.GetCartRequest{UserId: userID})
	if err != nil {
		return nil, fmt.Errorf("failed to get user cart during checkout: %w", err)
	}
	return cart.GetItems(), nil
}

func (cs *checkoutService) emptyUserCart(ctx context.Context, userID string) error {
	if _, err := pb.NewCartServiceClient(cs.cartSvcConn).EmptyCart(ctx, &pb.EmptyCartRequest{UserId: userID}); err != nil {
		return fmt.Errorf("failed to empty user cart during checkout: %+v", err)
	}
	return nil
}

func (cs *checkoutService) prepOrderItems(ctx context.Context, items []*pb.CartItem, userCurrency string) ([]*pb.OrderItem, error) {
	out := make([]*pb.OrderItem, len(items))
	cl := pb.NewProductCatalogServiceClient(cs.productCatalogSvcConn)

	for i, item := range items {
		product, err := cl.GetProduct(ctx, &pb.GetProductRequest{Id: item.GetProductId()})
		if err != nil {
			return nil, fmt.Errorf("failed to get product #%q: %w", item.GetProductId(), err)
		}
		price, err := cs.convertCurrency(ctx, product.GetPriceUsd(), userCurrency)
		if err != nil {
			return nil, fmt.Errorf("failed to convert price of %q to %s: %w", item.GetProductId(), userCurrency, err)
		}
		out[i] = &pb.OrderItem{
			Item: item,
			Cost: price}
	}
	return out, nil
}

func (cs *checkoutService) convertCurrency(ctx context.Context, from *pb.Money, toCurrency string) (*pb.Money, error) {
	result, err := pb.NewCurrencyServiceClient(cs.currencySvcConn).Convert(ctx, &pb.CurrencyConversionRequest{
		From:   from,
		ToCode: toCurrency})
	if err != nil {
		return nil, fmt.Errorf("failed to convert currency: %w", err)
	}
	return result, err
}

func (cs *checkoutService) chargeCard(ctx context.Context, amount *pb.Money, paymentInfo *pb.CreditCardInfo, idempotencyKey string) (string, error) {
	paymentResp, err := pb.NewPaymentServiceClient(cs.paymentSvcConn).Charge(ctx, &pb.ChargeRequest{
		Amount:         amount,
		CreditCard:     paymentInfo,
		IdempotencyKey: idempotencyKey})
	if err != nil {
		return "", fmt.Errorf("could not charge the card: %w", err)
	}
	return paymentResp.GetTransactionId(), nil
}

// orderCanceledError lets the frontend tell a canceled order from a rejected card.
func orderCanceledError() error {
	st := status.New(codes.InvalidArgument, "order was canceled and will be refunded")
	if detailed, err := st.WithDetails(&errdetails.ErrorInfo{Reason: "ORDER_CANCELED", Domain: "checkoutservice"}); err == nil {
		st = detailed
	}
	return st.Err()
}

func (cs *checkoutService) sendOrderConfirmation(ctx context.Context, email string, order *pb.OrderResult) error {
	_, err := pb.NewEmailServiceClient(cs.emailSvcConn).SendOrderConfirmation(ctx, &pb.SendOrderConfirmationRequest{
		Email: email,
		Order: order})
	return err
}

func (cs *checkoutService) shipOrder(ctx context.Context, address *pb.Address, items []*pb.CartItem, idempotencyKey string) (string, error) {
	resp, err := pb.NewShippingServiceClient(cs.shippingSvcConn).ShipOrder(ctx, &pb.ShipOrderRequest{
		Address:        address,
		Items:          items,
		IdempotencyKey: idempotencyKey})
	if err != nil {
		return "", fmt.Errorf("shipment failed: %+v", err)
	}
	return resp.GetTrackingId(), nil
}
