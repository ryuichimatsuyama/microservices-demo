package main

import (
	"bytes"
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/sirupsen/logrus"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	pb "github.com/GoogleCloudPlatform/microservices-demo/src/frontend/genproto"
)

const testFormKey = "11111111-2222-4333-8444-555555555555"

func TestOrderIdempotencyKey(t *testing.T) {
	first := orderIdempotencyKey("session-1", testFormKey)
	if again := orderIdempotencyKey("session-1", testFormKey); again != first {
		t.Errorf("resubmitted form: key = %q, want %q", again, first)
	}
	if other := orderIdempotencyKey("session-2", testFormKey); other == first {
		t.Error("another session got the same key")
	}
	for _, bad := range []string{"", "not-a-uuid"} {
		if a, b := orderIdempotencyKey("s", bad), orderIdempotencyKey("s", bad); a == "" || a == b {
			t.Errorf("form key %q: keys = %q, %q, want two different keys", bad, a, b)
		}
	}
}

func TestCartFormCarriesIdempotencyKey(t *testing.T) {
	var out bytes.Buffer
	r := httptest.NewRequest(http.MethodGet, "/cart", nil)
	r = r.WithContext(context.WithValue(r.Context(), ctxKeyRequestID{}, "r1"))
	err := templates.ExecuteTemplate(&out, "cart", injectCommonTemplateData(r, map[string]interface{}{
		"cart_size": 1,
		"items": []map[string]interface{}{{
			"Item": &pb.Product{Id: "p1"}, "Quantity": 1, "Price": &pb.Money{CurrencyCode: "USD"},
		}},
		"shipping_cost":    pb.Money{CurrencyCode: "USD"},
		"total_cost":       pb.Money{CurrencyCode: "USD"},
		"show_currency":    false,
		"expiration_years": []int{2030},
		"idempotency_key":  testFormKey,
	}))
	if err != nil {
		t.Fatal(err)
	}
	if want := `name="idempotency_key" value="` + testFormKey + `"`; strings.Count(out.String(), want) != 1 {
		t.Errorf("checkout form does not contain %s", want)
	}
}

type failingCheckout struct {
	pb.UnimplementedCheckoutServiceServer
	code codes.Code
}

func (f failingCheckout) PlaceOrder(context.Context, *pb.PlaceOrderRequest) (*pb.PlaceOrderResponse, error) {
	return nil, status.Error(f.code, "internal detail")
}

type canceledCheckout struct {
	pb.UnimplementedCheckoutServiceServer
}

func (canceledCheckout) PlaceOrder(context.Context, *pb.PlaceOrderRequest) (*pb.PlaceOrderResponse, error) {
	st, err := status.New(codes.InvalidArgument, "internal detail").WithDetails(&errdetails.ErrorInfo{Reason: "ORDER_CANCELED"})
	if err != nil {
		return nil, err
	}
	return nil, st.Err()
}

func TestPlaceOrderErrorStatus(t *testing.T) {
	for name, tc := range map[string]struct {
		checkout pb.CheckoutServiceServer
		status   int
		text     string
	}{
		"rejected": {failingCheckout{code: codes.InvalidArgument}, http.StatusUnprocessableEntity, "card details"},
		"canceled": {canceledCheckout{}, http.StatusUnprocessableEntity, "refunded in full"},
		"internal": {failingCheckout{code: codes.Internal}, http.StatusInternalServerError, ""},
	} {
		t.Run(name, func(t *testing.T) {
			lis, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			srv := grpc.NewServer()
			pb.RegisterCheckoutServiceServer(srv, tc.checkout)
			go srv.Serve(lis)
			defer srv.Stop()
			conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()

			form := url.Values{
				"email": {"a@example.com"}, "street_address": {"1 Main St"}, "zip_code": {"94043"},
				"city": {"City"}, "state": {"CA"}, "country": {"US"},
				"credit_card_number":           {"4432801561520454"},
				"credit_card_expiration_month": {"1"}, "credit_card_expiration_year": {"2040"},
				"credit_card_cvv": {"672"}, "idempotency_key": {testFormKey},
			}
			r := httptest.NewRequest(http.MethodPost, "/cart/checkout", strings.NewReader(form.Encode()))
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			ctx := context.WithValue(r.Context(), ctxKeyLog{}, logrus.FieldLogger(logrus.New()))
			ctx = context.WithValue(ctx, ctxKeyRequestID{}, "r1")
			w := httptest.NewRecorder()

			(&frontendServer{checkoutSvcConn: conn}).placeOrderHandler(w, r.WithContext(ctx))

			if w.Code != tc.status || !strings.Contains(w.Body.String(), tc.text) {
				t.Errorf("status = %d, want %d with %q", w.Code, tc.status, tc.text)
			}
			if tc.status == http.StatusUnprocessableEntity && strings.Contains(w.Body.String(), "internal detail") {
				t.Error("rejection page shows internal details")
			}
		})
	}
}
