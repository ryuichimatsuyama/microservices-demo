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

func TestPlaceOrderErrorStatus(t *testing.T) {
	for code, want := range map[codes.Code]int{
		codes.InvalidArgument: http.StatusUnprocessableEntity,
		codes.Internal:        http.StatusInternalServerError,
	} {
		t.Run(code.String(), func(t *testing.T) {
			lis, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			srv := grpc.NewServer()
			pb.RegisterCheckoutServiceServer(srv, failingCheckout{code: code})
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

			if w.Code != want {
				t.Errorf("status = %d, want %d", w.Code, want)
			}
			if code == codes.InvalidArgument && strings.Contains(w.Body.String(), "internal detail") {
				t.Error("rejection page shows internal details")
			}
		})
	}
}
